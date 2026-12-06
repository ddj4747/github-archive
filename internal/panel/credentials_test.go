package panel

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"githubarchive/internal/model"
	"githubarchive/internal/store"
	"modernc.org/sqlite"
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
		{Path: ".env", Line: 1, Kind: "secret_assignment", Value: "Q7!vR2mL9@kN5xT8"},
		{Path: "config.js", Line: 2, Kind: "secret_assignment", Value: "kP4#dN8!bT2@rW6y"},
		{Path: "private.pem", Line: 1, Kind: "github_token", Value: "ghp_7sF3qN8wR2vK9mP4xL6bT1cY5hJ0dG8aE2uZ"},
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

func TestCredentialsGroupedAndFilteredCandidates(t *testing.T) {
	p, db := credentialPanel(t)
	ctx := context.Background()
	const token = "ghp_7sF3qN8wR2vK9mP4xL6bT1cY5hJ0dG8aE2uZ"
	for _, sha := range []string{strings.Repeat("a", 40), strings.Repeat("b", 40)} {
		if err := db.SaveCredentialCommit(ctx, "owner", "repo", sha, []store.CredentialFinding{
			{Path: "config.js", Line: 2, Kind: "github_token", Value: token},
			{Path: "config.js", Line: 5, Kind: "secret_assignment", Value: "true"},
		}, true); err != nil {
			t.Fatal(err)
		}
	}
	read := func(query string) store.CredentialPage {
		t.Helper()
		w := request(t, p, http.MethodGet, "/api/credentials?"+query, "localhost:8765", "", "")
		if w.Code != http.StatusOK {
			t.Fatalf("status %d", w.Code)
		}
		var page store.CredentialPage
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		return page
	}
	if page := read("grouped=1"); page.Total != 1 || len(page.Items) != 1 ||
		page.Items[0].Occurrences != 2 || page.Suppressed != 2 {
		t.Fatalf("grouped review counts total=%d items=%d hidden=%d", page.Total, len(page.Items), page.Suppressed)
	}
	if page := read(""); page.Total != 2 || len(page.Items) != 2 {
		t.Fatal("default per-commit response changed")
	}
	if page := read("grouped=1&limit=1&offset=1"); page.Total != 1 || len(page.Items) != 0 {
		t.Fatal("hidden candidates affected visible pagination")
	}
	if page := read("grouped=1&include_suppressed=1"); page.Total != 2 || len(page.Items) != 2 {
		t.Fatal("filtered candidates cannot be inspected")
	} else {
		n := 0
		for _, f := range page.Items {
			if f.Suppressed && f.SuppressionReason != "" {
				n++
			}
		}
		if n != 1 {
			t.Fatal("filtered group missing reason")
		}
	}
	if page := read("grouped=1&q=true"); page.Total != 0 || page.Suppressed != 2 {
		t.Fatal("search bypassed precision filtering")
	}
}

func TestCredentialSidecarAndEventsAreIndependent(t *testing.T) {
	p, db := credentialPanel(t)
	for _, file := range []string{"archive.sqlite", "credentials.sqlite"} {
		if _, err := os.Stat(filepath.Join(p.root, file)); err != nil {
			t.Fatal(err)
		}
	}
	_, err := db.InsertEvent(model.ActivityEvent{
		Scope: "repo:owner/repo", EventID: "sidecar-test", Type: "PushEvent",
		RepoOwner: "owner", RepoName: "repo", At: time.Now().UTC(), Raw: "{}",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SaveCredentialCommit(context.Background(), "owner", "repo", strings.Repeat("a", 40), []store.CredentialFinding{
		{Path: ".env", Line: 1, Kind: "secret_assignment", Value: "Q7!vR2mL9@kN5xT8"},
	}, true); err != nil {
		t.Fatal(err)
	}
	var mainTables, sideTables int
	if err := p.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN
		('credential_findings','credential_commits','credential_queue','credential_reviews','credential_review_progress')`).Scan(&mainTables); err != nil {
		t.Fatal(err)
	}
	if err := p.credentialDB.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN
		('activity_events','ref_changes','poll_cursors')`).Scan(&sideTables); err != nil {
		t.Fatal(err)
	}
	if mainTables != 0 || sideTables != 0 {
		t.Fatalf("databases mix unrelated domains: main=%d sidecar=%d", mainTables, sideTables)
	}
	events := request(t, p, http.MethodGet, "/api/events", "localhost:8765", "", "")
	var eventPage struct {
		Items []struct {
			EventID string `json:"event_id"`
		} `json:"items"`
	}
	if events.Code != http.StatusOK || json.Unmarshal(events.Body.Bytes(), &eventPage) != nil ||
		len(eventPage.Items) != 1 || eventPage.Items[0].EventID != "sidecar-test" {
		t.Fatal("event endpoint changed during credential separation")
	}
	credentials := request(t, p, http.MethodGet, "/api/credentials?grouped=1", "localhost:8765", "", "")
	var page store.CredentialPage
	if credentials.Code != http.StatusOK || json.Unmarshal(credentials.Body.Bytes(), &page) != nil ||
		page.Total != 1 || page.ScannedCommits != 1 {
		t.Fatal("credential endpoint did not read the sidecar")
	}
}

func legacyCredentialPanelConfig(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	sqlite.StrictPragmas(true)
	legacy, err := sql.Open("sqlite", filepath.Join(root, "archive.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	for _, query := range []string{
		`CREATE TABLE poll_cursors(feed TEXT PRIMARY KEY,cursor TEXT NOT NULL)`,
		`INSERT INTO poll_cursors VALUES('repo-events:owner/repo','retained-cursor')`,
		`CREATE TABLE credential_findings(owner TEXT,name TEXT,sha TEXT,path TEXT,line INTEGER,kind TEXT,value TEXT,
			PRIMARY KEY(owner,name,sha,path,line,kind,value))`,
		`INSERT INTO credential_findings VALUES('owner','repo','aaa','.env',1,'secret_assignment','Q7!vR2mL9@kN5xT8')`,
		`CREATE TABLE credential_commits(owner TEXT,name TEXT,sha TEXT,PRIMARY KEY(owner,name,sha))`,
		`INSERT INTO credential_commits VALUES('owner','repo','aaa')`,
		`CREATE TABLE credential_queue(owner TEXT COLLATE NOCASE,name TEXT COLLATE NOCASE,generation INTEGER NOT NULL DEFAULT 1,
			state TEXT NOT NULL DEFAULT 'pending',attempts INTEGER NOT NULL DEFAULT 0,retry_at INTEGER NOT NULL DEFAULT 0,
			error TEXT NOT NULL DEFAULT '',PRIMARY KEY(owner,name))`,
		`INSERT INTO credential_queue(owner,name,state) VALUES('owner','repo','completed')`,
	} {
		if _, err := legacy.Exec(query); err != nil {
			legacy.Close()
			t.Fatal(err)
		}
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(configPath, []byte("data_root: '"+filepath.ToSlash(root)+"'\nusers:\n  - login: fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return configPath, root
}

func TestPanelMigratesLegacyCredentialsBeforeServing(t *testing.T) {
	configPath, _ := legacyCredentialPanelConfig(t)
	p, err := Open(configPath)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	w := request(t, p, http.MethodGet, "/api/credentials", "localhost:8765", "", "")
	var page store.CredentialPage
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil ||
		page.Total != 1 || page.ScannedCommits != 1 {
		t.Fatal("panel failed to serve migrated credential history")
	}
	var cursor string
	if err := p.db.QueryRow(`SELECT cursor FROM poll_cursors WHERE feed='repo-events:owner/repo'`).Scan(&cursor); err != nil || cursor != "retained-cursor" {
		t.Fatal("migration changed the event cursor")
	}
	var leftovers int
	if err := p.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='credential_findings'`).Scan(&leftovers); err != nil || leftovers != 0 {
		t.Fatal("legacy findings were not moved out of the event database")
	}
}

func TestPanelRetriesCredentialMigrationAfterDestinationCommit(t *testing.T) {
	configPath, root := legacyCredentialPanelConfig(t)
	sqlite.StrictPragmas(true)
	raw, err := sql.Open("sqlite", filepath.Join(root, "archive.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if err := store.Apply(raw); err != nil {
		t.Fatal(err)
	}
	// Fail the source acknowledgement after the destination has committed.
	// This exercises the cross-database crash/retry boundary.
	if _, err := raw.Exec(`CREATE TRIGGER reject_credential_ack BEFORE UPDATE ON credential_outbox
		BEGIN SELECT RAISE(ABORT,'simulated migration interruption'); END`); err != nil {
		t.Fatal(err)
	}
	if p, err := Open(configPath); err == nil {
		p.Close()
		t.Fatal("migration did not stop at the simulated interruption")
	}
	sidecar, err := store.OpenCredentialDB(root)
	if err != nil {
		t.Fatal(err)
	}
	var source, destination int
	err = raw.QueryRow(`SELECT count(*) FROM credential_findings`).Scan(&source)
	sideErr := sidecar.QueryRow(`SELECT count(*) FROM credential_findings`).Scan(&destination)
	sidecar.Close()
	if err != nil || sideErr != nil || source != 1 || destination != 1 {
		t.Fatal("interrupted migration lost a source or committed destination row")
	}
	if _, err := raw.Exec(`DROP TRIGGER reject_credential_ack`); err != nil {
		t.Fatal(err)
	}
	p, err := Open(configPath)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	w := request(t, p, http.MethodGet, "/api/credentials", "localhost:8765", "", "")
	var page store.CredentialPage
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil ||
		page.Total != 1 || page.ScannedCommits != 1 {
		t.Fatal("retry duplicated or lost migrated credentials")
	}
	var cursor string
	if err := p.db.QueryRow(`SELECT cursor FROM poll_cursors WHERE feed='repo-events:owner/repo'`).Scan(&cursor); err != nil || cursor != "retained-cursor" {
		t.Fatal("migration retry changed event progress")
	}
}

func TestRecreatingCredentialDatabaseRetainsActivity(t *testing.T) {
	p, db := credentialPanel(t)
	_, err := db.InsertEvent(model.ActivityEvent{
		Scope: "repo:owner/repo", EventID: "retained-event", Type: "PushEvent",
		RepoOwner: "owner", RepoName: "repo", At: time.Now().UTC(), Raw: "{}",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetCursor("repo-events:owner/repo", "retained-event"); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveCredentialCommit(context.Background(), "owner", "repo", strings.Repeat("a", 40), []store.CredentialFinding{
		{Path: ".env", Line: 1, Kind: "secret_assignment", Value: "Q7!vR2mL9@kN5xT8"},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"credentials.sqlite", "credentials.sqlite-wal", "credentials.sqlite-shm"} {
		if err := os.Remove(filepath.Join(p.root, file)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	reopened, err := Open(p.configPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	w := request(t, reopened, http.MethodGet, "/api/credentials", "localhost:8765", "", "")
	var page store.CredentialPage
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &page) != nil ||
		page.Total != 0 || page.ScannedCommits != 0 || page.Queue.Pending < 1 {
		t.Fatal("fresh credential database did not requeue archived repositories")
	}
	var events int
	var cursor string
	if err := reopened.db.QueryRow(`SELECT count(*) FROM activity_events WHERE event_id='retained-event'`).Scan(&events); err != nil || events != 1 {
		t.Fatal("credential reset changed event history")
	}
	if err := reopened.db.QueryRow(`SELECT cursor FROM poll_cursors WHERE feed='repo-events:owner/repo'`).Scan(&cursor); err != nil || cursor != "retained-event" {
		t.Fatal("credential reset changed event polling progress")
	}
}
