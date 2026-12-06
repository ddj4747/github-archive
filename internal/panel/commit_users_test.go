package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"githubarchive/internal/model"
	"githubarchive/internal/store"
)

func TestCommitUsersEmptyAndValidation(t *testing.T) {
	p, _ := credentialPanel(t)
	w := request(t, p, http.MethodGet, "/api/commit-users", "localhost:8765", "", "")
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d cache=%q", w.Code, w.Header().Get("Cache-Control"))
	}
	var result store.CommitUserPage
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Items == nil || result.Total != 0 || result.IndexedCommits != 0 {
		t.Fatalf("unexpected empty page: %+v", result)
	}
	for _, path := range []string{
		"/api/commit-users?kind=unknown",
		"/api/commit-users?q=" + strings.Repeat("x", 501),
	} {
		w := request(t, p, http.MethodGet, path, "localhost:8765", "", "")
		if w.Code != http.StatusBadRequest {
			t.Errorf("filter validation: %d", w.Code)
		}
	}
	w = request(t, p, http.MethodPost, "/api/commit-users", "localhost:8765", "http://localhost:8765", "")
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status %d", w.Code)
	}
	w = request(t, p, http.MethodGet, "/api/commit-users", "evil.example", "", "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("invalid host status %d", w.Code)
	}
}

func seedPanelCommitUsers(t *testing.T, db *store.Store) {
	t.Helper()
	ctx := context.Background()
	at := "2020-01-02T03:04:05Z"
	first, second := strings.Repeat("a", 40), strings.Repeat("b", 40)
	push := store.CommitUserPush{EventID: "one", Login: "pusher", At: at, Head: second, Raw: "{}"}
	when, err := time.Parse(time.RFC3339, at)
	if err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"repo:owner/repo", "user:pusher"} {
		if _, err := db.InsertEvent(model.ActivityEvent{
			Scope: scope, EventID: "one", Type: "PushEvent", Login: "pusher",
			RepoOwner: "owner", RepoName: "repo", At: when, Raw: "{}",
		}); err != nil {
			t.Fatal(err)
		}
	}
	commits := []store.CommitUserCommit{
		{SHA: first, Identities: []store.CommitUserIdentity{
			{Name: "<script>literal name</script>", Email: "first@example.test", Role: "author", At: at},
			{Name: "CI", Email: "second@example.test", Role: "committer", At: at},
		}},
		{SHA: second, Identities: []store.CommitUserIdentity{
			{Name: "Alias", Email: "second@example.test", Role: "author", At: at},
			{Name: "CI", Email: "second@example.test", Role: "committer", At: at},
		}},
	}
	for range 2 {
		for _, c := range commits {
			if err := db.SaveCommitUserCommit(ctx, "owner", "repo", c); err != nil {
				t.Fatal(err)
			}
		}
		if err := db.SaveCommitUserPush(ctx, "owner", "repo", push, commits, true); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCommitUsersEmailsAttributionFiltersAndPaging(t *testing.T) {
	p, db := credentialPanel(t)
	seedPanelCommitUsers(t, db)
	read := func(path string) store.CommitUserPage {
		t.Helper()
		w := request(t, p, http.MethodGet, path, "localhost:8765", "", "")
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		var page store.CommitUserPage
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		return page
	}
	page := read("/api/commit-users?kind=pusher&q=first%40example.test&limit=1")
	if page.Total != 1 || len(page.Items) != 1 || page.IndexedCommits != 2 {
		t.Fatalf("bad pusher page: %+v", page)
	}
	u := page.Items[0]
	if u.Login != "pusher" || u.Kind != "pusher" || len(u.Emails) != 2 || u.Commits != 2 ||
		len(u.Repositories) != 1 || u.Repositories[0] != "owner/repo" {
		t.Fatalf("pusher emails lost or duplicates inflated counts: %+v", u)
	}
	if u.Emails[1].Commits != 2 || len(u.Emails[1].Roles) != 2 {
		t.Fatalf("roles or counts incorrect: %+v", u.Emails)
	}
	if all := read("/api/commit-users?limit=1"); all.Items[0].Kind != "pusher" {
		t.Fatal("GitHub users were buried behind individual email identities")
	}
	// A user's pushed email is not silently assigned as that user's author identity.
	first := read("/api/commit-users?kind=identity&limit=1")
	second := read("/api/commit-users?kind=identity&limit=1&offset=1")
	if first.Total != 2 || second.Total != 2 || len(first.Items) != 1 || len(second.Items) != 1 ||
		first.Items[0].ID == second.Items[0].ID || first.Items[0].Login != "" {
		t.Fatalf("identity grouping/pagination incorrect: %+v / %+v", first, second)
	}
	if found := read("/api/commit-users?kind=identity&q=CI"); found.Total != 1 ||
		len(found.Items[0].Names) != 2 {
		t.Fatal("alias search dropped the complete name history")
	}
	if found := read("/api/commit-users?q=%25"); found.Total != 0 {
		t.Fatal("search interpreted SQL wildcards")
	}
	if found := read("/api/commit-users?kind=pusher&q=OWNER%2FREPO"); found.Total != 1 {
		t.Fatal("repository search failed")
	}
	if found := read("/api/commit-users?kind=identity&offset=2"); found.Total != 2 || len(found.Items) != 0 {
		t.Fatal("end-of-list pagination incorrect")
	}
	// Writing scanner state must not affect the independent identity history.
	if err := db.SaveCredentialCommit(context.Background(), "owner", "repo", strings.Repeat("c", 40), nil, true); err != nil {
		t.Fatal(err)
	}
	if found := read("/api/commit-users?kind=identity"); found.Total != 2 || found.IndexedCommits != 2 {
		t.Fatal("credential storage affected commit identities")
	}
}

func TestCommitUsersSurviveScannerDatabaseRecreation(t *testing.T) {
	p, db := credentialPanel(t)
	seedPanelCommitUsers(t, db)
	root := p.root
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "credentials.sqlite")); err != nil {
		t.Fatal(err)
	}
	reopened, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	page, err := reopened.ListCommitUsers(context.Background(), "", "pusher", 20, 0)
	if err != nil || page.Total != 1 || page.IndexedCommits != 2 || len(page.Items) != 1 || len(page.Items[0].Emails) != 2 {
		t.Fatalf("scanner reset changed email history: %+v %v", page, err)
	}
}

func TestCommitUsersNonASCIINameSearch(t *testing.T) {
	p, db := credentialPanel(t)
	err := db.SaveCommitUserCommit(context.Background(), "owner", "repo", store.CommitUserCommit{
		SHA: strings.Repeat("d", 40), Identities: []store.CommitUserIdentity{
			{Name: "Élodie Łucja", Email: "author@example.test", Role: "author", At: "2020-01-01T00:00:00Z"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	w := request(t, p, http.MethodGet, "/api/commit-users?q=%C3%89lodie", "localhost:8765", "", "")
	var page store.CommitUserPage
	if w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || page.Total != 1 {
		t.Fatalf("exact non-ASCII name was not searchable: %+v %v", page, err)
	}
}
