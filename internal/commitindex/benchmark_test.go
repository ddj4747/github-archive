package commitindex

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"githubarchive/internal/store"
)

// Measure a cold identity backfill with real Git and durable SQLite writes.
// The generated mirror is identical across runs and contains no remote.
func BenchmarkCommitBackfill(b *testing.B) {
	root := b.TempDir()
	mirror := filepath.Join(root, "repos", "owner", "repo", "mirror.git")
	if err := os.MkdirAll(filepath.Dir(mirror), 0700); err != nil {
		b.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "--bare", mirror).CombinedOutput(); err != nil {
		b.Fatalf("%v %s", err, out)
	}
	const commits = 256
	var input strings.Builder
	for i := range commits {
		fmt.Fprintf(&input, "commit refs/heads/main\ncommitter Fixture <user@example.test> %d +0000\ndata 5\ntest\n\n", 1600000000+i)
	}
	cmd := exec.Command("git", "--git-dir="+mirror, "fast-import", "--quiet")
	cmd.Stdin = strings.NewReader(input.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		b.Fatalf("%v %s", err, out)
	}
	for b.Loop() {
		b.StopTimer()
		db, err := store.Open(b.TempDir())
		if err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		failure := indexRepository(context.Background(), root, db, store.CommitUserJob{Owner: "owner", Name: "repo"})
		b.StopTimer()
		page, err := db.ListCommitUsers(context.Background(), "", "identity", 1, 0)
		if closeErr := db.Close(); closeErr != nil {
			b.Fatal(closeErr)
		}
		if failure != "" || err != nil || page.IndexedCommits != commits {
			b.Fatalf("indexed %d commits: %s %v", page.IndexedCommits, failure, err)
		}
		b.StartTimer()
	}
}
