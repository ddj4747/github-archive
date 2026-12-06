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
			contents := "CUSTOM_SERVICE=V8mQ2zJ9rL4sN7wC6xH3bF5k\nLOGIN=service-user\n"
			switch file {
			case ".netrc", "_netrc":
				contents = "machine host.invalid login service password orchard-saffron-velvet-92\n"
			case ".npmrc":
				contents = "//registry.npmjs.org/:_authToken=V8mQ2zJ9rL4sN7wC6xH3bF5k\n"
			case ".pypirc":
				contents = "[pypi]\npassword=orchard-saffron-velvet-92\n"
			case ".dockercfg", "nested/.docker/config.json":
				contents = `{"auths":{"host.invalid":{"password":"orchard-saffron-velvet-92"}}}`
			case ".git-credentials":
				contents = "https://service:orchard-saffron-velvet-92@host.invalid\n"
			case ".aws/credentials":
				contents = "[default]\naws_secret_access_key=V8mQ2zJ9rL4sN7wC6xH3bF5k\n"
			}
			found, err := Detect(file, []byte(contents))
			if err != nil {
				t.Fatal(err)
			}
			captured := 0
			for _, finding := range found {
				if finding.Kind == "credential_file" && finding.Value == contents && finding.Path == file && finding.Line == 1 {
					captured++
				}
			}
			if captured != 1 {
				t.Fatalf("credential file not captured: %s", file)
			}
		})
	}
	for _, file := range []string{"env.js", ".environment", "src/config.js", "aws/credentials"} {
		found, err := Detect(file, []byte("CUSTOM_SERVICE=V8mQ2zJ9rL4sN7wC6xH3bF5k\n"))
		if err != nil || len(found) != 0 {
			t.Fatalf("ordinary file classified as credential file: %s", file)
		}
	}
	if found, err := Detect(".env", []byte(" \n\t")); err != nil || len(found) != 0 {
		t.Fatal("empty dotenv file classified as leak")
	}
}

func TestOversizedCredentialFileRemainsPartial(t *testing.T) {
	found, err := Detect(".env", []byte("CUSTOM_SERVICE=V8mQ2zJ9rL4sN7wC6xH3bF5k\n"+strings.Repeat("x", maxCredentialLen+1)))
	if err == nil || len(found) != 1 || len(found[0].Value) != maxCredentialLen {
		t.Fatal("oversized credential file silently completed or lost partial finding")
	}
}
