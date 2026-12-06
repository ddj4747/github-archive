package secretscan

import "githubarchive/internal/credentialrules"

// These files can contain credentials under arbitrary names, including
// format-specific entries such as netrc passwords and Docker auth records.
func credentialFile(name string) bool {
	return credentialrules.CredentialFile(name)
}
