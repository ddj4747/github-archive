package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"
)

func TestCredentialRescanEpochFenceAndPreservedCandidates(t *testing.T) {
	s := credentialTestStore(t)
	ctx := context.Background()
	now := time.Now()
	if err := s.EnqueueCredentials(ctx, "a", "b"); err != nil {
		t.Fatal(err)
	}
	old := claimCredential(t, s, now)
	legacy := CredentialFinding{Path: "config.js", Line: 3, Kind: "github_token", Value: reviewPositive}
	if err := s.SaveCredentialJobCommit(ctx, old, "sha", []CredentialFinding{legacy}, true); err != nil {
		t.Fatal(err)
	}
	rescan, err := s.RequestCredentialRescan(ctx)
	if err != nil || rescan.Epoch != 1 || rescan.Repositories != 1 {
		t.Fatalf("rescan: %+v %v", rescan, err)
	}
	job := claimCredential(t, s, now)
	if job.Epoch != 1 {
		t.Fatalf("new epoch=%d", job.Epoch)
	}
	again, err := s.RequestCredentialRescan(ctx)
	if err != nil || again != rescan {
		t.Fatalf("running rescan did not coalesce: %+v %v", again, err)
	}
	if err := s.SaveCredentialJobCommit(ctx, old, "stale", []CredentialFinding{legacy}, true); !errors.Is(err, ErrCredentialScanSuperseded) {
		t.Fatalf("stale worker save: %v", err)
	}
	if _, err := s.CredentialJobCommitScanned(ctx, old, "sha"); !errors.Is(err, ErrCredentialScanSuperseded) {
		t.Fatalf("stale worker marker check: %v", err)
	}
	if err := s.FinishCredentials(ctx, old, "", now); err != nil {
		t.Fatal(err)
	}
	page, err := s.ListCredentials("", "", "", 20, 0)
	if err != nil || page.Total != 0 || page.Suppressed != 1 || page.ScannedCommits != 0 || page.Queue.Running != 1 {
		t.Fatalf("stale result or completion escaped fence: %+v %v", page, err)
	}
	if scanned, err := s.CredentialCommitScanned(ctx, "a", "b", "sha"); err != nil || scanned {
		t.Fatalf("old marker was active: %v %v", scanned, err)
	}
	// Deliberately rejected by the old assignment heuristics: engine decisions
	// must be retained without the legacy value filter.
	modern := CredentialFinding{Path: "config.js", Line: 4, Kind: "gitleaks:fixture-rule", Value: "true"}
	if err := s.SaveCredentialJobCommit(ctx, job, "sha", []CredentialFinding{modern}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishCredentials(ctx, job, "", now); err != nil {
		t.Fatal(err)
	}
	page, err = s.ListCredentials("", "", "", 20, 0)
	if err != nil || page.Total != 1 || page.Items[0].Kind != modern.Kind || page.ScannedCommits != 1 || page.RescanPending {
		t.Fatalf("new engine result: %+v %v", page, err)
	}
	all, err := QueryCredentialFindings(ctx, s.credentials, "", "", "", 20, 0, true, true)
	if err != nil || all.Total != 2 {
		t.Fatalf("raw history not accessible: %+v %v", all, err)
	}
	for _, f := range all.Items {
		if f.Kind == legacy.Kind && (!f.Suppressed || f.SuppressionReason != "superseded_scan") {
			t.Fatal("legacy finding missing superseded annotation")
		}
	}
	if n := credentialTestCount(t, s.credentials, `SELECT count(*) FROM credential_findings`); n != 2 {
		t.Fatal("raw findings removed or stale worker wrote data")
	}
	next, err := s.RequestCredentialRescan(ctx)
	if err != nil || next.Epoch != 2 {
		t.Fatalf("completed rescan did not allow a fresh request: %+v %v", next, err)
	}
}

func TestCredentialRescanAllRepositoriesAndUntouchedArchive(t *testing.T) {
	s := credentialTestStore(t)
	ctx := context.Background()
	execCredentialTest(t, s.db,
		`INSERT INTO activity_events VALUES('scope','event','PushEvent','actor','old','events','2020-01-01T00:00:00Z','{"retained":true}')`,
		`INSERT INTO ref_changes VALUES('old','refs','refs/heads/main','before','after','force_push')`,
		`INSERT INTO poll_cursors VALUES('feed','retained-cursor')`,
		`INSERT INTO commit_user_commits VALUES('old','events','sha','retained subject')`,
		`INSERT INTO commit_user_evidence VALUES('old','events','sha','author','Retained identity','person@example.test','2020-01-01','git','','retained subject')`,
		`INSERT INTO commit_user_push_links VALUES('old','events','event','actor','sha','2020-01-01')`,
		`INSERT INTO credential_outbox(owner,name,dispatched_generation) VALUES('registry','only',1)`)
	execCredentialTest(t, s.credentials,
		`INSERT INTO credential_queue(owner,name,state) VALUES('queue','only','completed')`,
		`INSERT INTO credential_commits VALUES('commits','only','old-sha')`,
		`INSERT INTO credential_findings VALUES('findings','only','sha','config.js',3,'secret_assignment','true')`)
	before := archiveContents(t, s.db)
	roots, err := s.CredentialRoots(ctx, "old", "refs", "")
	if err != nil {
		t.Fatal(err)
	}
	result, err := RequestCredentialRescan(ctx, s.db, s.credentials)
	if err != nil || result.Repositories != 6 {
		t.Fatalf("all known repositories: %+v %v", result, err)
	}
	if !reflect.DeepEqual(before, archiveContents(t, s.db)) {
		t.Fatal("rescan changed events, refs, observations, or cursors")
	}
	afterRoots, err := s.CredentialRoots(ctx, "old", "refs", "")
	if err != nil || !reflect.DeepEqual(roots, afterRoots) {
		t.Fatal("rescan changed retained credential roots")
	}
	for range result.Repositories {
		j := claimCredential(t, s, time.Now())
		if j.Epoch != result.Epoch {
			t.Fatal("repository queued under wrong epoch")
		}
		if err := s.FinishCredentials(ctx, j, "", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok, err := s.ClaimCredentials(ctx, time.Now()); err != nil || ok {
		t.Fatalf("unexpected extra job: %v %v", ok, err)
	}
}

func TestCredentialRescanDurableFailureAndRestart(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := s.EnqueueCredentials(ctx, "a", "b"); err != nil {
		t.Fatal(err)
	}
	execCredentialTest(t, s.credentials, `CREATE TRIGGER reject_rescan BEFORE UPDATE ON credential_queue
		BEGIN SELECT RAISE(ABORT,'fixture unavailable'); END`)
	if _, err := s.RequestCredentialRescan(ctx); err == nil {
		t.Fatal("expected sidecar failure")
	}
	if n := credentialTestCount(t, s.db, `SELECT requested-dispatched FROM credential_rescan_requests`); n != 1 {
		t.Fatal("failed bridge lost durable request")
	}
	if n := credentialTestCount(t, s.credentials, `SELECT epoch FROM credential_scanner_state`); n != 0 {
		t.Fatal("failed rescan partially advanced epoch")
	}
	execCredentialTest(t, s.credentials, `DROP TRIGGER reject_rescan`)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	j := claimCredential(t, s, time.Now())
	if j.Epoch != 1 {
		t.Fatalf("restart did not replay durable rescan: %d", j.Epoch)
	}
	// Destination commit/source acknowledgement gap. A completed scan must not
	// be repeated or invalidated when the pending request is replayed.
	execCredentialTest(t, s.db, `UPDATE credential_rescan_requests SET dispatched=0`)
	if err := s.FinishCredentials(ctx, j, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.ClaimCredentials(ctx, time.Now()); err != nil || ok {
		t.Fatalf("acknowledgement retry duplicated rescan: %v %v", ok, err)
	}
	if n := credentialTestCount(t, s.credentials, `SELECT epoch FROM credential_scanner_state`); n != 1 {
		t.Fatal("retry advanced epoch")
	}
}

func TestCredentialScannerPolicyUpgradeAndStandaloneReview(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if err := s.EnqueueCredentials(ctx, "a", "b"); err != nil {
		t.Fatal(err)
	}
	old := claimCredential(t, s, time.Now())
	if err := s.SaveCredentialJobCommit(ctx, old, "old", []CredentialFinding{
		{Path: ".env", Line: 1, Kind: "github_token", Value: reviewPositive},
	}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishCredentials(ctx, old, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := s.PrepareCredentialScanner(ctx, "gitleaks:v1"); err != nil {
		t.Fatal(err)
	}
	job := claimCredential(t, s, time.Now())
	if err := s.PrepareCredentialScanner(ctx, "gitleaks:v1"); err != nil {
		t.Fatal(err)
	}
	if n := credentialTestCount(t, s.credentials, `SELECT count(*) FROM credential_queue WHERE state='running'`); n != 1 {
		t.Fatal("same policy disturbed the active job")
	}
	if done, err := s.CredentialJobCommitScanned(ctx, job, "old"); err != nil || done {
		t.Fatal("upgrade did not invalidate old completed commits")
	}
	if err := s.SaveCredentialJobCommit(ctx, job, "old", []CredentialFinding{
		{Path: ".env", Line: 2, Kind: "gitleaks:test-rule", Value: "true"},
	}, true); err != nil {
		t.Fatal(err)
	}
	for _, dryRun := range []bool{true, false} {
		stats, err := ReviewCredentialFile(ctx, filepath.Join(root, "credentials.sqlite"), dryRun)
		if err != nil || stats.Total != 2 || stats.Accepted != 1 || stats.Suppressed != 1 {
			t.Fatalf("standalone epoch-aware review dry=%v: %+v %v", dryRun, stats, err)
		}
	}
	if err := s.PrepareCredentialScanner(ctx, "gitleaks:v2"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCredentialJobCommit(ctx, job, "stale", nil, true); !errors.Is(err, ErrCredentialScanSuperseded) {
		t.Fatal("policy change did not fence an in-flight job")
	}
	if err := s.PrepareCredentialScanner(ctx, "untrusted input\n"); err == nil {
		t.Fatal("invalid scanner policy accepted")
	}
}

func TestCredentialRescanConcurrentRequestsCoalesce(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	second, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	ctx := context.Background()
	if err := s.EnqueueCredentials(ctx, "a", "b"); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 20)
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			target := s
			if i%2 == 0 {
				target = second
			}
			result, err := target.RequestCredentialRescan(ctx)
			if err == nil && (result.Epoch != 1 || result.Repositories != 1) {
				err = errors.New("concurrent request did not coalesce")
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
}

func TestCredentialRescanDoesNotLockArchiveWaitingForSidecar(t *testing.T) {
	s := credentialTestStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.EnqueueCredentials(ctx, "a", "b"); err != nil {
		t.Fatal(err)
	}
	conn, err := s.credentials.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	waitingBefore := s.credentials.Stats().WaitCount
	done := make(chan error, 1)
	go func() {
		_, err := s.RequestCredentialRescan(ctx)
		done <- err
	}()
	for s.credentials.Stats().WaitCount == waitingBefore && ctx.Err() == nil {
		runtime.Gosched()
	}
	if ctx.Err() != nil {
		t.Fatal("rescan did not reach sidecar connection")
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO activity_events VALUES('scope','event','PushEvent','actor','new','repo','2020-01-01','{}')`); err != nil {
		t.Fatalf("sidecar wait blocked event archival: %v", err)
	}
	conn.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for range 2 {
		job := claimCredential(t, s, time.Now())
		seen[job.Owner+"/"+job.Name] = true
	}
	if !seen["a/b"] || !seen["new/repo"] {
		t.Fatal("event notification racing with rescan was lost")
	}
}

func TestCredentialRescanSourceAckFailureAndRawRowReuse(t *testing.T) {
	s := credentialTestStore(t)
	ctx := context.Background()
	now := time.Now()
	if err := s.EnqueueCredentials(ctx, "a", "b"); err != nil {
		t.Fatal(err)
	}
	old := claimCredential(t, s, now)
	finding := CredentialFinding{Path: ".env", Line: 1, Kind: "gitleaks:test-rule", Value: "true"}
	if err := s.SaveCredentialJobCommit(ctx, old, "sha", []CredentialFinding{finding}, true); err != nil {
		t.Fatal(err)
	}
	execCredentialTest(t, s.db, `CREATE TRIGGER reject_rescan_ack BEFORE UPDATE OF dispatched ON credential_rescan_requests
		BEGIN SELECT RAISE(ABORT,'fixture ack failed'); END`)
	if _, err := s.RequestCredentialRescan(ctx); err == nil {
		t.Fatal("expected source acknowledgement failure")
	}
	if n := credentialTestCount(t, s.credentials, `SELECT epoch FROM credential_scanner_state`); n != 1 {
		t.Fatal("sidecar transaction was not committed before source acknowledgement")
	}
	execCredentialTest(t, s.db, `DROP TRIGGER reject_rescan_ack`)
	job := claimCredential(t, s, now)
	if job.Epoch != 1 {
		t.Fatal("source acknowledgement retry started a second rescan")
	}
	for range 2 {
		if err := s.SaveCredentialJobCommit(ctx, job, "sha", []CredentialFinding{finding}, true); err != nil {
			t.Fatal(err)
		}
	}
	if n := credentialTestCount(t, s.credentials, `SELECT count(*) FROM credential_findings`); n != 1 {
		t.Fatal("reactivating the same raw finding duplicated history")
	}
	if n := credentialTestCount(t, s.credentials, `SELECT count(*) FROM credential_commits`); n != 1 {
		t.Fatal("reactivating a commit duplicated history")
	}
	page, err := s.ListCredentials("", "", "", 10, 0)
	if err != nil || page.Total != 1 || page.ScannedCommits != 1 || page.Suppressed != 0 {
		t.Fatalf("same raw finding did not reactivate in the new epoch: %+v %v", page, err)
	}
}

func TestCredentialRescanCoalescingIncludesNewRegistryEntries(t *testing.T) {
	s := credentialTestStore(t)
	ctx := context.Background()
	if err := s.EnqueueCredentials(ctx, "a", "b"); err != nil {
		t.Fatal(err)
	}
	first, err := s.RequestCredentialRescan(ctx)
	if err != nil {
		t.Fatal(err)
	}
	job := claimCredential(t, s, time.Now())
	execCredentialTest(t, s.db, `INSERT INTO credential_outbox(owner,name) VALUES('new','repo')`)
	second, err := s.RequestCredentialRescan(ctx)
	if err != nil || second.Epoch != first.Epoch || second.Repositories != 2 {
		t.Fatalf("coalesced snapshot omitted new registry entry: %+v %v", second, err)
	}
	if n := credentialTestCount(t, s.credentials, `SELECT count(*) FROM credential_queue WHERE state='running'`); n != 1 {
		t.Fatal("coalescing disturbed running claim")
	}
	if err := s.FinishCredentials(ctx, job, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	next := claimCredential(t, s, time.Now())
	if next.Owner != "new" || next.Name != "repo" || next.Epoch != job.Epoch {
		t.Fatal("coalesced repository was not queued in the active epoch")
	}
}
