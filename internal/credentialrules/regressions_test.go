package credentialrules

import (
	"encoding/base64"
	"testing"
)

func TestPathsAndNullableTypesAreNotCredentialValues(t *testing.T) {
	for _, value := range []string{
		"./src/security.php", "../config/token.json", `.\config\password.cfg`,
		"?AuthenticationToken", "?AccessTokenInterface",
	} {
		if accepted, _ := Evaluate("secret_assignment", "source.php", value); accepted {
			t.Fatal("path or nullable type accepted as a credential")
		}
	}
}

func TestSignedJWTIsNotMistakenForCodeReference(t *testing.T) {
	encode := base64.RawURLEncoding.EncodeToString
	token := encode([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." +
		encode([]byte(`{"sub":"synthetic-user","exp":2000000000}`)) + "." +
		encode([]byte("J7q4V9m2R6x8N3t5L1w0K2d9C4b6S8y3"))
	if accepted, _ := Evaluate("secret_assignment", "config.js", token); !accepted {
		t.Fatal("signed JWT was filtered as a code reference")
	}
	for _, value := range []string{
		"process.env.API_TOKEN", "settings.authentication.token",
		encode([]byte(`{"alg":"none"}`)) + "." + encode([]byte(`{"sub":"synthetic-user"}`)) + ".",
	} {
		if accepted, _ := Evaluate("secret_assignment", "config.js", value); accepted {
			t.Fatal("non-credential dotted value accepted")
		}
	}
}
