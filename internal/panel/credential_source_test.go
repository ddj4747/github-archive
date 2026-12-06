package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"githubarchive/internal/store"
)

func credentialSourceURL(sha string, line string) string {
	return "/api/credentials/source?" + url.Values{
		"owner": {"fixture"}, "name": {"repository"}, "sha": {sha},
		"path": {".env"}, "line": {line},
	}.Encode()
}

func TestCredentialSourceSavedWithoutMirror(t *testing.T) {
	p, db := credentialPanel(t)
	sha := strings.Repeat("a", 40)
	const line = "  SERVICE_KEY = \"synthetic-value\"; // <img src=x onerror=alert(1)>  "
	if err := db.SaveCredentialCommit(context.Background(), "fixture", "repository", sha, []store.CredentialFinding{{
		Path: ".env", Line: 2, Kind: "betterleaks:fixture", Value: "synthetic-value",
		SourceLine: line, SourceLineAvailable: true,
	}}, true); err != nil {
		t.Fatal(err)
	}
	w := request(t, p, http.MethodGet, credentialSourceURL(sha, "2"), "localhost:8765", "", "")
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("saved source context requires a mirror or can be cached")
	}
	var result credentialSource
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || !result.SourceLineAvailable ||
		result.SourceLine != line || result.SourceLineTruncated {
		t.Fatal("saved source line was not returned intact")
	}
	w = request(t, p, http.MethodGet, "/api/credentials?grouped=1", "localhost:8765", "", "")
	var page store.CredentialPage
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || len(page.Items) != 1 ||
		page.Items[0].SourceLine != line || !page.Items[0].SourceLineAvailable {
		t.Fatal("credential list omitted saved source line")
	}
}

func credentialSourceMirror(t *testing.T, p *Server, content string) string {
	t.Helper()
	mirror := filepath.Join(p.root, "repos", "fixture", "repository", "mirror.git")
	if err := os.MkdirAll(filepath.Dir(mirror), 0700); err != nil {
		t.Fatal(err)
	}
	git := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
			"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid",
			"GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid")
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal("cannot create isolated source fixture")
		}
		return strings.TrimSpace(string(out))
	}
	git("", "init", "--bare", "-q", mirror)
	blob := git(content, "--git-dir="+mirror, "hash-object", "-w", "--stdin")
	tree := git("100644 blob "+blob+"\t.env\n", "--git-dir="+mirror, "mktree")
	sha := git("source fixture\n", "--git-dir="+mirror, "-c", "commit.gpgsign=false", "commit-tree", tree)
	git("", "--git-dir="+mirror, "update-ref", "refs/keep/"+sha, sha)
	return sha
}

func TestCredentialSourceReadsLegacyExactArchivedLine(t *testing.T) {
	for _, tc := range []struct {
		name, line string
		truncated  bool
	}{
		{"crlf", "\tSERVICE_KEY = \"synthetic-value\" # original trailing comment  ", false},
		{"long", "SERVICE_KEY = \"" + strings.Repeat("x", 70<<10) + "\"", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, db := credentialPanel(t)
			sha := credentialSourceMirror(t, p, "# before\r\n"+tc.line+"\r\nlast without newline")
			if err := db.SaveCredentialCommit(context.Background(), "fixture", "repository", sha, []store.CredentialFinding{{
				Path: ".env", Line: 2, Kind: "betterleaks:fixture", Value: "synthetic-value",
			}}, true); err != nil {
				t.Fatal(err)
			}
			w := request(t, p, http.MethodGet, credentialSourceURL(sha, "2"), "localhost:8765", "", "")
			var result credentialSource
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil ||
				!result.SourceLineAvailable || result.SourceLineTruncated != tc.truncated {
				t.Fatal("legacy archived context unavailable or truncation not explicit")
			}
			if tc.truncated {
				if len(result.SourceLine) > 64<<10 || !strings.HasPrefix(tc.line, result.SourceLine) {
					t.Fatal("overlong source line was not bounded")
				}
			} else if result.SourceLine != tc.line {
				t.Fatal("source context lost assignment, whitespace or comment")
			}
			// A nearby unrecorded location must not become an arbitrary blob API.
			w = request(t, p, http.MethodGet, credentialSourceURL(sha, "1"), "localhost:8765", "", "")
			if w.Code != http.StatusNotFound {
				t.Fatal("unrecorded source location was accessible")
			}
		})
	}
}

func TestCredentialSourceValidationAndUnavailable(t *testing.T) {
	p, db := credentialPanel(t)
	sha := strings.Repeat("a", 40)
	if err := db.SaveCredentialCommit(context.Background(), "fixture", "repository", sha, []store.CredentialFinding{{
		Path: ".env", Line: 2, Kind: "betterleaks:fixture", Value: "synthetic-value",
	}}, true); err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"0", "-1", "2147483648", "invalid"} {
		w := request(t, p, http.MethodGet, credentialSourceURL(sha, line), "localhost:8765", "", "")
		if w.Code != http.StatusBadRequest {
			t.Fatal("invalid source line accepted")
		}
	}
	base := credentialSourceURL(sha, "2")
	for _, suffix := range []string{"&path=../outside", "&owner=..", "&sha=HEAD"} {
		// Put the invalid value first because URL.Query.Get uses the first.
		parts := strings.SplitN(suffix[1:], "=", 2)
		u, _ := url.Parse(base)
		q := u.Query()
		q.Set(parts[0], parts[1])
		u.RawQuery = q.Encode()
		w := request(t, p, http.MethodGet, u.String(), "localhost:8765", "", "")
		if w.Code != http.StatusBadRequest {
			t.Fatal("invalid finding location accepted")
		}
	}
	w := request(t, p, http.MethodGet, base, "localhost:8765", "", "")
	if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "synthetic-value") {
		t.Fatal("missing mirror was not handled without leaking a value")
	}
	w = request(t, p, http.MethodPost, base, "localhost:8765", "http://localhost:8765", "")
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatal("source endpoint accepted a write")
	}
	w = request(t, p, http.MethodGet, base, "evil.example", "", "")
	if w.Code != http.StatusForbidden {
		t.Fatal("source endpoint bypassed host protection")
	}
}
