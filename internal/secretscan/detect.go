// Package secretscan scans retained local Git data. It never executes archived
// programs, follows symlinks/submodules, or validates credentials over a network.
package secretscan

import (
	"bytes"
	"errors"
	"regexp"

	"githubarchive/internal/credentialrules"
	"githubarchive/internal/store"
)

const (
	maxBlobBytes     = 4 << 20
	maxCommitBytes   = 64 << 20
	maxEntries       = 100000
	maxFindings      = 4096
	maxFindingBytes  = 8 << 20
	maxCredentialLen = 64 << 10
)

var errUnsupported = errors.New("unsupported_or_oversized")

var providerPatterns = []struct {
	kind string
	re   *regexp.Regexp
}{
	{"github_token", regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,255}|github_pat_[A-Za-z0-9_]{20,255})\b`)},
	{"aws_access_key", regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`)},
	{"google_api_key", regexp.MustCompile(`\bAIza[A-Za-z0-9_-]{35}\b`)},
	{"stripe_key", regexp.MustCompile(`\b(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,255}\b`)},
	{"slack_token", regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,255}\b`)},
	{"openai_key", regexp.MustCompile(`\bsk-(?:proj-|svcacct-)?[A-Za-z0-9_-]{20,255}\b`)},
	{"npm_token", regexp.MustCompile(`\bnpm_[A-Za-z0-9]{30,255}\b`)},
	{"gitlab_token", regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,255}\b`)},
	{"connection_string", regexp.MustCompile(`(?i)\b(?:postgres(?:ql)?|mysql|mongodb(?:\+srv)?|redis|rediss|amqp|amqps|mssql)://[^\s"'<>` + "`" + `]+`)},
}

var assignment = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_])["']?([A-Za-z_][A-Za-z0-9_.-]{0,127})["']?\s*(?::=|[:=])\s*`)
var privateKey = regexp.MustCompile(`-----BEGIN ((?:RSA |EC |DSA |OPENSSH |ENCRYPTED )?PRIVATE KEY)-----`)

// Detect scans bytes as data, including binary blobs (ASCII signatures only).
// Detection is heuristic, not a proof of credential validity. Values remain raw.
//
// Deprecated: compatibility helper only. Production scanning uses Betterleaks'
// shipped rules and never falls back to this detector.
func Detect(path string, data []byte) ([]store.CredentialFinding, error) {
	if len(data) > maxBlobBytes {
		return nil, errUnsupported
	}
	out := []store.CredentialFinding{}
	type findingKey struct {
		kind, value string
		line        int
	}
	seen := map[findingKey]bool{}
	total := 0
	var partial error
	lastPos, lastLine := 0, 1
	add := func(kind, value string, pos int) bool {
		if value == "" {
			return true
		}
		if len(value) > maxCredentialLen || len(out) >= maxFindings || total+len(value) > maxFindingBytes {
			return false
		}
		if accepted, _ := credentialrules.Evaluate(kind, path, value); !accepted {
			return true
		}
		// Matches arrive in position order within each detector. Count each
		// intervening byte once, even for many repeated values on one line.
		if pos < lastPos {
			lastPos, lastLine = 0, 1
		}
		line := lastLine + bytes.Count(data[lastPos:pos], []byte{'\n'})
		lastPos, lastLine = pos, line
		f := store.CredentialFinding{Path: path, Line: line, Kind: kind, Value: value}
		key := findingKey{kind, value, line}
		if !seen[key] {
			seen[key] = true
			out = append(out, f)
			total += len(value)
		}
		return true
	}
	for _, p := range providerPatterns {
		// Incremental matching prevents an attacker-controlled blob allocating an
		// unbounded slice of match indices before the finding budget is enforced.
		for offset := 0; offset < len(data); {
			m := p.re.FindIndex(data[offset:])
			if m == nil {
				break
			}
			start, end := offset+m[0], offset+m[1]
			if !add(p.kind, string(data[start:end]), start) {
				return out, errUnsupported
			}
			offset = end
		}
	}
	for offset := 0; offset < len(data); {
		m := assignment.FindSubmatchIndex(data[offset:])
		if m == nil {
			break
		}
		name := string(data[offset+m[2] : offset+m[3]])
		start := offset + m[1]
		offset = start
		if !credentialrules.SensitiveName(name) || start >= len(data) {
			continue
		}
		end := start
		quote := data[start]
		quoted := quote == '"' || quote == '\'' || quote == '`'
		if !quoted && !credentialrules.ConfigFile(path) {
			continue
		}
		// Comparisons and arrow expressions are not assignments. Literal
		// credentials in named arguments/defaults still represent real leaks.
		if quote == '=' || quote == '>' {
			continue
		}
		if quoted {
			start++
			end = start
			for end < len(data) && data[end] != quote {
				if data[end] == '\\' && end+1 < len(data) {
					end += 2
					continue
				}
				end++
			}
			if end == len(data) {
				partial = errUnsupported
				continue
			}
		} else {
			for end < len(data) && !bytes.ContainsRune([]byte(" \t\r\n,;}#"), rune(data[end])) {
				end++
			}
		}
		if quoted && !literalEnd(data[end+1:]) {
			continue
		}
		value := string(data[start:end])
		if !add("secret_assignment", value, start) {
			return out, errUnsupported
		}
	}
	for offset := 0; offset < len(data); {
		m := privateKey.FindSubmatchIndex(data[offset:])
		if m == nil {
			break
		}
		start := offset + m[0]
		label := data[offset+m[2] : offset+m[3]]
		body := offset + m[1]
		marker := []byte("-----END " + string(label) + "-----")
		end := bytes.Index(data[body:], marker)
		if end < 0 {
			// A truncated private key is still a finding, but is visibly partial.
			_ = add("private_key", string(data[start:min(len(data), start+maxCredentialLen)]), start)
			return out, errUnsupported
		}
		end += body + len(marker)
		if !add("private_key", string(data[start:end]), start) {
			return out, errUnsupported
		}
		offset = end
	}
	if credentialFile(path) && len(bytes.TrimSpace(data)) > 0 {
		end := min(len(data), maxCredentialLen)
		if !add("credential_file", string(data[:end]), 0) || end < len(data) {
			return out, errUnsupported
		}
	}
	return out, partial
}

// Reject literals that are merely the first operand of a computed expression.
func literalEnd(rest []byte) bool {
	for len(rest) > 0 && (rest[0] == ' ' || rest[0] == '\t') {
		rest = rest[1:]
	}
	return len(rest) == 0 || bytes.ContainsRune([]byte("\r\n,;}])#"), rune(rest[0])) ||
		bytes.HasPrefix(rest, []byte("//")) || bytes.HasPrefix(rest, []byte("/*"))
}
