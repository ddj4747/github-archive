package secretscan

import (
	"path"
	"strings"
)

// These files can contain credentials under arbitrary names, including
// format-specific entries such as netrc passwords and Docker auth records.
func credentialFile(name string) bool {
	name = strings.ToLower(name)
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
