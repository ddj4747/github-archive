package main

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"githubarchive/internal/github"
	"githubarchive/internal/model"
	"githubarchive/internal/store"
	"modernc.org/sqlite"
)

func TestRunKeepsCredentialsSeparateFromActivity(t *testing.T) {
	t.Setenv("SEPARATE_DB_TEST_TOKEN", "")
	root := t.TempDir()
	data := filepath.Join(root, "data")
	configPath := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(configPath, []byte("token_env: SEPARATE_DB_TEST_TOKEN\ndata_root: '"+filepath.ToSlash(data)+"'\nusers:\n  - login: fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	old := runLoop
	defer func() { runLoop = old }()
	entered := make(chan error, 1)
	runLoop = func(ctx context.Context, _ string, _ []model.Repository, _ []model.User, _ string, db *store.Store, _ *github.Client) error {
		_, err := db.InsertEvent(model.ActivityEvent{
			Scope: "repo:owner/repo", EventID: "separate-db", Type: "PushEvent",
			RepoOwner: "owner", RepoName: "repo", At: time.Now().UTC(), Raw: "{}",
		})
		if err == nil {
			err = db.SaveCredentialCommit(ctx, "owner", "repo", strings.Repeat("a", 40), []store.CredentialFinding{
				{Path: ".env", Line: 1, Kind: "secret_assignment", Value: "Q7!vR2mL9@kN5xT8"},
			}, true)
		}
		entered <- err
		<-ctx.Done()
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, configPath) }()
	select {
	case err := <-entered:
		if err != nil {
			cancel()
			<-done
			t.Fatal(err)
		}
	case err := <-done:
		t.Fatalf("collector stopped before writing: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("collector did not initialize separate storage")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("collector did not close both databases")
	}
	for _, file := range []string{"archive.sqlite", "credentials.sqlite"} {
		sqlite.StrictPragmas(true)
		db, err := sql.Open("sqlite", filepath.Join(data, file))
		if err != nil {
			t.Fatal(err)
		}
		var count int
		if file == "archive.sqlite" {
			err = db.QueryRow(`SELECT count(*) FROM activity_events WHERE event_id='separate-db'`).Scan(&count)
			if err != nil || count != 1 {
				db.Close()
				t.Fatal("collector activity is missing from archive.sqlite")
			}
			err = db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='credential_findings'`).Scan(&count)
			if err != nil || count != 0 {
				db.Close()
				t.Fatal("collector stored credentials in archive.sqlite")
			}
		} else {
			err = db.QueryRow(`SELECT count(*) FROM credential_findings`).Scan(&count)
			if err != nil || count != 1 {
				db.Close()
				t.Fatal("collector findings are missing from credentials.sqlite")
			}
		}
		db.Close()
	}
}
