package credentialrules

import (
	"encoding/base64"
	"testing"
)

func TestEvaluatePrecision(t *testing.T) {
	for _, v := range []string{
		"true", "false", "null", "string", ")", "config.apiToken",
		"getAccessToken()", "ACCESS_TOKEN", "accessTokenValue",
		"${DATABASE_PASSWORD}", "{{ password }}", "your-secret-here",
		"example-password-123", "password123", "xxxxxxxxxxxxxxxxxxxxxx",
		"Optional[str]", "process.env.SECRET", "token_count",
		"123456789012345678901234567890", "0123456789abcdef0123456789abcdef",
	} {
		if ok, reason := Evaluate("secret_assignment", "config.py", v); ok || reason == "" {
			t.Errorf("accepted false positive case %d", len(v))
		}
	}
	for _, v := range []string{
		"orchardsaffronvelvet", "orchard-saffron-velvet-92",
		"V8mQ2zJ9rL4sN7wC6xH3bF5k", "cobalt meadow lantern 73",
		"sH6p_8ZdW2nY4vQ9kL3rF7bC",
	} {
		if ok, reason := Evaluate("secret_assignment", "config.py", v); !ok || reason != "" {
			t.Errorf("rejected synthetic positive, reason=%s", reason)
		}
	}
	for _, v := range []string{
		"postgres://localhost:5432/db", "redis://localhost",
		"mysql://root:password@localhost/db", "postgres://u:${PASSWORD}@host/db",
		"postgres://u:example-password@host/db",
	} {
		if ok, _ := Evaluate("connection_string", "", v); ok {
			t.Error("accepted URL without actual password")
		}
	}
	if ok, _ := Evaluate("connection_string", "", "postgres://u:orchard-saffron-velvet-92@localhost/db"); !ok {
		t.Error("rejected credential-bearing local URL")
	}
}

func TestPreciseNames(t *testing.T) {
	for _, name := range []string{"password", "DB_PASSWORD", "databasePassword", "apiKey", "APIKey", "clientSecret", "authToken", "access_key", "connectionString"} {
		if !SensitiveName(name) {
			t.Errorf("missing name %s", name)
		}
	}
	for _, name := range []string{"token_count", "tokenizer", "hasToken", "getToken", "passwordEnabled", "secretName", "tokenType", "max_tokens", "password_file", "api_key_id"} {
		if SensitiveName(name) {
			t.Errorf("metadata name %s", name)
		}
	}
}

func TestCredentialFileContents(t *testing.T) {
	positive := []struct{ path, value string }{
		{".env", "CUSTOM=V8mQ2zJ9rL4sN7wC6xH3bF5k"},
		{".netrc", "machine host.invalid login service password orchard-saffron-velvet-92"},
		{".git-credentials", "https://service:orchard-saffron-velvet-92@host.invalid"},
		{".aws/credentials", "[default]\naws_access_key_id=AKIAQ7W9E2R4T6Y8U3I5\naws_secret_access_key=V8mQ2zJ9rL4sN7wC6xH3bF5k"},
		{".aws/credentials", "[default]\naws_access_key_id=AKIAQ7W9E2R4T6Y8U3I5\n"},
		{".npmrc", "//registry.npmjs.org/:_authToken=V8mQ2zJ9rL4sN7wC6xH3bF5k"},
		{".docker/config.json", `{"auths":{"host.invalid":{"auth":"` + base64.StdEncoding.EncodeToString([]byte("service:orchard-saffron-velvet-92")) + `"}}}`},
	}
	for _, tc := range positive {
		if ok, reason := Evaluate("credential_file", tc.path, tc.value); !ok {
			t.Errorf("rejected %s: %s", tc.path, reason)
		}
	}
	for _, value := range []string{
		"DEBUG=true\nPORT=3000\nPUBLIC_URL=http://localhost\n",
		"PASSWORD=${PASSWORD}\n", "# PASSWORD=orchard-saffron-velvet-92\n",
		`{"auths":{"host.invalid":{"auth":"dXNlcjpwYXNzd29yZA=="}}}`,
		"machine host.invalid login user password example-password",
		"PUBLIC_HASH=V8mQ2zJ9rL4sN7wC6xH3bF5k",
		"CLIENT_ID=V8mQ2zJ9rL4sN7wC6xH3bF5k",
		"PUBLIC_VALUE=STATIC_VALUE_CONSTANT_WITH_DIGITS_923867451",
	} {
		if ok, _ := Evaluate("credential_file", ".env", value); ok {
			t.Error("accepted non-secret file")
		}
	}
}
