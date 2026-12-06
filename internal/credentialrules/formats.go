package credentialrules

import (
	"encoding/base64"
	"encoding/json"
	"strings"
)

// A signed JWT is a credential-shaped literal, not a dotted code reference.
// Parsing checks structure only; it never validates or sends the token.
func signedJWT(value string) bool {
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return false
	}
	header, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return false
	}
	var claims struct {
		Alg string `json:"alg"`
	}
	if json.Unmarshal(header, &claims) != nil || claims.Alg == "" || strings.EqualFold(claims.Alg, "none") {
		return false
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	var payload map[string]json.RawMessage
	if json.Unmarshal(body, &payload) != nil || payload == nil {
		return false
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	return err == nil && len(signature) >= 16
}
