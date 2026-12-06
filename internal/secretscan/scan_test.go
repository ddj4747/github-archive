package secretscan

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"githubarchive/internal/model"
	"githubarchive/internal/store"
)

func testGit(t *testing.T, dir string, input []byte, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"--git-dir=" + dir}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.invalid",
		"GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.invalid",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	cmd.Stdin = bytes.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("fixture git %s failed: %v", args[0], err)
	}
	return strings.TrimSpace(string(out))
}

func testMirror(t *testing.T) (string, string, *store.Store) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("system Git unavailable")
	}
	root := t.TempDir()
	mirror := filepath.Join(root, "repos", "owner", "repo", "mirror.git")
	if err := os.MkdirAll(filepath.Dir(mirror), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "init", "--bare", mirror)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return root, mirror, db
}

func testBlob(t *testing.T, mirror string, data []byte) string {
	t.Helper()
	return testGit(t, mirror, data, "hash-object", "-w", "--stdin")
}

func testCommit(t *testing.T, mirror, tree, parent string) string {
	t.Helper()
	treeSHA := testGit(t, mirror, []byte(tree), "mktree", "-z")
	args := []string{"commit-tree", treeSHA}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	return testGit(t, mirror, []byte("synthetic history\n"), args...)
}

func runJob(t *testing.T, root string, db *store.Store) string {
	t.Helper()
	ctx := context.Background()
	j, ok, err := db.ClaimCredentials(ctx, time.Now())
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	failure := scanRepository(ctx, root, db, j)
	if err := db.FinishCredentials(ctx, j, failure, time.Now()); err != nil {
		t.Fatal(err)
	}
	return failure
}

func TestRetainedHistoryBackfillRestartAndDedup(t *testing.T) {
	root, mirror, db := testMirror(t)
	ctx := context.Background()
	blob := testBlob(t, mirror, []byte("PUBLIC=not-a-credential\nDATABASE_PASSWORD=orchard-saffron-velvet-92\n"))
	binary := testBlob(t, mirror, []byte("\x00fixture\x00ghp_abcdefghijklmnopqrstuvwxyz0123456789\x00"))
	tree := "100644 blob " + blob + "\t.env.production.local\x00"
	first := testCommit(t, mirror, tree, "")
	second := testCommit(t, mirror, tree+"100644 blob "+binary+"\tbinary.dat\x00", first)
	kept := testCommit(t, mirror, tree+"100644 blob "+binary+"\tkept.dat\x00", "")
	testGit(t, mirror, nil, "update-ref", "refs/heads/main", second)
	testGit(t, mirror, nil, "update-ref", "refs/keep/"+kept, kept)
	if err := db.EnqueueCredentials(ctx, "owner", "repo"); err != nil {
		t.Fatal(err)
	}
	if failure := runJob(t, root, db); failure != "" {
		t.Fatalf("scan failure: %s", failure)
	}
	page, err := db.ListCredentials("owner", "repo", "", 100, 0)
	if err != nil || page.ScannedCommits != 3 || page.Queue.Completed != 1 {
		t.Fatalf("history: commits=%d queue=%+v err=%v", page.ScannedCommits, page.Queue, err)
	}
	envCommits := map[string]bool{}
	for _, finding := range page.Items {
		if finding.Path == ".env.production.local" && finding.Kind == "secret_assignment" {
			envCommits[finding.SHA] = true
			if finding.Line != 2 {
				t.Fatal("wrong line")
			}
		}
	}
	if len(envCommits) != 3 {
		t.Fatalf("unchanged blob lost attribution: %d commits", len(envCommits))
	}
	total := page.Total
	// Delete a blob only in this isolated fixture. Completed commits must not
	// read their trees/blobs again, even after closing and reopening the DB.
	if err := os.Remove(filepath.Join(mirror, "objects", blob[:2], blob[2:])); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db, err = store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.InsertEvent(model.ActivityEvent{Scope: "repo:owner/repo", RepoOwner: "owner", RepoName: "repo", EventID: "new", At: time.Now(), Raw: "{}"}); err != nil {
		t.Fatal(err)
	}
	if failure := runJob(t, root, db); failure != "" {
		t.Fatalf("completed commits reread: %s", failure)
	}
	page, err = db.ListCredentials("", "", "", 100, 0)
	if err != nil || page.Total != total || page.ScannedCommits != 3 {
		t.Fatalf("restart dedup: total=%d commits=%d err=%v", page.Total, page.ScannedCommits, err)
	}
}

func TestPartialOversizedSymlinkSubmoduleAndLFS(t *testing.T) {
	root, mirror, db := testMirror(t)
	secret := testBlob(t, mirror, []byte("api_key='orchard-saffron-velvet-92'\n"))
	oversized := testBlob(t, mirror, bytes.Repeat([]byte("x"), maxBlobBytes+1))
	lfs := testBlob(t, mirror, []byte("version https://git-lfs.github.com/spec/v1\noid sha256:fixture\nsize 999\n"))
	parent := testCommit(t, mirror, "100644 blob "+secret+"\t.env\x00", "")
	sha := testCommit(t, mirror, "100644 blob "+secret+"\t.env\x00"+
		"100644 blob "+oversized+"\tbig.txt\x00"+
		"160000 commit "+parent+"\tdependency\x00"+
		"100644 blob "+lfs+"\tlfs.dat\x00"+
		"120000 blob "+secret+"\tsymlink\x00", parent)
	testGit(t, mirror, nil, "update-ref", "refs/heads/main", sha)
	ctx := context.Background()
	for range 2 {
		if err := db.EnqueueCredentials(ctx, "owner", "repo"); err != nil {
			t.Fatal(err)
		}
		if failure := runJob(t, root, db); failure != "unsupported_or_oversized" {
			t.Fatalf("partial scan status: %s", failure)
		}
	}
	page, err := db.ListCredentials("", "", "", 100, 0)
	if err != nil || page.Queue.Failed != 1 || page.ScannedCommits != 1 || page.Total != 5 {
		t.Fatalf("partial: total=%d commits=%d queue=%+v err=%v", page.Total, page.ScannedCommits, page.Queue, err)
	}
	for _, finding := range page.Items {
		if finding.Path == "symlink" && finding.Value != "orchard-saffron-velvet-92" {
			t.Fatal("symlink was not scanned as plain data")
		}
	}
}

func TestUnpinnedRefAncestryAndMissingMirrorRetry(t *testing.T) {
	root, mirror, db := testMirror(t)
	blob := testBlob(t, mirror, []byte("client_secret=orchard-saffron-velvet-92\n"))
	first := testCommit(t, mirror, "100644 blob "+blob+"\t.env\x00", "")
	tip := testCommit(t, mirror, "100644 blob "+blob+"\t.env\x00", first)
	// No refs at all: only the archived transition roots this ancestry.
	if _, err := db.InsertRefChange(model.RefChange{Owner: "owner", Name: "repo", RefName: "refs/heads/deleted", OldSHA: tip, Kind: model.Delete}); err != nil {
		t.Fatal(err)
	}
	// Simulate a previous cancellation after completing only the tip.
	if err := db.SaveCredentialCommit(context.Background(), "owner", "repo", tip, nil, true); err != nil {
		t.Fatal(err)
	}
	if failure := runJob(t, root, db); failure != "" {
		t.Fatalf("unpinned ancestry: %s", failure)
	}
	page, err := db.ListCredentials("", "", "", 100, 0)
	if err != nil || page.ScannedCommits != 2 {
		t.Fatalf("ancestor skipped: commits=%d err=%v", page.ScannedCommits, err)
	}
	if err := db.EnqueueCredentials(context.Background(), "missing", "repo"); err != nil {
		t.Fatal(err)
	}
	if failure := runJob(t, root, db); failure != "mirror_unavailable" {
		t.Fatalf("missing mirror: %s", failure)
	}
	if err := os.MkdirAll(filepath.Join(root, "repos", "missing"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Dir(mirror), filepath.Join(root, "repos", "missing", "repo")); err != nil {
		t.Fatal(err)
	}
	// Force retry due using the public enqueue API, as a new event would.
	if err := db.EnqueueCredentials(context.Background(), "missing", "repo"); err != nil {
		t.Fatal(err)
	}
	if failure := runJob(t, root, db); failure != "" {
		t.Fatalf("mirror recovery: %s", failure)
	}
}

func TestWorkersCancelAndReleaseClaims(t *testing.T) {
	root, _, db := testMirror(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, root, db, []model.Repository{{Owner: "missing", Name: "repo"}}) }()
	deadline := time.After(5 * time.Second)
	for {
		page, err := db.ListCredentials("", "", "", 100, 0)
		if err != nil {
			t.Fatal(err)
		}
		if page.Queue.Failed == 1 {
			break
		}
		select {
		case <-deadline:
			cancel()
			t.Fatal("worker never processed configured repo")
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("workers did not stop")
	}
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	_, complete, err := scanCommit(ctx, filepath.Join(root, "nonexistent"), strings.Repeat("a", 40))
	if err == nil || complete || time.Since(start) > time.Second {
		t.Fatal("cancelled Git read did not stop promptly")
	}
}

func TestReaderCancelsBlockedGitAndDropsInheritedGitOverrides(t *testing.T) {
	_, mirror, _ := testMirror(t)
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "not-the-mirror"))
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := reader(ctx, mirror, "cat-file", "--batch")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("blocked Git unexpectedly succeeded")
		}
	case <-time.After(3 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("blocked Git was not reaped after cancellation")
	}
	for _, entry := range cmd.Env {
		if strings.HasPrefix(entry, "GIT_DIR=") || strings.HasPrefix(entry, "GIT_CONFIG_COUNT=") {
			t.Fatal("inherited Git override reached the reader")
		}
	}
}

func TestDetectKindsLinesAndBounds(t *testing.T) {
	data := []byte("# fixture\nexport DATABASE_PASSWORD='orchard saffron velvet 92'\n" +
		`const config = {"api_key": "orchard-saffron-velvet-92"};` + "\n" +
		"postgresql://user:orchard-saffron-velvet-92@localhost/db\n" +
		"AKIAABCDEFGHIJKLMNOP\nAIza" + strings.Repeat("a", 35) + "\n" +
		"-----BEGIN OPENSSH PRIVATE KEY-----\nb3JjaGFyZC1zYWZmcm9uLXZlbHZldC05Mg==\n-----END OPENSSH PRIVATE KEY-----\n")
	findings, err := Detect(".env.production", data)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, finding := range findings {
		kinds[finding.Kind] = true
		if finding.Value == "orchard saffron velvet 92" && finding.Line != 2 {
			t.Fatal("incorrect line")
		}
	}
	for _, kind := range []string{"secret_assignment", "connection_string", "aws_access_key", "google_api_key", "private_key"} {
		if !kinds[kind] {
			t.Errorf("missing kind %s", kind)
		}
	}
	if _, err := Detect("large", make([]byte, maxBlobBytes+1)); err == nil {
		t.Fatal("oversized blob silently completed")
	}
	if _, err := Detect("key", []byte("-----BEGIN PRIVATE KEY-----\ntruncated")); err == nil {
		t.Fatal("truncated private key silently completed")
	}
	if _, err := Detect("many.env", bytes.Repeat([]byte("secret=orchard-saffron-velvet-92\n"), maxFindings+1)); err == nil {
		t.Fatal("finding limit silently completed")
	}
	if _, err := Detect(".env", []byte("password="+strings.Repeat("x", maxCredentialLen+1))); err == nil {
		t.Fatal("oversized credential silently completed")
	}
}

func TestDetectProviderKeysAndQuotedMultilineAssignments(t *testing.T) {
	cases := []struct{ kind, value string }{
		{"github_token", "github_pat_" + strings.Repeat("a", 40)},
		{"stripe_key", "sk_live_" + strings.Repeat("a", 24)},
		{"slack_token", "xoxb-" + strings.Repeat("a", 24)},
		{"openai_key", "sk-proj-" + strings.Repeat("a", 40)},
		{"npm_token", "npm_" + strings.Repeat("a", 36)},
		{"gitlab_token", "glpat-" + strings.Repeat("a", 24)},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			findings, err := Detect("source", []byte(tc.value))
			if err != nil {
				t.Fatal(err)
			}
			matched := false
			for _, finding := range findings {
				if finding.Kind == tc.kind && finding.Value == tc.value {
					matched = true
				}
			}
			if !matched {
				t.Fatalf("missing detector: %s", tc.kind)
			}
		})
	}
	value := "first\\\"part\nsecond part"
	findings, err := Detect(".env.local", []byte("password=\""+value+"\"\n"))
	if err != nil || len(findings) != 2 {
		t.Fatalf("quoted multiline findings=%d err=%v", len(findings), err)
	}
	if findings[0].Kind != "secret_assignment" || findings[0].Value != value || findings[0].Line != 1 {
		t.Fatalf("quoted multiline value length=%d want=%d line=%d", len(findings[0].Value), len(value), findings[0].Line)
	}
	if _, err := Detect(".env", []byte("password=\"unclosed")); err == nil {
		t.Fatal("unclosed credential silently completed")
	}
}
