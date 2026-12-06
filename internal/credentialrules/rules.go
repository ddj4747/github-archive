// Package credentialrules classifies credential candidates without accessing
// source history, storage, the network, or the filesystem.
package credentialrules

import (
	"encoding/base64"
	"encoding/json"
	"math"
	"net/url"
	"path"
	"regexp"
	"strings"
	"unicode"
)

const Version = 2

var providers = map[string]*regexp.Regexp{
	"github_token":   regexp.MustCompile(`^(?:gh[pousr]_[A-Za-z0-9]{20,255}|github_pat_[A-Za-z0-9_]{20,255})$`),
	"aws_access_key": regexp.MustCompile(`^(?:AKIA|ASIA)[A-Z0-9]{16}$`),
	"google_api_key": regexp.MustCompile(`^AIza[A-Za-z0-9_-]{35}$`),
	"stripe_key":     regexp.MustCompile(`^(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,255}$`),
	"slack_token":    regexp.MustCompile(`^xox[baprs]-[A-Za-z0-9-]{10,255}$`),
	"openai_key":     regexp.MustCompile(`^sk-(?:proj-|svcacct-)?[A-Za-z0-9_-]{20,255}$`),
	"npm_token":      regexp.MustCompile(`^npm_[A-Za-z0-9]{30,255}$`),
	"gitlab_token":   regexp.MustCompile(`^glpat-[A-Za-z0-9_-]{20,255}$`),
}

var camel = regexp.MustCompile(`([a-z0-9])([A-Z])`)
var acronym = regexp.MustCompile(`([A-Z])([A-Z][a-z])`)
var words = regexp.MustCompile(`[^a-z0-9]+`)
var identifier = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$.]*$`)
var opaqueToken = regexp.MustCompile(`^[A-Za-z0-9_+/=-]+$`)
var keyHeader = regexp.MustCompile(`-----BEGIN ((?:RSA |EC |DSA |OPENSSH |ENCRYPTED )?PRIVATE KEY)-----`)
var fileAssignment = regexp.MustCompile(`(?m)(?:^|[,{]|/:)[ \t]*(?:export[ \t]+)?["']?([A-Za-z_][A-Za-z0-9_.-]*)["']?[ \t]*[:=][ \t]*("(?:\\.|[^"\\])*"|'(?:\\.|[^'\\])*'|[^\r\n,}#]+)`)
var netrcPassword = regexp.MustCompile(`(?i)\bpassword\s+("[^"]+"|'[^']+'|[^\s]+)`)
var credentialURL = regexp.MustCompile(`(?i)[a-z][a-z0-9+.-]*://[^\s"'<>]+`)

// SensitiveName requires a complete secret-name suffix, not a substring.
// In particular token_count, tokenizer, hasToken and password_enabled are metadata.
func SensitiveName(name string) bool {
	name = acronym.ReplaceAllString(name, "${1}_${2}")
	name = camel.ReplaceAllString(name, "${1}_${2}")
	parts := words.Split(strings.ToLower(name), -1)
	if len(parts) == 0 {
		return false
	}
	for _, p := range parts {
		switch p {
		case "has", "is", "get", "set", "require", "requires", "enable", "disable", "validate":
			return false
		}
	}
	switch parts[len(parts)-1] {
	case "password", "passwd", "pwd", "secret", "token":
		return true
	}
	joined := strings.Join(parts, "_")
	for _, suffix := range []string{"api_key", "apikey", "access_key", "private_key", "connection_string", "database_url", "db_url"} {
		if joined == suffix || strings.HasSuffix(joined, "_"+suffix) {
			return true
		}
	}
	return false
}

func placeholder(v string) bool {
	lower := strings.ToLower(strings.TrimSpace(v))
	if lower == "" || strings.ContainsAny(lower, "<>{}") ||
		strings.Contains(lower, "${") || strings.Contains(lower, "$(") ||
		strings.Contains(lower, "{{") || strings.HasPrefix(lower, "$") {
		return true
	}
	for _, s := range []string{"example", "placeholder", "changeme", "change-me", "change_me", "your_", "your-", "insert_", "replace_", "dummy", "redacted", "fixture", "not-a-", "not_a-"} {
		if strings.Contains(lower, s) {
			return true
		}
	}
	switch lower {
	case "true", "false", "null", "none", "nil", "undefined", "string", "str", "bool", "boolean", "number", "int", "object", "password", "secret", "token", "admin", "root", "test", "testing", "default", "password123", "12345678", "qwerty", "optional", "my-password", "supersecret", "mysecretpassword", "correcthorsebatterystaple", "this-is-a-secret", "super-secret-password", "my-secret-password", "very-secret-password", "verysecretpassword", "secret-password":
		return true
	}
	return false
}

func diversity(v string) (int, float64) {
	counts := map[rune]int{}
	total := 0
	for _, r := range v {
		counts[r]++
		total++
	}
	entropy := 0.0
	for _, n := range counts {
		p := float64(n) / float64(total)
		entropy -= p * math.Log2(p)
	}
	return len(counts), entropy
}

func highEntropyToken(v string) bool {
	if len(v) < 24 || !opaqueToken.MatchString(v) ||
		(strings.ToUpper(v) == v && strings.Contains(v, "_")) {
		return false
	}
	digit := false
	for _, r := range v {
		digit = digit || unicode.IsDigit(r)
	}
	n, entropy := diversity(v)
	return digit && n >= 12 && entropy >= 3.8
}

// PlausibleValue is deliberately conservative for legacy bare identifiers:
// short alphabetic words, camelCase names, CONSTANT_NAMES and dotted references
// are ambiguous without source and are suppressed. Long distinctive lowercase
// passphrases survive; this necessarily cannot distinguish every identifier.
func PlausibleValue(v string) bool {
	v = strings.TrimSpace(v)
	if placeholder(v) || len(v) < 10 || len(v) > 65536 {
		return false
	}
	if strings.HasPrefix(v, "./") || strings.HasPrefix(v, "../") ||
		strings.HasPrefix(v, `.\`) || strings.HasPrefix(v, `..\`) ||
		strings.HasPrefix(v, "?") && identifier.MatchString(v[1:]) {
		return false
	}
	if strings.Contains(v, "://") {
		return validURL(v)
	}
	if signedJWT(v) {
		return true
	}
	if strings.ContainsAny(v, "()[];`") || strings.Contains(v, "=>") ||
		strings.Contains(v, " + ") || strings.Contains(v, "\\n") {
		return false
	}
	lower := strings.ToLower(v)
	if strings.Contains(lower, "abcdefghijklmnopqrstuvwxyz") ||
		strings.Contains(lower, "0123456789abcdef") {
		return false
	}
	letter := false
	for _, r := range v {
		letter = letter || unicode.IsLetter(r)
	}
	if !letter {
		return false
	}
	n, entropy := diversity(v)
	if n < 6 {
		return false
	}
	if highEntropyToken(v) {
		return true
	}
	if identifier.MatchString(v) {
		if strings.ContainsAny(v, "._$") || strings.ToUpper(v) == v {
			return false
		}
		if strings.ToLower(v) == v {
			return len(v) >= 16 && n >= 8
		}
		digit := false
		for _, r := range v {
			digit = digit || unicode.IsDigit(r)
		}
		return digit && len(v) >= 16 && entropy >= 3.2
	}
	return entropy >= 2.8
}

func validURL(v string) bool {
	u, err := url.Parse(v)
	if err != nil || u.Host == "" || u.User == nil {
		return false
	}
	pass, ok := u.User.Password()
	return ok && PlausibleValue(pass)
}

// CredentialFile identifies formats to inspect; a name alone is never evidence.
func CredentialFile(name string) bool {
	name = strings.ToLower(strings.ReplaceAll(name, "\\", "/"))
	base := path.Base(name)
	if base == ".env" || strings.HasPrefix(base, ".env.") {
		return true
	}
	switch base {
	case ".netrc", "_netrc", ".npmrc", ".pypirc", ".dockercfg", ".git-credentials":
		return true
	}
	return name == ".aws/credentials" || strings.HasSuffix(name, "/.aws/credentials") ||
		name == ".docker/config.json" || strings.HasSuffix(name, "/.docker/config.json")
}

// ConfigFile permits bare values only in declarative configuration formats.
func ConfigFile(name string) bool {
	if CredentialFile(name) {
		return true
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".json", ".yaml", ".yml", ".toml", ".ini", ".cfg", ".conf", ".config", ".properties", ".env":
		return true
	}
	return false
}

func unquote(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && (s[0] == '"' || s[0] == '\'') && s[len(s)-1] == s[0] {
		return s[1 : len(s)-1]
	}
	return s
}

func metadataName(name string) bool {
	name = strings.ToLower(camel.ReplaceAllString(name, "${1}_${2}"))
	parts := words.Split(name, -1)
	switch parts[len(parts)-1] {
	case "id", "hash", "sha", "checksum", "digest", "uuid", "version", "count", "port", "url", "path", "file", "host", "name":
		return true
	}
	return strings.Contains(name, "public_key")
}

func fileHasCredential(name, value string) bool {
	base := strings.ToLower(path.Base(name))
	dotenv := base == ".env" || strings.HasPrefix(base, ".env.")
	for _, m := range fileAssignment.FindAllStringSubmatchIndex(value, -1) {
		lineStart := strings.LastIndex(value[:m[0]], "\n") + 1
		prefix := strings.TrimSpace(value[lineStart:m[0]])
		if strings.HasPrefix(prefix, "#") || strings.HasPrefix(prefix, ";") {
			continue
		}
		key, v := value[m[2]:m[3]], unquote(value[m[4]:m[5]])
		for kind := range providers {
			if accepted, _ := Evaluate(kind, name, v); accepted {
				return true
			}
		}
		if SensitiveName(key) && PlausibleValue(v) {
			return true
		}
		// Arbitrary dotenv names need stronger evidence than a named password.
		if dotenv && !metadataName(key) && !placeholder(v) && highEntropyToken(v) && !strings.HasPrefix(v, "/") {
			return true
		}
	}
	for _, line := range strings.Split(value, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		for _, m := range netrcPassword.FindAllStringSubmatch(line, -1) {
			if PlausibleValue(unquote(m[1])) {
				return true
			}
		}
		for _, v := range credentialURL.FindAllString(line, -1) {
			if validURL(v) {
				return true
			}
		}
	}
	// Docker's auth field is base64(user:password), not itself a password.
	var document any
	if json.Unmarshal([]byte(value), &document) == nil {
		return jsonCredential(document)
	}
	return false
}

func jsonCredential(node any) bool {
	switch n := node.(type) {
	case map[string]any:
		for k, v := range n {
			if s, ok := v.(string); ok {
				if strings.EqualFold(k, "auth") {
					decoded, err := base64.StdEncoding.DecodeString(s)
					if err == nil {
						_, pass, found := strings.Cut(string(decoded), ":")
						if found && PlausibleValue(pass) {
							return true
						}
					}
				} else if SensitiveName(k) && PlausibleValue(s) {
					return true
				}
			}
			if jsonCredential(v) {
				return true
			}
		}
	case []any:
		for _, v := range n {
			if jsonCredential(v) {
				return true
			}
		}
	}
	return false
}

// Evaluate applies the same context-free policy to old rows and new findings.
// Reasons are fixed, non-sensitive codes; accepted candidates have no reason.
func Evaluate(kind, path, value string) (accepted bool, reason string) {
	v := strings.TrimSpace(value)
	if re, ok := providers[kind]; ok {
		if re.MatchString(v) && !placeholder(v) {
			// A provider prefix is strong evidence; do not impose generic entropy.
			return true, ""
		}
		return false, "provider_placeholder_or_invalid"
	}
	switch kind {
	case "private_key":
		m := keyHeader.FindStringSubmatchIndex(v)
		if m != nil && !placeholder(v[m[1]:]) {
			body := v[m[1]:]
			if end := strings.Index(body, "-----END "); end >= 0 {
				body = body[:end]
			}
			body = strings.Join(strings.Fields(body), "")
			if len(body) >= 16 {
				return true, ""
			}
		}
		return false, "private_key_placeholder_or_invalid"
	case "connection_string":
		if validURL(v) {
			return true, ""
		}
		return false, "url_without_password"
	case "secret_assignment":
		if PlausibleValue(v) {
			return true, ""
		}
		return false, "nonliteral_or_low_information"
	case "credential_file":
		if CredentialFile(path) && fileHasCredential(path, v) {
			return true, ""
		}
		return false, "file_without_credentials"
	default:
		return false, "unknown_kind"
	}
}
