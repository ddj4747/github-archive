package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"githubarchive/internal/model"
)

func credentialTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func claimCredential(t *testing.T, s *Store, now time.Time) CredentialJob {
	t.Helper()
	j, ok, err := s.ClaimCredentials(context.Background(), now)
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	return j
}

func TestCredentialQueueTriggersTransactionRaceAndRetry(t *testing.T) {
	s := credentialTestStore(t)
	ctx := context.Background()
	now := time.Now()
	event := model.ActivityEvent{Scope: "repo:a/b", EventID: "1", RepoOwner: "a", RepoName: "b", At: now, Raw: "{}"}
	abort := errors.New("rollback")
	if err := s.InTx(func(tx *Tx) error {
		if _, err := tx.InsertEvent(event); err != nil {
			t.Fatal(err)
		}
		return abort
	}); !errors.Is(err, abort) {
		t.Fatal(err)
	}
	if _, ok, err := s.ClaimCredentials(ctx, now); err != nil || ok {
		t.Fatalf("rolled-back insert enqueued: %v %v", ok, err)
	}
	if _, err := s.InsertEvent(event); err != nil {
		t.Fatal(err)
	}
	j := claimCredential(t, s, now)
	// A Tx insert racing with an in-flight job must survive its completion.
	if err := s.InTx(func(tx *Tx) error {
		_, err := tx.InsertRefChange(model.RefChange{Owner: "A", Name: "B", RefName: "refs/heads/main", NewSHA: "tip", Kind: model.Create})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishCredentials(ctx, j, "", now); err != nil {
		t.Fatal(err)
	}
	newJob := claimCredential(t, s, now)
	if newJob.Generation != j.Generation+1 {
		t.Fatal("new generation lost")
	}
	if err := s.FinishCredentials(ctx, newJob, "mirror_unavailable", now); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.ClaimCredentials(ctx, now.Add(59*time.Second)); err != nil || ok {
		t.Fatalf("retry ignored backoff: %v %v", ok, err)
	}
	retry := claimCredential(t, s, now.Add(time.Minute))
	if retry.Attempts != 1 {
		t.Fatalf("attempts=%d", retry.Attempts)
	}
	// Duplicate source rows must not create another generation.
	if _, err := s.InsertEvent(event); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishCredentials(ctx, retry, "", now); err != nil {
		t.Fatal(err)
	}
	p, err := s.ListCredentials("", "", "", 10, 0)
	if err != nil || p.Queue.Completed != 1 || p.Queue.Pending != 0 {
		t.Fatalf("queue: %+v %v", p.Queue, err)
	}
}

func TestCredentialRestartRecoveryAndPartialDedup(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.EnqueueCredentials(ctx, "a", "b"); err != nil {
		t.Fatal(err)
	}
	claimCredential(t, s, time.Now())
	f := CredentialFinding{Path: ".env.local", Line: 2, Kind: "secret_assignment", Value: "rV8%kL2qY9wN"}
	for range 2 {
		if err := s.SaveCredentialCommit(ctx, "a", "b", "sha", []CredentialFinding{f}, false); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	s, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	p, err := s.ListCredentials("A", "B", "%", 10, 0)
	if err != nil || p.Queue.Running != 1 || p.Total != 1 || p.ScannedCommits != 0 || p.Items[0].Value != f.Value {
		t.Fatalf("partial persistence: totals=%d/%d running=%d err=%v", p.Total, p.ScannedCommits, p.Queue.Running, err)
	}
	if err := s.RecoverCredentialJobs(ctx); err != nil {
		t.Fatal(err)
	}
	j := claimCredential(t, s, time.Now())
	if err := s.SaveCredentialCommit(ctx, "a", "b", "sha", []CredentialFinding{f}, true); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishCredentials(ctx, j, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := Apply(s.db); err != nil {
			t.Fatal(err)
		}
	}
	p, err = s.ListCredentials("", "", "", 10, 0)
	if err != nil || p.Total != 1 || p.ScannedCommits != 1 || p.Queue.Completed != 1 {
		t.Fatalf("completion: totals=%d/%d queue=%+v err=%v", p.Total, p.ScannedCommits, p.Queue, err)
	}
	done, err := s.CredentialCommitScanned(ctx, "A", "B", "sha")
	if !done || err != nil {
		t.Fatalf("dedup: %v %v", done, err)
	}
	if err := s.EnqueueCredentials(ctx, "other", "repo"); err != nil {
		t.Fatal(err)
	}
	other := f
	other.Value = "another"
	if err := s.SaveCredentialCommit(ctx, "other", "repo", "sha", []CredentialFinding{other}, true); err != nil {
		t.Fatal(err)
	}
	p, err = s.ListCredentials("a", "b", "%_", 10, 0)
	if err != nil || p.Total != 0 || p.Items == nil || p.ScannedCommits != 1 {
		t.Fatalf("literal/scope: %+v %v", p, err)
	}
}

func TestCredentialMigrationBackfillAndAtomicClaim(t *testing.T) {
	s := credentialTestStore(t)
	for _, q := range []string{
		`DROP TRIGGER credential_event_enqueue`, `DROP TRIGGER credential_ref_enqueue`,
		`DROP TRIGGER credential_discovered_enqueue`, `DELETE FROM archive_metadata WHERE name='credential_outbox_v1'`,
		`INSERT INTO activity_events VALUES('scope','id','PushEvent','actor','old','events','at','{}')`,
		`INSERT INTO ref_changes VALUES('old','refs','refs/heads/main','','tip','create')`,
		`INSERT INTO discovered_repositories VALUES('old','discovered','person','')`,
	} {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if err := Apply(s.db); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	claimed := make(chan CredentialJob, 10)
	errs := make(chan error, 10)
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			j, ok, err := s.ClaimCredentials(context.Background(), time.Now())
			if err != nil {
				errs <- err
			}
			if ok {
				claimed <- j
			}
		}()
	}
	wg.Wait()
	close(claimed)
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	seen := map[string]bool{}
	for j := range claimed {
		key := fmt.Sprint(j.Owner, "/", j.Name)
		if seen[key] {
			t.Fatalf("double claim: %s", key)
		}
		seen[key] = true
	}
	if len(seen) != 3 {
		t.Fatalf("backfill: %v", seen)
	}
}

func TestCredentialRootsPaging(t *testing.T) {
	s := credentialTestStore(t)
	for i := range 300 {
		if _, err := s.InsertRefChange(model.RefChange{Owner: "a", Name: "b", RefName: "refs/heads/main", NewSHA: fmt.Sprintf("%040x", i)}); err != nil {
			t.Fatal(err)
		}
	}
	first, err := s.CredentialRoots(context.Background(), "A", "B", "")
	if err != nil || len(first) != 256 {
		t.Fatalf("first page: %d %v", len(first), err)
	}
	next, err := s.CredentialRoots(context.Background(), "a", "b", first[len(first)-1])
	if err != nil || len(next) != 44 {
		t.Fatalf("second page: %d %v", len(next), err)
	}
}

func TestCredentialFindingsAndCompletionRollbackTogether(t *testing.T) {
	s := credentialTestStore(t)
	if _, err := s.credentials.Exec(`CREATE TRIGGER reject_test_finding BEFORE INSERT ON credential_findings
		WHEN NEW.path='reject' BEGIN SELECT RAISE(ABORT,'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	err := s.SaveCredentialCommit(context.Background(), "a", "b", "sha", []CredentialFinding{
		{Path: "accepted", Line: 1, Kind: "test", Value: "fixture"},
		{Path: "reject", Line: 1, Kind: "test", Value: "fixture"},
	}, true)
	if err == nil {
		t.Fatal("expected transaction failure")
	}
	p, err := s.ListCredentials("", "", "", 10, 0)
	if err != nil || p.Total != 0 || p.ScannedCommits != 0 {
		t.Fatalf("partial transaction leaked: total=%d commits=%d err=%v", p.Total, p.ScannedCommits, err)
	}
}
