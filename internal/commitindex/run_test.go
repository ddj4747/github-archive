package commitindex

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"githubarchive/internal/model"
	"githubarchive/internal/store"
)

func fixtureGit(t *testing.T, mirror, input string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"--git-dir=" + mirror}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Author Alias", "GIT_AUTHOR_EMAIL=author@example.invalid", "GIT_COMMITTER_NAME=Committer", "GIT_COMMITTER_EMAIL=committer@example.invalid", "GIT_AUTHOR_DATE=2020-01-01T12:00:00Z", "GIT_COMMITTER_DATE=2020-01-02T12:00:00Z", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", args[0], err, out)
	}
	return strings.TrimSpace(string(out))
}

func fixture(t *testing.T) (string, string, *store.Store) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("system Git unavailable")
	}
	root := t.TempDir()
	mirror := filepath.Join(root, "repos", "Owner", "Repo", "mirror.git")
	if err := os.MkdirAll(filepath.Dir(mirror), 0700); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "--bare", mirror).CombinedOutput(); err != nil {
		t.Fatalf("init: %v %s", err, out)
	}
	db, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return root, mirror, db
}

func commit(t *testing.T, mirror, parent, subject string) string {
	t.Helper()
	tree := fixtureGit(t, mirror, "", "mktree")
	args := []string{"commit-tree", tree}
	if parent != "" {
		args = append(args, "-p", parent)
	}
	return fixtureGit(t, mirror, subject+"\n", args...)
}

func addPush(t *testing.T, db *store.Store, id, scope, raw string) {
	t.Helper()
	_, err := db.InsertEvent(model.ActivityEvent{Scope: scope, EventID: id, Type: "PushEvent", Login: "actor", RepoOwner: "owner", RepoName: "repo", At: time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), Raw: raw})
	if err != nil {
		t.Fatal(err)
	}
}

func runOne(t *testing.T, root string, db *store.Store) string {
	t.Helper()
	ctx := context.Background()
	j, ok, err := db.ClaimCommitUsers(ctx, time.Now().Add(24*time.Hour))
	if err != nil || !ok {
		t.Fatalf("claim %v %v", ok, err)
	}
	failure := indexRepository(ctx, root, db, j)
	if err := db.FinishCommitUsers(ctx, j, failure, time.Now()); err != nil {
		t.Fatal(err)
	}
	return failure
}

func pushJSON(before, head string) string {
	data, _ := json.Marshal(map[string]any{"payload": map[string]string{"before": before, "head": head}})
	return string(data)
}

func TestLocalRangeAttributionRetainedTipsAndRestart(t *testing.T) {
	root, mirror, db := fixture(t)
	ctx := context.Background()
	base := commit(t, mirror, "", "base")
	middle := commit(t, mirror, base, "middle")
	head := commit(t, mirror, middle, "head")
	unrelated := commit(t, mirror, "", "preserved deleted tip")
	fixtureGit(t, mirror, "", "update-ref", "refs/heads/main", head)
	// No keep pin: the archived old tip is still an indexing root.
	if _, err := db.InsertRefChange(model.RefChange{Owner: "owner", Name: "repo", RefName: "refs/heads/deleted", OldSHA: unrelated, Kind: model.Delete}); err != nil {
		t.Fatal(err)
	}
	for _, sha := range []string{base, middle, head, unrelated} {
		if err := db.SaveCredentialCommit(ctx, "owner", "repo", sha, nil, true); err != nil {
			t.Fatal(err)
		}
	}
	addPush(t, db, "range", "repo:owner/repo", pushJSON(base, head))
	addPush(t, db, "range", "user:actor", pushJSON(base, head))
	if failure := runOne(t, root, db); failure != "" {
		t.Fatal(failure)
	}
	p, err := db.ListCommitUsers(ctx, "", "", 100, 0)
	if err != nil || p.IndexedCommits != 4 || p.Total != 3 {
		t.Fatalf("index %+v %v", p, err)
	}
	p, err = db.ListCommitUsers(ctx, "actor", "pusher", 100, 0)
	if err != nil || p.Items[0].Commits != 2 || len(p.Items[0].Emails) != 2 {
		t.Fatalf("range attribution %+v %v", p, err)
	}
	for _, email := range p.Items[0].Emails {
		if email.Commits != 2 {
			t.Fatalf("duplicate scope inflated %+v", email)
		}
	}
	// Independent markers survive a reopen, with no credential coupling.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.EnqueueCommitUsers(ctx, "owner", "repo"); err != nil {
		t.Fatal(err)
	}
	if failure := runOne(t, root, db); failure != "" {
		t.Fatal(failure)
	}
	p, err = db.ListCommitUsers(ctx, "actor", "pusher", 100, 0)
	if err != nil || p.IndexedCommits != 4 || p.Items[0].Commits != 2 {
		t.Fatalf("restart %+v %v", p, err)
	}
}

func TestUnknownBeforeNeverAttributesAncestors(t *testing.T) {
	for _, before := range []string{"", strings.Repeat("0", 40), strings.Repeat("f", 40)} {
		t.Run("before_"+before, func(t *testing.T) {
			root, mirror, db := fixture(t)
			base := commit(t, mirror, "", "base")
			head := commit(t, mirror, base, "head")
			// No refs: event-only history should index identities for all
			// ancestors while attributing just the explicit head to actor.
			addPush(t, db, "new", "user:actor", pushJSON(before, head))
			failure := runOne(t, root, db)
			if before == strings.Repeat("f", 40) && failure == "" {
				t.Fatal("missing before should retry")
			}
			p, err := db.ListCommitUsers(context.Background(), "", "pusher", 100, 0)
			if err != nil || len(p.Items) != 1 || p.Items[0].Commits != 1 || p.IndexedCommits != 2 {
				t.Fatalf("unsafe ancestry %+v %v", p, err)
			}
		})
	}
}

func TestOldEventEvidenceWithoutMirrorThenRetry(t *testing.T) {
	root, mirror, db := fixture(t)
	sha := commit(t, mirror, "", "event subject")
	moved := mirror + ".saved"
	if err := os.Rename(mirror, moved); err != nil {
		t.Fatal(err)
	}
	raw := `{"payload":{"commits":[{"sha":"` + sha + `","author":{"name":"Historical Alias","email":"history@example.invalid"},"message":"historical subject\nbody"},{"sha":7},{"sha":"` + strings.Repeat("f", 40) + `","author":17}]}}`
	addPush(t, db, "old", "repo:owner/repo", raw)
	if failure := runOne(t, root, db); failure != "mirror_unavailable" {
		t.Fatal(failure)
	}
	p, err := db.ListCommitUsers(context.Background(), "history@example", "identity", 100, 0)
	if err != nil || p.IndexedCommits != 0 || p.Total != 1 || p.Items[0].Commits != 1 {
		t.Fatalf("historical evidence %+v %v", p, err)
	}
	if err := os.Rename(moved, mirror); err != nil {
		t.Fatal(err)
	}
	if err := db.EnqueueCommitUsers(context.Background(), "owner", "repo"); err != nil {
		t.Fatal(err)
	}
	// The unavailable fff... explicit SHA remains retryable, but other
	// commits make progress and gain real Git metadata.
	if failure := runOne(t, root, db); failure == "" {
		t.Fatal("missing explicit object must remain retryable")
	}
	p, err = db.ListCommitUsers(context.Background(), "author@example", "identity", 100, 0)
	if err != nil || p.IndexedCommits != 1 || p.Total != 1 {
		t.Fatalf("retry %+v %v", p, err)
	}
}

func TestMalformedPushParsing(t *testing.T) {
	sha := strings.Repeat("a", 40)
	tests := []struct {
		raw string
		n   int
		bad bool
	}{
		{`{`, 0, true},
		{`{"payload":null}`, 0, false},
		{`{"payload":{"head":42,"before":[],"commits":[null,{},{"sha":"bad"},{"sha":"` + sha + `","author":"invalid"}]}}`, 1, false},
		{`{"payload":{"head":"--all","commits":[]}}`, 0, false},
		{`{"payload":{"commits":[{"sha":"` + sha + `","message":"subject\nbody","author":{"email":"Exact@Example.invalid","name":"Alias"}}]}}`, 1, false},
	}
	for _, tt := range tests {
		_, head, cs, err := parsePush(tt.raw)
		if (err != nil) != tt.bad || len(cs) != tt.n || head != "" {
			t.Fatalf("parse %q: head %q commits %+v err %v", tt.raw, head, cs, err)
		}
	}
}

func TestRunConfiguredRepositoryNewEventAndCancellation(t *testing.T) {
	root, mirror, db := fixture(t)
	sha := commit(t, mirror, "", "startup")
	fixtureGit(t, mirror, "", "update-ref", "refs/heads/main", sha)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, root, db, []model.Repository{{Owner: "owner", Name: "repo"}}) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Run did not join workers")
		}
	}()
	deadline := time.After(15 * time.Second)
	wait := func(check func(store.CommitUserPage) bool) {
		t.Helper()
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			p, err := db.ListCommitUsers(context.Background(), "", "", 100, 0)
			if err != nil {
				t.Fatal(err)
			}
			if check(p) {
				return
			}
			select {
			case <-deadline:
				t.Fatal("worker did not progress")
			case <-ticker.C:
			}
		}
	}
	wait(func(p store.CommitUserPage) bool { return p.IndexedCommits == 1 && p.Queue.Completed == 1 })
	addPush(t, db, "after-start", "repo:owner/repo", pushJSON("", sha))
	wait(func(p store.CommitUserPage) bool { return p.Total == 3 && p.Queue.Completed == 1 })
}

func TestReaderBoundedCancelableAndLocalOnly(t *testing.T) {
	_, mirror, _ := fixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := boundedOutput(ctx, mirror, "rev-list", "--all"); err == nil {
		t.Fatal("cancelled Git succeeded")
	}
	cmd := reader(context.Background(), mirror, "cat-file", "-e", strings.Repeat("f", 40))
	for _, required := range []string{"GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0"} {
		if !bytes.Contains([]byte(strings.Join(cmd.Env, "\n")), []byte(required)) {
			t.Fatalf("missing %s", required)
		}
	}
	if !strings.Contains(strings.Join(cmd.Args, " "), "protocol.allow=never") {
		t.Fatal("remote protocols enabled")
	}
	// Archived subjects cannot allocate an unbounded output buffer.
	sha := commit(t, mirror, "", strings.Repeat("x", 70<<10))
	if _, err := readCommit(context.Background(), mirror, sha); err == nil {
		t.Fatal("oversized subject accepted")
	}
}

func TestGitAliasesAndUnverifiedCommitterClaims(t *testing.T) {
	root, mirror, db := fixture(t)
	tree := fixtureGit(t, mirror, "", "mktree")
	first := fixtureGit(t, mirror, "tree "+tree+"\nauthor Same Display <Case@Example.invalid> 1577836800 +0000\ncommitter Independent Claim <committer@example.invalid> 1577923200 +0000\n\nfirst\n", "hash-object", "-t", "commit", "-w", "--stdin")
	second := fixtureGit(t, mirror, "tree "+tree+"\nparent "+first+"\nauthor Same Display <case@Example.invalid> 1578009600 +0000\ncommitter Renamed Claim <Case@Example.invalid> 1578096000 +0000\n\nsecond\n", "hash-object", "-t", "commit", "-w", "--stdin")
	fixtureGit(t, mirror, "", "update-ref", "refs/heads/main", second)
	addPush(t, db, "aliases", "repo:owner/repo", pushJSON("", second))
	if failure := runOne(t, root, db); failure != "" {
		t.Fatal(failure)
	}
	p, err := db.ListCommitUsers(context.Background(), "Case@Example.invalid", "identity", 100, 0)
	if err != nil || p.Total != 2 {
		t.Fatalf("case-sensitive identity grouping %+v %v", p, err)
	}
	for _, u := range p.Items {
		if u.Emails[0].Email == "Case@Example.invalid" && (len(u.Names) != 2 || len(u.Emails[0].Roles) != 2 || u.Commits != 2) {
			t.Fatalf("alias roles %+v", u)
		}
	}
	p, err = db.ListCommitUsers(context.Background(), "", "pusher", 100, 0)
	if err != nil || p.Items[0].Commits != 1 || p.Items[0].Name != "actor" || len(p.Items[0].Emails) != 2 {
		t.Fatalf("pusher must describe only head claims %+v %v", p, err)
	}
}

func TestWalkCancellationJoinsActiveFeederAndChild(t *testing.T) {
	_, mirror, _ := fixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- walk(ctx, mirror, []string{"rev-list", "--all", "--stdin"}, func(ctx context.Context, w io.Writer) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}, func(string) error { return nil })
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("feeder did not start")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled walk succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("walk failed to join feeder/child")
	}
}

func TestDeletionPushRetainsActorWithoutClaimingOldAncestry(t *testing.T) {
	root, mirror, db := fixture(t)
	old := commit(t, mirror, "", "deleted branch")
	addPush(t, db, "deletion", "repo:owner/repo", pushJSON(old, strings.Repeat("0", 40)))
	if failure := runOne(t, root, db); failure != "" {
		t.Fatal(failure)
	}
	p, err := db.ListCommitUsers(context.Background(), "", "pusher", 100, 0)
	if err != nil || len(p.Items) != 1 || p.Items[0].Commits != 0 || len(p.Items[0].Emails) != 0 || p.IndexedCommits != 1 {
		t.Fatalf("deletion attribution %+v %v", p, err)
	}
}

func TestBatchIndexAndMalformedRootIsolation(t *testing.T) {
	_, mirror, db := fixture(t)
	ctx := context.Background()
	first := commit(t, mirror, "", "first")
	second := commit(t, mirror, first, "second")
	shas := []string{second, first}
	metadata, err := readCommits(ctx, mirror, shas)
	if err != nil || len(metadata) != 2 || metadata[0].Subject != "second" || metadata[1].Subject != "first" {
		t.Fatalf("metadata order: %v %v", metadata, err)
	}
	roots, err := localRoots(ctx, mirror, []string{first, "--all", strings.Repeat("f", 40), second})
	if err != nil || len(roots) != 2 || roots[0] != first || roots[1] != second {
		t.Fatalf("roots %v %v", roots, err)
	}
	job := store.CommitUserJob{Owner: "Owner", Name: "Repo"}
	if err := indexBatch(ctx, mirror, db, job, []string{first, strings.Repeat("f", 40), second}); err == nil {
		t.Fatal("missing commit reported successful")
	}
	missing, err := db.MissingCommitUsers(ctx, "owner", "repo", shas)
	if err != nil || len(missing) != 0 {
		t.Fatalf("valid page entries were lost: %v %v", missing, err)
	}
	if err := indexBatch(ctx, mirror, db, job, shas); err != nil {
		t.Fatal(err)
	}
	page, err := db.ListCommitUsers(ctx, "", "identity", 20, 0)
	if err != nil || page.IndexedCommits != 2 || page.Total != 2 {
		t.Fatalf("retry changed totals: %v %v", page, err)
	}
}
