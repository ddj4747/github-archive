package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"githubarchive/internal/github"
	"githubarchive/internal/model"
	"githubarchive/internal/store"
)

func TestRunBackfillsCommitUsersIndependentlyOfCredentialMarkers(t *testing.T) {
	t.Setenv("COMMIT_USERS_TEST_TOKEN", "")
	root := t.TempDir()
	data := filepath.Join(root, "data")
	mirror := filepath.Join(data, "repos", "owner", "repo", "mirror.git")
	if err := os.MkdirAll(filepath.Dir(mirror), 0700); err != nil {
		t.Fatal(err)
	}
	git := func(input string, args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", args...)
		for _, env := range os.Environ() {
			key, _, _ := strings.Cut(env, "=")
			if !strings.HasPrefix(strings.ToUpper(key), "GIT_") {
				cmd.Env = append(cmd.Env, env)
			}
		}
		cmd.Env = append(cmd.Env, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull,
			"GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=Original Author", "GIT_AUTHOR_EMAIL=author@example.test",
			"GIT_COMMITTER_NAME=Separate Committer", "GIT_COMMITTER_EMAIL=committer@example.test",
			"GIT_AUTHOR_DATE=2020-01-02T03:04:05Z", "GIT_COMMITTER_DATE=2020-01-03T03:04:05Z")
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("local fixture Git failed: %v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("", "init", "--bare", mirror)
	tree := git("", "--git-dir="+mirror, "hash-object", "-t", "tree", "--stdin", "-w")
	sha := git("Fixture\n", "--git-dir="+mirror, "commit-tree", tree)
	git("", "--git-dir="+mirror, "update-ref", "refs/heads/main", sha)
	db, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SaveCredentialCommit(context.Background(), "owner", "repo", sha, nil, true); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(configPath, []byte("token_env: COMMIT_USERS_TEST_TOKEN\ndata_root: '"+filepath.ToSlash(data)+"'\nrepositories:\n  - owner: owner\n    name: repo\n"), 0600); err != nil {
		t.Fatal(err)
	}
	old := runLoop
	defer func() { runLoop = old }()
	runLoop = func(ctx context.Context, _ string, _ []model.Repository, _ []model.User, _ string, _ *store.Store, _ *github.Client) error {
		<-ctx.Done()
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, configPath) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Error("collector did not stop its background indexer")
		}
	}()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-deadline.C:
			t.Fatal("collector did not backfill commit identities")
		case <-ticker.C:
			page, err := db.ListCommitUsers(context.Background(), "", "identity", 20, 0)
			if err != nil {
				t.Fatal(err)
			}
			if page.IndexedCommits != 1 {
				continue
			}
			if page.Total != 2 || len(page.Items) != 2 {
				t.Fatalf("author and committer were not kept distinct: %+v", page)
			}
			emails := map[string]bool{}
			for _, user := range page.Items {
				for _, email := range user.Emails {
					emails[email.Email] = true
				}
			}
			if !emails["author@example.test"] || !emails["committer@example.test"] {
				t.Fatal("collector missed an author or committer email")
			}
			return
		}
	}
}
