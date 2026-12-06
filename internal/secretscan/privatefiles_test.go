package secretscan

import (
	"strings"
	"testing"
)

func TestCredentialFilesCaptureArbitraryNamesAndFormats(t *testing.T) {
	for _, file := range []string{
		".env", "nested/.env.production.local", ".ENV.local", ".env.example",
		".netrc", "_netrc", ".npmrc", ".pypirc", ".dockercfg", ".git-credentials",
		".aws/credentials", "nested/.docker/config.json",
	} {
		t.Run(file, func(t *testing.T) {
			contents := "CUSTOM_SERVICE=opaque-fixture-value\nLOGIN=fixture-user\n"
			found, err := Detect(file, []byte(contents))
			if err != nil {
				t.Fatal(err)
			}
			if len(found) != 1 || found[0].Kind != "credential_file" ||
				found[0].Value != contents || found[0].Path != file || found[0].Line != 1 {
				t.Fatalf("credential file not captured: %s", file)
			}
		})
	}
	for _, file := range []string{"env.js", ".environment", "src/config.js", "aws/credentials"} {
		found, err := Detect(file, []byte("CUSTOM_SERVICE=opaque-fixture-value\n"))
		if err != nil || len(found) != 0 {
			t.Fatalf("ordinary file classified as credential file: %s", file)
		}
	}
	if found, err := Detect(".env", []byte(" \n\t")); err != nil || len(found) != 0 {
		t.Fatal("empty dotenv file classified as leak")
	}
}

func TestOversizedCredentialFileRemainsPartial(t *testing.T) {
	found, err := Detect(".env", []byte(strings.Repeat("x", maxCredentialLen+1)))
	if err == nil || len(found) != 1 || len(found[0].Value) != maxCredentialLen {
		t.Fatal("oversized credential file silently completed or lost partial finding")
	}
}
