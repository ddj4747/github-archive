package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"githubarchive/internal/store"
)

func credentialPanel(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	root := t.TempDir()
	configPath := filepath.Join(root, "config.yaml")
	content := "data_root: '" + filepath.ToSlash(filepath.Join(root, "data")) + "'\nusers:\n  - login: fixture\n"
	if err := os.WriteFile(configPath, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(filepath.Join(root, "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	p, err := Open(configPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p, db
}

func TestCredentialsEmptyAndValidation(t *testing.T) {
	p, _ := credentialPanel(t)
	w := request(t, p, http.MethodGet, "/api/credentials?limit=20", "localhost:8765", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("credential response can be cached")
	}
	var result store.CredentialPage
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	var raw struct {
		Items []json.RawMessage `json:"items"`
		Total int               `json:"total"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &raw); err != nil || raw.Items == nil || raw.Total != 0 {
		t.Fatalf("unexpected empty page: %s, %v", w.Body.String(), err)
	}
	for _, path := range []string{
		"/api/credentials?owner=..",
		"/api/credentials?name=a%2Fb",
		"/api/credentials?q=" + strings.Repeat("a", 501),
	} {
		w := request(t, p, http.MethodGet, path, "localhost:8765", "", "")
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d", path[:min(60, len(path))], w.Code)
		}
	}
	w = request(t, p, http.MethodPost, "/api/credentials", "localhost:8765", "http://localhost:8765", "")
	if w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status %d", w.Code)
	}
	w = request(t, p, http.MethodGet, "/api/credentials", "evil.example", "", "")
	if w.Code != http.StatusForbidden {
		t.Fatalf("invalid host status %d", w.Code)
	}
}

func TestCredentialsFindingsPagingAndFilters(t *testing.T) {
	p, db := credentialPanel(t)
	ctx := context.Background()
	sha := strings.Repeat("a", 40)
	findings := []store.CredentialFinding{
		{Path: ".env", Line: 1, Kind: "env", Value: "synthetic-credential"},
		{Path: "config.js", Line: 2, Kind: "api_key", Value: "<img src=x onerror=alert(1)>"},
		{Path: "private.pem", Line: 1, Kind: "private_key", Value: "synthetic-private-key"},
	}
	for range 2 {
		if err := db.SaveCredentialCommit(ctx, "Alpha", "demo", sha, findings, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.SaveCredentialCommit(ctx, "Beta", "other", sha, findings[:1], true); err != nil {
		t.Fatal(err)
	}
	if err := db.EnqueueCredentials(ctx, "Alpha", "demo"); err != nil {
		t.Fatal(err)
	}
	read := func(path string) store.CredentialPage {
		t.Helper()
		w := request(t, p, http.MethodGet, path, "localhost:8765", "", "")
		if w.Code != http.StatusOK {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		var page store.CredentialPage
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		return page
	}
	first := read("/api/credentials?limit=2")
	second := read("/api/credentials?limit=2&offset=2")
	if first.Total != 4 || len(first.Items) != 2 || len(second.Items) != 2 ||
		first.Items[1].Path == second.Items[0].Path || first.ScannedCommits != 2 {
		t.Fatalf("bad pagination or dedup: %+v / %+v", first, second)
	}
	filtered := read("/api/credentials?owner=alpha&name=DEMO&q=config.js&limit=1")
	if filtered.Total != 1 || len(filtered.Items) != 1 || filtered.Items[0].Value != findings[1].Value ||
		filtered.Items[0].SHA != sha || filtered.ScannedCommits != 1 || filtered.Queue.Pending != 1 {
		t.Fatalf("bad filtered findings: %+v", filtered)
	}
	if page := read("/api/credentials?q=%25"); page.Total != 0 || len(page.Items) != 0 {
		t.Fatal("search interpreted SQL wildcards")
	}
	if page := read("/api/credentials?limit=2&offset=4"); page.Total != 4 || len(page.Items) != 0 {
		t.Fatal("end-of-list pagination mismatch")
	}
}
