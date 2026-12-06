package secretscan

import (
	"testing"

	"githubarchive/internal/credentialrules"
)

func TestSourcePrecision(t *testing.T) {
	source := `
token_count = 9000
tokenizer = "orchard-saffron-velvet-92"
hasToken = "orchard-saffron-velvet-92"
password = true
password = false
password = null
password: string
password = config.password
password = getPassword()
password = PASSWORD_CONSTANT
password = "string"
password = "${DATABASE_PASSWORD}"
password = "{{ password }}"
password == "orchard-saffron-velvet-92"
password = "orchard-saffron-velvet-92" + suffix
password = ` + "`orchard-${suffix}-velvet-92`" + `
`
	for _, name := range []string{"config.py", "config.js", "config.go", "source"} {
		found, err := Detect(name, []byte(source))
		if err != nil || len(found) != 0 {
			t.Fatalf("source false positives for %s: count=%d err=%v", name, len(found), err)
		}
	}
	for _, source := range []string{
		`const dbPassword = "orchard-saffron-velvet-92";`,
		`const settings = {apiKey: "V8mQ2zJ9rL4sN7wC6xH3bF5k"};`,
		`password = "orchardsaffronvelvet"`,
		"password := `orchard-saffron-velvet-92`",
		`def connect(password="orchard-saffron-velvet-92"):`,
		`function connect(password="orchard-saffron-velvet-92") {}`,
		`client = Service(api_key="V8mQ2zJ9rL4sN7wC6xH3bF5k")`,
		`const connect = (password="orchard-saffron-velvet-92") => {}`,
	} {
		found, err := Detect("source.js", []byte(source))
		if err != nil || len(found) != 1 {
			t.Fatalf("source positive: count=%d err=%v", len(found), err)
		}
		for _, f := range found {
			if accepted, _ := credentialrules.Evaluate(f.Kind, f.Path, f.Value); !accepted {
				t.Fatal("new and historical policy diverged")
			}
		}
	}
}

func TestFileNameAndURLAreNotEvidence(t *testing.T) {
	for _, path := range []string{".env", ".netrc", ".git-credentials", ".docker/config.json"} {
		found, err := Detect(path, []byte("DEBUG=true\nPASSWORD=null\nURL=postgres://localhost:5432/db\n"))
		if err != nil || len(found) != 0 {
			t.Fatalf("non-secret credential file %s: count=%d err=%v", path, len(found), err)
		}
	}
}
