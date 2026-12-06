package secretscan

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"githubarchive/internal/credentialcontext"
	"githubarchive/internal/store"
)

const (
	maxReportBytes = 16 << 20
	leaksExitCode  = 42 // Betterleaks uses 1 for an incomplete/failed scan.
	// Run prepares this versioned policy once before starting workers.
	scannerPolicy = "betterleaks:1.10.1:default-v1"
)

// Only fixed codes leave this adapter. In particular, exec errors, report
// decoding errors, and child output can contain paths or credentials.
type engineError string

func (e engineError) Error() string { return string(e) }

type betterleaksEngine struct {
	binary, work, source, config string
}

// scannerEnvironment removes ambient Git/Betterleaks configuration and common
// credential environment variables. Scanning itself has no credential needs.
func scannerEnvironment() []string {
	env := []string{}
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		upper := strings.ToUpper(key)
		if strings.HasPrefix(upper, "GIT") || strings.HasPrefix(upper, "BETTERLEAKS_") ||
			strings.Contains(upper, "TOKEN") || strings.Contains(upper, "PASSWORD") ||
			strings.Contains(upper, "SECRET") || strings.Contains(upper, "CREDENTIAL") ||
			strings.HasPrefix(upper, "AWS_") || strings.HasPrefix(upper, "AZURE_") {
			continue
		}
		env = append(env, entry)
	}
	return append(env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_SYSTEM="+os.DevNull,
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_TERMINAL_PROMPT=0",
		"GIT_NO_LAZY_FETCH=1", "GIT_NO_REPLACE_OBJECTS=1", "GIT_OPTIONAL_LOCKS=0",
		"GIT_ATTR_NOSYSTEM=1", "GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=protocol.allow", "GIT_CONFIG_VALUE_0=never",
		"GIT_CONFIG_KEY_1=gc.auto", "GIT_CONFIG_VALUE_1=0")
}

// boundedOutput is an in-memory report: raw credentials never reach a
// tempfile, terminal, or log. Overflow cancels the entire process tree.
type boundedOutput struct {
	bytes.Buffer
	limit    int
	overflow bool
	cancel   context.CancelFunc
}

func (b *boundedOutput) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.Len() {
		b.overflow = true
		b.cancel()
		return 0, engineError("betterleaks_report_too_large")
	}
	return b.Buffer.Write(p)
}

func runScanner(ctx context.Context, binary, dir string, limit int, args ...string) ([]byte, int, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir, cmd.Env = dir, scannerEnvironment()
	cmd.Stderr = io.Discard
	cmd.WaitDelay = time.Second
	configureScannerProcess(cmd)
	output := &boundedOutput{limit: limit, cancel: cancel}
	cmd.Stdout = output
	err := cmd.Run() // Always waits/reaps, including on cancellation/overflow.
	if output.overflow {
		return nil, -1, engineError("betterleaks_report_too_large")
	}
	if ctx.Err() != nil {
		return nil, -1, ctx.Err()
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return output.Bytes(), exit.ExitCode(), nil
		}
		return nil, -1, engineError("betterleaks_unavailable")
	}
	return output.Bytes(), 0, nil
}

func supportedBetterleaksVersion(data []byte) bool {
	// Pin the verified stable release, rather than accepting a v2 release
	// candidate or silently changing default rules/network behavior on upgrade.
	return strings.TrimPrefix(strings.TrimSpace(string(data)), "v") == "1.10.1"
}

func newBetterleaksEngine(ctx context.Context, mirror string) (*betterleaksEngine, error) {
	binary := os.Getenv("BETTERLEAKS_BIN")
	if binary == "" {
		binary = "betterleaks"
	}
	binary, err := exec.LookPath(binary)
	if err != nil {
		return nil, engineError("betterleaks_unavailable")
	}
	binary, err = filepath.Abs(binary)
	if err != nil {
		return nil, engineError("betterleaks_unavailable")
	}
	versionCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	version, code, err := runScanner(versionCtx, binary, "", 4096, "version")
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, engineError("betterleaks_unavailable")
	}
	if code != 0 || !supportedBetterleaksVersion(version) {
		return nil, engineError("betterleaks_incompatible")
	}
	objects, err := filepath.Abs(filepath.Join(mirror, "objects"))
	if err != nil || strings.ContainsAny(objects, "\r\n") {
		return nil, engineError("betterleaks_setup_failed")
	}
	work, err := os.MkdirTemp("", "githubarchive-betterleaks-")
	if err != nil {
		return nil, engineError("betterleaks_setup_failed")
	}
	e := &betterleaksEngine{binary: binary, work: work, source: filepath.Join(work, "source"),
		config: filepath.Join(work, "rules.toml")}
	ok := false
	defer func() {
		if !ok {
			e.Close()
		}
	}()
	// A separate bare object view avoids ALL mirror-local configuration,
	// attributes, refs/replace, and Betterleaks/Gitleaks config/ignore files.
	// Only object contents are shared, read-only, via Git's alternate store.
	for _, dir := range []string{"objects/info", "refs/heads"} {
		if err := os.MkdirAll(filepath.Join(e.source, dir), 0700); err != nil {
			return nil, engineError("betterleaks_setup_failed")
		}
	}
	formatCtx, formatCancel := context.WithTimeout(ctx, 10*time.Second)
	defer formatCancel()
	formatCmd := reader(formatCtx, mirror, "rev-parse", "--show-object-format")
	format := &boundedOutput{limit: 128, cancel: formatCancel}
	formatCmd.Stdout = format
	if err := formatCmd.Run(); err != nil {
		return nil, engineError("git_read_failed")
	}
	gitConfig := "[core]\nrepositoryFormatVersion = 0\nbare = true\n"
	switch strings.TrimSpace(format.String()) {
	case "sha1":
	case "sha256":
		gitConfig = "[core]\nrepositoryFormatVersion = 1\nbare = true\n[extensions]\nobjectFormat = sha256\n"
	default:
		return nil, engineError("git_read_failed")
	}
	files := map[string]string{
		e.config:                                           "[extend]\nuseDefault = true\n",
		filepath.Join(e.source, "config"):                  gitConfig,
		filepath.Join(e.source, "HEAD"):                    "ref: refs/heads/archive-scan\n",
		filepath.Join(e.source, "objects/info/alternates"): filepath.ToSlash(objects) + "\n",
	}
	for name, contents := range files {
		if err := os.WriteFile(name, []byte(contents), 0600); err != nil {
			return nil, engineError("betterleaks_setup_failed")
		}
	}
	ok = true
	return e, nil
}

func (e *betterleaksEngine) Close() { _ = os.RemoveAll(e.work) }

func (e *betterleaksEngine) scan(ctx context.Context, sha string) ([]store.CredentialFinding, bool, error) {
	if !validSHA(sha) {
		return nil, false, engineError("git_read_failed")
	}
	scanCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	// Explicit first-parent merge diffs also cover secrets introduced by merge
	// conflict resolution. ^! handles root commits as well as ordinary commits.
	// --text retains scanning of ASCII credentials embedded in binary blobs.
	logOpts := sha + "^! --root --diff-merges=first-parent --no-renames --no-ext-diff --no-textconv" +
		" --no-notes --no-show-signature --no-decorate --no-color --format=medium --text --"
	data, code, err := runScanner(scanCtx, e.binary, e.work, maxReportBytes,
		"git", "--config", e.config, "--gitleaks-ignore-path", e.work,
		"--ignore-gitleaks-allow", "--no-banner", "--no-color", "--log-level", "fatal",
		"--report-format", "json", "--report-path", "-", "--exit-code", strconv.Itoa(leaksExitCode),
		"--max-target-megabytes", "0", "--max-archive-depth", "0", "--timeout", "295",
		// v1.10.1 creates its HTTP validation pool only when this flag is
		// true. No analyze/validate/revoke command or experimental mode runs.
		"--validation=false", "--validation-debug=false",
		"--unsafe-auto-load-config=false", "--trust-local-git-config=false",
		"--log-opts", logOpts, e.source)
	if err != nil {
		if scanCtx.Err() != nil {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			return nil, false, engineError("betterleaks_timeout")
		}
		return nil, false, err
	}
	if code != 0 && code != leaksExitCode {
		if code == 126 {
			return nil, false, engineError("betterleaks_incompatible")
		}
		return nil, false, engineError("betterleaks_scan_failed")
	}
	findings, err := parseBetterleaksReport(data, sha)
	if err != nil {
		return nil, false, err
	}
	if code == leaksExitCode && len(findings) == 0 || code == 0 && len(findings) != 0 {
		return nil, false, engineError("betterleaks_invalid_report")
	}
	e.addSourceContext(scanCtx, findings)
	return findings, true, nil
}

// Context is best effort and must never turn a valid scan into a failed scan.
// Group by exact archived location, not report Match (which is only a fragment).
func (e *betterleaksEngine) addSourceContext(ctx context.Context, findings []store.CredentialFinding) {
	type source struct{ sha, path string }
	groups := map[source][]int{}
	order := []source{}
	for i, f := range findings {
		if !validSHA(f.SHA) || !validReportPath(f.Path) || f.Line < 1 {
			continue
		}
		key := source{f.SHA, f.Path}
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], i)
	}
	contextCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	remainingRead, remainingText := credentialcontext.MaxReadBytes, credentialcontext.MaxContextBytes
	for _, key := range order {
		if contextCtx.Err() != nil || remainingRead <= 0 || remainingText <= 0 {
			return
		}
		indices := groups[key]
		lines := make([]int, 0, len(indices))
		for _, i := range indices {
			lines = append(lines, findings[i].Line)
		}
		// cat-file blob reads symlink contents as a blob, never a target.
		// The isolated view shares only objects, not mirror-local config.
		cmd := reader(contextCtx, e.source, "cat-file", "blob", key.sha+":"+key.path)
		contexts, consumed, _ := credentialcontext.ReadWithLimit(contextCtx, cmd, lines, remainingRead)
		remainingRead -= consumed
		for _, i := range indices {
			line, ok := contexts[findings[i].Line]
			if !ok || len(line.Text) > remainingText {
				continue
			}
			findings[i].SourceLine = line.Text
			findings[i].SourceLineAvailable = true
			findings[i].SourceLineTruncated = line.Truncated
			remainingText -= len(line.Text)
		}
	}
}

func parseBetterleaksReport(data []byte, sha string) ([]store.CredentialFinding, error) {
	if len(data) > maxReportBytes {
		return nil, engineError("betterleaks_report_too_large")
	}
	type finding struct {
		RuleID, Secret, File, Commit string
		StartLine                    int
		ComponentSets                []struct {
			Components []struct {
				RuleID, Secret string
				StartLine      int
				Optional       bool
			}
		}
	}
	// Decode incrementally to enforce finding/value budgets before retaining
	// the entire array. Unknown metadata fields are intentionally ignored.
	d := json.NewDecoder(bytes.NewReader(data))
	first, err := d.Token()
	if err != nil {
		return nil, engineError("betterleaks_invalid_report")
	}
	out := []store.CredentialFinding{}
	total, candidates := 0, 0
	type location struct {
		path, kind, value string
		line              int
	}
	seen := map[location]bool{}
	if first != nil {
		if first != json.Delim('[') {
			return nil, engineError("betterleaks_invalid_report")
		}
		for d.More() {
			var f finding
			if err := d.Decode(&f); err != nil {
				return nil, engineError("betterleaks_invalid_report")
			}
			if f.Commit != sha || !validSHA(f.Commit) || !validReportPath(f.File) {
				return nil, engineError("betterleaks_invalid_report")
			}
			add := func(rule, value string, line int) error {
				candidates++
				if candidates > maxFindings || len(value) > maxCredentialLen {
					return engineError("betterleaks_report_too_large")
				}
				if line < 1 || int64(line) > 1<<31-1 || value == "" ||
					!utf8.ValidString(value) || !validRuleID(rule) {
					return engineError("betterleaks_invalid_report")
				}
				key := location{f.File, "betterleaks:" + rule, value, line}
				if seen[key] {
					return nil
				}
				total += len(key.path) + len(key.kind) + len(key.value)
				if total > maxFindingBytes {
					return engineError("betterleaks_report_too_large")
				}
				seen[key] = true
				out = append(out, store.CredentialFinding{SHA: sha, Path: key.path, Line: line,
					Kind: key.kind, Value: value})
				return nil
			}
			if err := add(f.RuleID, f.Secret, f.StartLine); err != nil {
				return nil, err
			}
			// Betterleaks pairs related credentials (e.g. AWS ID + secret)
			// in the same source fragment. ComponentSet records have no
			// independent path/SHA: they inherit the parent finding's source.
			for _, set := range f.ComponentSets {
				for _, component := range set.Components {
					if component.Optional && component.Secret == "" {
						continue
					}
					if err := add(component.RuleID, component.Secret, component.StartLine); err != nil {
						return nil, err
					}
				}
			}
		}
		if end, err := d.Token(); err != nil || end != json.Delim(']') {
			return nil, engineError("betterleaks_invalid_report")
		}
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, engineError("betterleaks_invalid_report")
	}
	return out, nil
}

func validReportPath(p string) bool {
	return p != "" && len(p) <= 16<<10 && utf8.ValidString(p) &&
		!strings.ContainsAny(p, "\\\x00") && !strings.Contains(p, ":") &&
		!path.IsAbs(p) && path.Clean(p) == p && p != "." && p != ".." && !strings.HasPrefix(p, "../")
}

func validRuleID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}
