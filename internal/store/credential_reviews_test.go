package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"githubarchive/internal/credentialrules"
)

const reviewPositive = "ghp_7sF3qN8wR2vK9mP4xL6bT1cY5hJ0dG8aE2uZ"

func seedLegacyFindings(t *testing.T, s *Store) {
	t.Helper()
	for _, row := range []struct{ sha, kind, value string }{
		{"aaa", "secret_assignment", "true"},
		{"bbb", "secret_assignment", "true"},
		{"aaa", "secret_assignment", "process.env.API_TOKEN"},
		{"aaa", "secret_assignment", "getToken()"},
		{"aaa", "github_token", reviewPositive},
		{"bbb", "github_token", reviewPositive},
	} {
		if _, err := s.credentials.Exec(`INSERT INTO credential_findings(owner,name,sha,path,line,kind,value) VALUES('owner','repo',?,'config.js',3,?,?)`,
			row.sha, row.kind, row.value); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.credentials.Exec(`INSERT INTO credential_commits VALUES('owner','repo','aaa'),('owner','repo','bbb')`); err != nil {
		t.Fatal(err)
	}
	if err := s.EnqueueCredentials(context.Background(), "owner", "repo"); err != nil {
		t.Fatal(err)
	}
}

func TestCredentialReviewSuppressesLegacyWithoutRewritingHistory(t *testing.T) {
	s := credentialTestStore(t)
	seedLegacyFindings(t, s)
	if _, err := s.credentials.Exec(`INSERT INTO credential_reviews(kind,path,value,version,accepted,reason)
		VALUES('secret_assignment','config.js','true',?,1,'')`, credentialrules.Version-1); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for range 2 {
		page, err := QueryCredentialFindings(ctx, s.credentials, "OWNER", "REPO", "", 20, 0, true, false)
		if err != nil {
			t.Fatal(err)
		}
		if page.Total != 1 || len(page.Items) != 1 || page.Items[0].Occurrences != 2 || page.Suppressed != 4 ||
			page.Items[0].Value != reviewPositive || page.ScannedCommits != 2 || page.Queue.Pending != 1 {
			t.Fatalf("incorrect classification/grouping: total=%d items=%d hidden=%d commits=%d", page.Total, len(page.Items), page.Suppressed, page.ScannedCommits)
		}
	}
	rawPage, err := s.ListCredentials("", "", "", 100, 0)
	if err != nil || rawPage.Total != 2 {
		t.Fatalf("raw per-commit compatibility: total=%d err=%v", rawPage.Total, err)
	}
	page, err := QueryCredentialFindings(ctx, s.credentials, "", "", "", 100, 0, true, true)
	if err != nil || page.Total != 4 || len(page.Items) != 4 {
		t.Fatalf("filtered candidates not inspectable: total=%d err=%v", page.Total, err)
	}
	hidden := 0
	for _, f := range page.Items {
		if f.Suppressed {
			hidden++
			if f.SuppressionReason == "" {
				t.Fatal("missing suppression reason")
			}
		}
	}
	if hidden != 3 {
		t.Fatal("wrong number of suppressed groups")
	}
	var rows, commits, pending int
	if err := s.credentials.QueryRow(`SELECT (SELECT count(*) FROM credential_findings),(SELECT count(*) FROM credential_commits),
		(SELECT count(*) FROM credential_queue WHERE state='pending')`).Scan(&rows, &commits, &pending); err != nil {
		t.Fatal(err)
	}
	if rows != 6 || commits != 2 || pending != 1 {
		t.Fatal("review modified archived rows or scan progress")
	}
}

func TestCredentialReviewIncrementalOldCollectorAndPaging(t *testing.T) {
	s := credentialTestStore(t)
	seedLegacyFindings(t, s)
	ctx := context.Background()
	if err := ReviewCredentials(ctx, s.credentials); err != nil {
		t.Fatal(err)
	}
	// Simulate older collectors appending findings without review annotations.
	for i := range 140 {
		if _, err := s.credentials.Exec(`INSERT INTO credential_findings VALUES('owner','repo',?,'other.js',1,'secret_assignment','null')`, i); err != nil {
			t.Fatal(err)
		}
	}
	page, err := QueryCredentialFindings(ctx, s.credentials, "owner", "repo", "other.js", 1, 0, true, false)
	if err != nil || page.Total != 0 || page.Suppressed != 140 {
		t.Fatalf("appended rows escaped review: visible=%d filtered=%d err=%v", page.Total, page.Suppressed, err)
	}
	page, err = QueryCredentialFindings(ctx, s.credentials, "owner", "repo", "", 1, 1, true, false)
	if err != nil || page.Total != 1 || len(page.Items) != 0 {
		t.Fatalf("paging included hidden rows: total=%d items=%d err=%v", page.Total, len(page.Items), err)
	}
	// Replaying a review page after interruption is idempotent.
	if _, err := s.credentials.Exec(`DELETE FROM credential_review_progress`); err != nil {
		t.Fatal(err)
	}
	if err := ReviewCredentials(ctx, s.credentials); err != nil {
		t.Fatal(err)
	}
	var decisions int
	if err := s.credentials.QueryRow(`SELECT count(*) FROM credential_reviews`).Scan(&decisions); err != nil || decisions != 5 {
		t.Fatalf("review replay duplicated decisions: count=%d err=%v", decisions, err)
	}
}

func TestReviewCredentialFileDryRunAndApply(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	seedLegacyFindings(t, s)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(root, "credentials.sqlite")
	for _, dry := range []bool{true, false, false} {
		stats, err := ReviewCredentialFile(context.Background(), filename, dry)
		if err != nil || stats.Total != 6 || stats.Accepted != 2 || stats.Suppressed != 4 {
			t.Fatalf("review file dry=%v counts=%+v err=%v", dry, stats, err)
		}
		db, err := openDatabase(filename)
		if err != nil {
			t.Fatal(err)
		}
		var reviews, raw int
		err = db.QueryRow(`SELECT (SELECT count(*) FROM credential_reviews),(SELECT count(*) FROM credential_findings)`).Scan(&reviews, &raw)
		db.Close()
		if err != nil || raw != 6 || dry && reviews != 0 || !dry && reviews != 4 {
			t.Fatalf("dry run wrote or apply lost rows: reviews=%d raw=%d err=%v", reviews, raw, err)
		}
	}
	missing := filepath.Join(root, "missing.sqlite")
	if _, err := ReviewCredentialFile(context.Background(), missing, false); err == nil {
		t.Fatal("review created a missing database")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatal("missing database was created")
	}
}
