package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"

	"githubarchive/internal/credentialrules"
	"githubarchive/internal/model"
)

func execCredentialTest(t *testing.T, db *sql.DB, statements ...string) {
	t.Helper()
	for _, q := range statements {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("fixture SQL failed: %v", err)
		}
	}
}

func credentialTestCount(t *testing.T, db *sql.DB, query string) int {
	t.Helper()
	var count int
	if err := db.QueryRow(query).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

// Make a standalone old archive, not a fresh Store with scanner data added to
// the wrong handle. This deliberately includes the old queue-writing triggers.
func legacyCredentialArchive(t *testing.T, root string) *sql.DB {
	t.Helper()
	db, err := openDatabase(filepath.Join(root, "archive.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := Apply(db); err != nil {
		t.Fatal(err)
	}
	if err := applyCredentialSchema(db); err != nil {
		t.Fatal(err)
	}
	execCredentialTest(t, db,
		`DROP TRIGGER credential_event_enqueue`,
		`DROP TRIGGER credential_ref_enqueue`,
		`DROP TRIGGER credential_discovered_enqueue`,
		`DROP TABLE credential_outbox`,
		`DROP TABLE archive_metadata`,
		`DROP TABLE credential_dispatches`,
		`DROP TABLE credential_storage_migrations`,
		`DROP TABLE credential_scanner_state`,
		`DROP TABLE credential_finding_epochs`,
		`DROP TABLE credential_commit_epochs`,
		`DROP TABLE credential_finding_context`,
		`CREATE TRIGGER credential_event_enqueue AFTER INSERT ON activity_events
			WHEN NEW.repo_owner<>'' AND NEW.repo_name<>''
			BEGIN INSERT INTO credential_queue(owner,name) VALUES(NEW.repo_owner,NEW.repo_name)
				ON CONFLICT(owner,name) DO UPDATE SET generation=generation+1; END`,
		`CREATE TRIGGER credential_ref_enqueue AFTER INSERT ON ref_changes
			BEGIN INSERT OR IGNORE INTO credential_queue(owner,name) VALUES(NEW.owner,NEW.name); END`,
		`CREATE TRIGGER credential_discovered_enqueue AFTER INSERT ON discovered_repositories
			BEGIN INSERT OR IGNORE INTO credential_queue(owner,name) VALUES(NEW.owner,NEW.name); END`,
		`INSERT INTO activity_events VALUES('scope','event','PushEvent','actor','old','events','2020-01-01T00:00:00Z','{"original":true}')`,
		`INSERT INTO ref_changes VALUES('old','refs','refs/heads/main','before','after','force_push')`,
		`INSERT INTO ref_tip_dates VALUES('old','refs','before','2019-01-01T00:00:00Z')`,
		`INSERT INTO discovered_repositories VALUES('old','discovery','source','2020-02-01T00:00:00.000000000Z')`,
		`INSERT INTO poll_cursors VALUES('feed','original-cursor')`,
		`INSERT INTO credential_queue VALUES('only','scanner',7,'running',2,123,'mirror_unavailable')`,
		`INSERT INTO credential_findings(rowid,owner,name,sha,path,line,kind,value)
			VALUES(1000,'only','scanner','done','config.js',3,'secret_assignment','true')`,
		`INSERT INTO credential_commits VALUES('only','scanner','done')`,
		`INSERT INTO credential_migrations VALUES(1)`,
	)
	if _, err := db.Exec(`INSERT INTO credential_findings(rowid,owner,name,sha,path,line,kind,value)
		VALUES(2000,'only','scanner','partial','config.js',4,'github_token',?)`, reviewPositive); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO credential_reviews VALUES('github_token','config.js',?,?,1,'')`, reviewPositive, credentialrules.Version); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO credential_review_progress VALUES(?,2000)`, credentialrules.Version); err != nil {
		t.Fatal(err)
	}
	return db
}

func archiveContents(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, table := range []string{"activity_events", "ref_changes", "ref_observations", "ref_tip_dates", "discovered_repositories", "poll_cursors",
		"commit_user_queue", "commit_user_commits", "commit_user_evidence", "commit_user_pushes", "commit_user_push_links"} {
		rows, err := db.Query(`SELECT * FROM ` + table + ` ORDER BY rowid`)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values := make([]any, len(columns))
			pointers := make([]any, len(values))
			for i := range values {
				pointers[i] = &values[i]
			}
			if err := rows.Scan(pointers...); err != nil {
				t.Fatal(err)
			}
			out[table] += fmt.Sprint(values)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	return out
}

func assertCredentialSeparation(t *testing.T, s *Store) {
	t.Helper()
	for _, table := range []string{"credential_findings", "credential_commits", "credential_queue", "credential_reviews", "credential_review_progress", "credential_migrations", "credential_storage_migrations", "credential_dispatches", "credential_scanner_state", "credential_finding_epochs", "credential_commit_epochs", "credential_finding_context"} {
		var main, side int
		if err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&main); err != nil {
			t.Fatal(err)
		}
		if err := s.credentials.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, table).Scan(&side); err != nil {
			t.Fatal(err)
		}
		if main != 0 || side != 1 {
			t.Fatalf("table %s: main=%d sidecar=%d", table, main, side)
		}
	}
	if n := credentialTestCount(t, s.credentials, `SELECT count(*) FROM sqlite_master WHERE name IN ('activity_events','ref_changes','poll_cursors','discovered_repositories')`); n != 0 {
		t.Fatal("event/archive schema created in credential sidecar")
	}
}

func TestCredentialStorageFreshAndIndependentPanelHandle(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	assertCredentialSeparation(t, s)
	ctx := context.Background()
	if err := s.EnqueueCredentials(ctx, "owner", "repo"); err != nil {
		t.Fatal(err)
	}
	job := claimCredential(t, s, time.Now())
	panel, err := OpenCredentialDB(root)
	if err != nil {
		t.Fatal(err)
	}
	defer panel.Close()
	p, err := QueryCredentials(panel, "", "", "", 10, 0)
	if err != nil || p.Queue.Running != 1 {
		t.Fatalf("opening panel sidecar recovered a running job: %+v %v", p.Queue, err)
	}
	// Opening the full store from another process must not recover claims either.
	second, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	second.Close()
	if err := s.FinishCredentials(ctx, job, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	p, err = QueryCredentials(panel, "", "", "", 10, 0)
	if err != nil || p.Queue.Completed != 1 {
		t.Fatalf("independent sidecar handle: %+v %v", p.Queue, err)
	}
}

func TestCredentialStorageMigratesLegacyWithoutRewritingArchive(t *testing.T) {
	root := t.TempDir()
	old := legacyCredentialArchive(t, root)
	before := archiveContents(t, old)
	old.Close()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	assertCredentialSeparation(t, s)
	if !reflect.DeepEqual(before, archiveContents(t, s.db)) {
		t.Fatal("migration changed noncredential archive rows/cursors")
	}
	if n := credentialTestCount(t, s.credentials, `SELECT count(*) FROM credential_review_progress`); n != 0 {
		t.Fatal("legacy rowid watermark was copied")
	}
	if n := credentialTestCount(t, s.credentials, `SELECT count(*) FROM credential_reviews`); n != 1 {
		t.Fatal("derived historical review was lost")
	}
	ctx := context.Background()
	p, err := QueryCredentialFindings(ctx, s.credentials, "only", "scanner", "", 20, 0, false, true)
	if err != nil || p.Total != 2 || p.ScannedCommits != 1 || p.Suppressed != 1 || p.Queue.Running != 1 {
		t.Fatalf("migrated scanner state: total=%d commits=%d hidden=%d queue=%+v err=%v",
			p.Total, p.ScannedCommits, p.Suppressed, p.Queue, err)
	}
	if n := credentialTestCount(t, s.credentials, `SELECT generation FROM credential_queue WHERE owner='only'`); n < 7 {
		t.Fatal("legacy in-flight generation went backwards")
	}
	generation := credentialTestCount(t, s.credentials, `SELECT generation FROM credential_queue WHERE owner='only'`)
	s.Close()
	s, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if n := credentialTestCount(t, s.credentials, `SELECT generation FROM credential_queue WHERE owner='only'`); n != generation {
		t.Fatal("reopening redelivered acknowledged work")
	}
	if done, err := s.CredentialCommitScanned(ctx, "ONLY", "SCANNER", "done"); err != nil || !done {
		t.Fatal("migration/restart lost scanned commit marker")
	}
	if n := credentialTestCount(t, s.db, `SELECT count(*) FROM credential_outbox WHERE owner='only' AND name='scanner'`); n != 1 {
		t.Fatal("queue-only repository missing from permanent recovery registry")
	}
}

func TestCredentialStorageMigrationFailureBeforeDestinationCommit(t *testing.T) {
	root := t.TempDir()
	old := legacyCredentialArchive(t, root)
	before := archiveContents(t, old)
	side, err := OpenCredentialDB(root)
	if err != nil {
		t.Fatal(err)
	}
	defer side.Close()
	execCredentialTest(t, side, `CREATE TRIGGER reject_legacy_finding BEFORE INSERT ON credential_findings
		WHEN NEW.sha='partial' BEGIN SELECT RAISE(ABORT,'fixture failure'); END`)
	if s, err := Open(root); err == nil {
		s.Close()
		t.Fatal("expected destination migration failure")
	}
	if n := credentialTestCount(t, old, `SELECT count(*) FROM credential_findings`); n != 2 {
		t.Fatal("failed migration removed source findings")
	}
	if n := credentialTestCount(t, side, `SELECT count(*) FROM credential_findings`); n != 0 {
		t.Fatal("failed destination transaction was partially committed")
	}
	if !reflect.DeepEqual(before, archiveContents(t, old)) {
		t.Fatal("failed migration changed archive data")
	}
	execCredentialTest(t, side, `DROP TRIGGER reject_legacy_finding`)
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	assertCredentialSeparation(t, s)
	if n := credentialTestCount(t, s.credentials, `SELECT count(*) FROM credential_findings`); n != 2 {
		t.Fatal("retry lost historical findings")
	}
}

func TestCredentialStorageMigrationRestartAfterDestinationCommit(t *testing.T) {
	root := t.TempDir()
	old := legacyCredentialArchive(t, root)
	before := archiveContents(t, old)
	if err := Apply(old); err != nil {
		t.Fatal(err)
	}
	// A foreign-key guard makes DROP fail after the independent destination
	// transaction commits. This models the replay window without test hooks.
	execCredentialTest(t, old,
		`PRAGMA foreign_keys=ON`,
		`CREATE TABLE migration_test_guard(owner TEXT,name TEXT,sha TEXT,
			FOREIGN KEY(owner,name,sha) REFERENCES credential_commits(owner,name,sha))`,
		`INSERT INTO migration_test_guard VALUES('only','scanner','done')`)
	side, err := OpenCredentialDB(root)
	if err != nil {
		t.Fatal(err)
	}
	defer side.Close()
	s := &Store{db: old, credentials: side}
	if err := s.initializeCredentials(); err == nil {
		t.Fatal("expected source removal failure")
	}
	if n := credentialTestCount(t, side, `SELECT count(*) FROM credential_findings`); n != 2 {
		t.Fatal("destination was not committed before source removal")
	}
	if n := credentialTestCount(t, old, `SELECT count(*) FROM credential_findings`); n != 2 {
		t.Fatal("failed source transaction was not rolled back")
	}
	generation := credentialTestCount(t, side, `SELECT generation FROM credential_queue WHERE owner='only'`)
	execCredentialTest(t, old, `DROP TABLE migration_test_guard`)
	if err := s.initializeCredentials(); err != nil {
		t.Fatal(err)
	}
	assertCredentialSeparation(t, s)
	if n := credentialTestCount(t, side, `SELECT count(*) FROM credential_findings`); n != 2 {
		t.Fatal("migration replay duplicated or removed findings")
	}
	if n := credentialTestCount(t, side, `SELECT generation FROM credential_queue WHERE owner='only'`); n != generation {
		t.Fatal("migration replay modified in-flight generation")
	}
	if !reflect.DeepEqual(before, archiveContents(t, old)) {
		t.Fatal("migration replay changed archive rows/cursors")
	}
}

func TestCredentialOutboxFailureReplayAndInFlightGeneration(t *testing.T) {
	s := credentialTestStore(t)
	ctx := context.Background()
	now := time.Now()
	execCredentialTest(t, s.credentials, `CREATE TRIGGER reject_enqueue BEFORE INSERT ON credential_queue
		BEGIN SELECT RAISE(ABORT,'fixture scanner unavailable'); END`)
	event := model.ActivityEvent{Scope: "scope", EventID: "one", RepoOwner: "a", RepoName: "b", At: now, Raw: "{}"}
	if err := s.InTx(func(tx *Tx) error {
		if _, err := tx.InsertEvent(event); err != nil {
			return err
		}
		return tx.SetCursor("feed", "one")
	}); err != nil {
		t.Fatalf("scanner failure prevented archival transaction: %v", err)
	}
	if _, _, err := s.ClaimCredentials(ctx, now); err == nil {
		t.Fatal("expected scanner write failure")
	}
	if n := credentialTestCount(t, s.db, `SELECT dispatched_generation FROM credential_outbox`); n != 0 {
		t.Fatal("failed sidecar write acknowledged main outbox")
	}
	execCredentialTest(t, s.credentials, `DROP TRIGGER reject_enqueue`)
	job := claimCredential(t, s, now)
	if err := s.SaveCredentialCommit(ctx, "a", "b", "completed-sha", nil, true); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishCredentials(ctx, job, "", now); err != nil {
		t.Fatal(err)
	}
	// Destination committed, but main acknowledgement lost: replay must not
	// enqueue the completed job again or remove any scanned markers.
	execCredentialTest(t, s.db, `UPDATE credential_outbox SET dispatched_generation=0`)
	if _, ok, err := s.ClaimCredentials(ctx, now); err != nil || ok {
		t.Fatalf("outbox replay repeated completed work: %v %v", ok, err)
	}
	if done, err := s.CredentialCommitScanned(ctx, "a", "b", "completed-sha"); err != nil || !done {
		t.Fatal("outbox replay lost commit deduplication")
	}
	event.EventID = "two"
	if _, err := s.InsertEvent(event); err != nil {
		t.Fatal(err)
	}
	job = claimCredential(t, s, now)
	event.EventID = "three"
	if _, err := s.InsertEvent(event); err != nil {
		t.Fatal(err)
	}
	// Pump while a worker owns the old generation, then complete that worker.
	if err := s.syncCredentialOutbox(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishCredentials(ctx, job, "", now); err != nil {
		t.Fatal(err)
	}
	next := claimCredential(t, s, now)
	if next.Generation != job.Generation+1 {
		t.Fatal("new archive generation was lost behind a running worker")
	}
}

func TestCredentialOutboxDoesNotLockArchiveWhileWaitingForSidecar(t *testing.T) {
	s := credentialTestStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	execCredentialTest(t, s.db, `INSERT INTO activity_events VALUES('scope','one','PushEvent','actor','a','b','2020-01-01T00:00:00Z','{}')`)
	// Reserve the sole scanner connection so the pump waits after snapshotting
	// main's first generation. No arbitrary sleeps or internal test hooks.
	conn, err := s.credentials.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	waitingBefore := s.credentials.Stats().WaitCount
	done := make(chan error, 1)
	go func() { done <- s.syncCredentialOutbox(ctx) }()
	for s.credentials.Stats().WaitCount == waitingBefore && ctx.Err() == nil {
		runtime.Gosched()
	}
	if ctx.Err() != nil {
		t.Fatal("pump did not reach the scanner connection")
	}
	// This must commit while scanner access is still blocked.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO activity_events VALUES('scope','two','PushEvent','actor','a','b','2020-01-01T00:00:00Z','{}')`); err != nil {
		t.Fatalf("scanner blocked the event archive: %v", err)
	}
	conn.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var generation, dispatched int
	if err := s.db.QueryRow(`SELECT generation,dispatched_generation FROM credential_outbox`).Scan(&generation, &dispatched); err != nil {
		t.Fatal(err)
	}
	if generation != 2 || dispatched != 0 {
		t.Fatal("old delivery acknowledged the concurrently inserted generation")
	}
	job := claimCredential(t, s, time.Now())
	if job.Generation != 2 {
		t.Fatal("concurrent generation was not subsequently delivered")
	}
}

func TestCredentialSidecarDeletionBackfillsRegistryWithoutChangingHistory(t *testing.T) {
	root := t.TempDir()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	execCredentialTest(t, s.db,
		`INSERT INTO activity_events VALUES('scope','event','PushEvent','actor','old','events','2020-01-01T00:00:00Z','{}')`,
		`INSERT INTO ref_changes VALUES('old','refs','refs/heads/main','before','after','force_push')`,
		`INSERT INTO discovered_repositories VALUES('old','discovery','source','2020-02-01T00:00:00.000000000Z')`,
		`INSERT INTO poll_cursors VALUES('feed','retained-cursor')`)
	if err := s.EnqueueCredentials(ctx, "configured", "only"); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		job := claimCredential(t, s, time.Now())
		if err := s.FinishCredentials(ctx, job, "", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	before := archiveContents(t, s.db)
	s.Close()
	if err := os.Remove(filepath.Join(root, "credentials.sqlite")); err != nil {
		t.Fatal(err)
	}
	s, err = Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !reflect.DeepEqual(before, archiveContents(t, s.db)) {
		t.Fatal("sidecar recreation changed archive history or cursors")
	}
	p, err := s.ListCredentials("", "", "", 20, 0)
	if err != nil || p.Queue.Pending != 4 {
		t.Fatalf("sidecar did not backfill all known repositories: %+v %v", p.Queue, err)
	}
	seen := map[string]bool{}
	for range 4 {
		job := claimCredential(t, s, time.Now())
		seen[job.Owner+"/"+job.Name] = true
	}
	for _, repo := range []string{"old/events", "old/refs", "old/discovery", "configured/only"} {
		if !seen[repo] {
			t.Fatalf("missing recovery repository %s", repo)
		}
	}
}

func TestCredentialSimultaneousLegacyOpen(t *testing.T) {
	root := t.TempDir()
	old := legacyCredentialArchive(t, root)
	old.Close()
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s, err := Open(root)
			if err == nil {
				err = s.Close()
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
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	assertCredentialSeparation(t, s)
	if n := credentialTestCount(t, s.credentials, `SELECT count(*) FROM credential_findings`); n != 2 {
		t.Fatal("concurrent migration lost or duplicated findings")
	}
}

func TestReviewLegacyStandaloneCredentialFile(t *testing.T) {
	root := t.TempDir()
	db := legacyCredentialArchive(t, root)
	execCredentialTest(t, db, `DELETE FROM credential_review_progress`)
	before := archiveContents(t, db)
	stats, err := ReviewCredentialFile(context.Background(), filepath.Join(root, "archive.sqlite"), false)
	if err != nil || stats.Total != 2 || stats.Accepted != 1 || stats.Suppressed != 1 {
		t.Fatalf("review legacy standalone: %+v %v", stats, err)
	}
	if !reflect.DeepEqual(before, archiveContents(t, db)) {
		t.Fatal("standalone review changed unrelated archive data")
	}
	if _, err := os.Stat(filepath.Join(root, "credentials.sqlite")); !os.IsNotExist(err) {
		t.Fatal("standalone review unexpectedly created or migrated a sidecar")
	}
}
