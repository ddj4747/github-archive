package panel

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"githubarchive/internal/model"
	"githubarchive/internal/store"
)

func TestCredentialRescanMethodAndOriginProtection(t *testing.T) {
	p, _ := credentialPanel(t)
	tests := []struct {
		method, host, origin string
		status               int
	}{
		{http.MethodGet, "localhost:8765", "", http.StatusMethodNotAllowed},
		{http.MethodPost, "localhost:8765", "", http.StatusForbidden},
		{http.MethodPost, "localhost:8765", "https://evil.example", http.StatusForbidden},
		{http.MethodPost, "evil.example", "http://evil.example", http.StatusForbidden},
	}
	for _, tt := range tests {
		w := request(t, p, tt.method, "/api/credentials/rescan", tt.host, tt.origin, "")
		if w.Code != tt.status {
			t.Errorf("%s host=%s origin=%s: %d", tt.method, tt.host, tt.origin, w.Code)
		}
	}
	var count int
	if err := p.db.QueryRow(`SELECT count(*) FROM activity_events`).Scan(&count); err != nil || count != 0 {
		t.Fatal("invalid rescan request changed archive activity")
	}
}

func TestCredentialRescanQueuesAllAndPreservesArchive(t *testing.T) {
	p, db := credentialPanel(t)
	ctx := context.Background()
	positive := strings.Join([]string{
		"gh", "p_", "7sF3qN8wR2vK", "9mP4xL6bT1cY", "5hJ0dG8aE2uZ",
	}, "")
	sha := strings.Repeat("a", 40)
	for _, repo := range []model.Repository{{Owner: "Alpha", Name: "demo"}, {Owner: "Beta", Name: "other"}} {
		if err := db.SaveCredentialCommit(ctx, repo.Owner, repo.Name, sha, []store.CredentialFinding{
			{Path: "config.js", Line: 1, Kind: "github_token", Value: positive},
		}, true); err != nil {
			t.Fatal(err)
		}
		if err := db.EnqueueCredentials(ctx, repo.Owner, repo.Name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.InsertEvent(model.ActivityEvent{
		Scope: "repo:Only/events", EventID: "saved", Type: "PushEvent", Login: "actor",
		RepoOwner: "Only", RepoName: "events", At: time.Now().UTC(), Raw: "{}",
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetCursor("test:rescan", "retained-cursor"); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveCommitUserCommit(ctx, "Alpha", "demo", store.CommitUserCommit{
		SHA: sha, Identities: []store.CommitUserIdentity{
			{Name: "Fixture", Email: "author@example.test", Role: "author", At: "2020-01-01T00:00:00Z"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	before, err := db.ListCommitUsers(ctx, "", "identity", 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	enqueue := func() store.CredentialRescanResult {
		t.Helper()
		// List filters must never scope a full rescan.
		w := request(t, p, http.MethodPost, "/api/credentials/rescan?owner=Alpha&name=demo&q=anything",
			"localhost:8765", "http://localhost:8765", "")
		if w.Code != http.StatusAccepted {
			t.Fatalf("rescan status %d: %s", w.Code, w.Body.String())
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("rescan response can be cached")
		}
		var result store.CredentialRescanResult
		if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	first, second := enqueue(), enqueue()
	if first.Repositories != 3 || second.Repositories != 3 || first.Epoch != second.Epoch {
		t.Fatalf("full rescan/coalescing: %+v / %+v", first, second)
	}
	w := request(t, p, http.MethodGet, "/api/credentials", "localhost:8765", "", "")
	var page store.CredentialPage
	if w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if page.ScannedCommits != 0 || page.Total != 0 || page.Queue.Pending != 3 {
		t.Fatalf("old results or completed markers remained current: %+v", page)
	}
	w = request(t, p, http.MethodGet, "/api/credentials?include_suppressed=1", "localhost:8765", "", "")
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil || page.Total != 2 {
		t.Fatal("raw historical findings were not retained")
	}
	for _, item := range page.Items {
		if !item.Suppressed {
			t.Fatal("superseded finding was presented as current")
		}
	}
	if cursor, err := db.GetCursor("test:rescan"); err != nil || cursor != "retained-cursor" {
		t.Fatal("rescan changed event cursor")
	}
	var events int
	if err := p.db.QueryRow(`SELECT count(*) FROM activity_events WHERE event_id='saved'`).Scan(&events); err != nil || events != 1 {
		t.Fatal("rescan changed saved events")
	}
	after, err := db.ListCommitUsers(ctx, "", "identity", 20, 0)
	if err != nil || before.Total != after.Total || before.IndexedCommits != after.IndexedCommits {
		t.Fatal("rescan changed commit-user history")
	}
}

func TestCredentialsUnavailableScannerStatus(t *testing.T) {
	p, db := credentialPanel(t)
	ctx := context.Background()
	for _, diagnostic := range []string{
		"betterleaks_unavailable", "betterleaks_incompatible",
		"gitleaks_unavailable", "gitleaks_incompatible",
	} {
		if err := db.EnqueueCredentials(ctx, "owner", diagnostic); err != nil {
			t.Fatal(err)
		}
		job, ok, err := db.ClaimCredentials(ctx, time.Now())
		if err != nil || !ok {
			t.Fatal("cannot claim fixture job")
		}
		if err := db.FinishCredentials(ctx, job, diagnostic, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	w := request(t, p, http.MethodGet, "/api/credentials", "localhost:8765", "", "")
	var result struct {
		ScannerUnavailable  int `json:"scanner_unavailable"`
		ScannerIncompatible int `json:"scanner_incompatible"`
	}
	if w.Code != http.StatusOK {
		t.Fatal(w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil ||
		result.ScannerUnavailable != 2 || result.ScannerIncompatible != 2 {
		t.Fatalf("missing actionable scanner status: %+v %v", result, err)
	}
}

func TestCredentialRescanCanRestartAfterPartialFailure(t *testing.T) {
	p, db := credentialPanel(t)
	ctx := context.Background()
	for _, repo := range []string{"one", "two"} {
		if err := db.EnqueueCredentials(ctx, "owner", repo); err != nil {
			t.Fatal(err)
		}
	}
	first, err := db.RequestCredentialRescan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		job, ok, err := db.ClaimCredentials(ctx, time.Now())
		if err != nil || !ok {
			t.Fatal("cannot claim full-rescan job")
		}
		failure := ""
		if i == 1 {
			failure = "betterleaks_unavailable"
		}
		if err := db.FinishCredentials(ctx, job, failure, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	w := request(t, p, http.MethodPost, "/api/credentials/rescan",
		"localhost:8765", "http://localhost:8765", "")
	var next store.CredentialRescanResult
	if w.Code != http.StatusAccepted {
		t.Fatal(w.Code)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &next); err != nil || next.Epoch <= first.Epoch {
		t.Fatalf("failed repository blocked an explicit fresh rescan: %+v %v", next, err)
	}
	for range 2 {
		job, ok, err := db.ClaimCredentials(ctx, time.Now())
		if err != nil || !ok || job.Epoch != next.Epoch {
			t.Fatal("rescan did not requeue both completed and failed work immediately")
		}
	}
}
