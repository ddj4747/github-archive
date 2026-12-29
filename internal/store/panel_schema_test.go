package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPanelUpgradeAndLateEvidence(t *testing.T) {
	db, err := openDatabase(filepath.Join(t.TempDir(), "archive.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// Historical rows precede the observation trigger. Exercise an actual
	// upgrade, including a malformed push and a creation with an all-zero base.
	execCredentialTest(t, db,
		`CREATE TABLE ref_changes(owner TEXT,name TEXT,ref_name TEXT,old_sha TEXT,new_sha TEXT,kind TEXT,PRIMARY KEY(owner,name,ref_name,old_sha,new_sha))`,
		`CREATE TABLE activity_events(scope TEXT,event_id TEXT,event_type TEXT,login TEXT,repo_owner TEXT,repo_name TEXT,at TEXT,raw TEXT,PRIMARY KEY(scope,event_id))`,
		`INSERT INTO ref_changes VALUES ('O','R','main','','abcd','create')`,
		`INSERT INTO activity_events VALUES ('s','1','PushEvent','Actor','o','r','2025-01-01','{')`)
	if err := Apply(db); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query("EXPLAIN QUERY PLAN SELECT * FROM resolved_ref_clock WHERE change_id=1")
	if err != nil {
		t.Fatal(err)
	}
	var plan string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan += detail + "\n"
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	if !strings.Contains(plan, "push_by_tip") || !strings.Contains(plan, "<expr>=?") {
		t.Fatalf("expected push tip lookup, got %s", plan)
	}
	clock := func(source, at string) {
		t.Helper()
		var gotSource, gotAt string
		if err := db.QueryRow(`SELECT source,COALESCE(at,'') FROM ref_timeline WHERE change_id=1`).Scan(&gotSource, &gotAt); err != nil || gotSource != source || gotAt != at {
			t.Fatalf("clock %s %s, expected %s %s (%v)", gotSource, gotAt, source, at, err)
		}
	}
	clock("", "")
	execCredentialTest(t, db, `INSERT INTO ref_tip_dates VALUES('O','R','abcd','2025-01-02')`)
	clock("tip_commit", "2025-01-02")
	execCredentialTest(t, db, `INSERT INTO activity_events VALUES ('s','2','PushEvent','actor','o','r','2025-01-05','{"payload":{"before":"0000","after":"abcd","ref":"other"}}')`)
	clock("tip_commit", "2025-01-02")
	execCredentialTest(t, db, `INSERT INTO activity_events VALUES ('s','3','PushEvent','actor','o','r','2025-01-04','{"payload":{"before":"0000","after":"abcd","ref":"main"}}')`)
	clock("github_push", "2025-01-04")
	execCredentialTest(t, db, `INSERT INTO activity_events VALUES ('s','4','PushEvent','actor','o','r','2025-01-03','{"payload":{"before":"0000","head":"abcd","ref":"main"}}')`)
	clock("github_push", "2025-01-03")
	execCredentialTest(t, db, `INSERT INTO ref_observations VALUES ('O','R','main','','abcd','2025-01-07')`,
		`INSERT OR IGNORE INTO activity_events SELECT * FROM activity_events`,
		`INSERT OR IGNORE INTO ref_changes SELECT * FROM ref_changes`,
		`BEGIN; INSERT INTO ref_changes VALUES('o','r','main','abcd','e','update'); ROLLBACK`)
	if err := Apply(db); err != nil {
		t.Fatal(err)
	}
	clock("observation", "2025-01-07")
	var events, refs, actors, users int
	if err := db.QueryRow(`SELECT events,refs,(SELECT count(*) FROM panel_actors),(SELECT count(*) FROM commit_user_directory) FROM panel_totals`).Scan(&events, &refs, &actors, &users); err != nil || events != 4 || refs != 1 || actors != 1 || users != 1 {
		t.Fatalf("unexpected totals %d %d %d %d (%v)", events, refs, actors, users, err)
	}
}

func TestIncompleteDatabaseMove(t *testing.T) {
	root := t.TempDir()
	dest := filepath.Join(t.TempDir(), "empty")
	old, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if err = old.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err := OpenArchive(root, dest); err == nil {
		s.Close()
		t.Fatal("silently opened empty database")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatal("created destination during failed migration")
	}
}

func TestAuthorTimeMatchesEvidenceJoin(t *testing.T) {
	db, err := openDatabase(filepath.Join(t.TempDir(), "archive.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	execCredentialTest(t, db,
		`CREATE TABLE commit_user_evidence(owner TEXT COLLATE NOCASE,name TEXT COLLATE NOCASE,sha TEXT,role TEXT,person TEXT,email TEXT,at TEXT,source TEXT,event_id TEXT,subject TEXT,PRIMARY KEY(owner,name,sha,role,person,email,source,event_id))`,
		`CREATE INDEX commit_user_evidence_commit ON commit_user_evidence(owner,name,sha)`,
		`INSERT INTO commit_user_evidence VALUES
			('o','r','1','author','old','a','2019-01-01','git','',''),
			('O','R','1','committer','c','c','2026-01-02','git','',''),
			('o','r','2','committer','c','c','2026-01-03','git','','')`)
	check := func(want int) {
		t.Helper()
		if err := Apply(db); err != nil {
			t.Fatal(err)
		}
		var count, matched int
		err := db.QueryRow(`WITH expected AS (
			SELECT DISTINCT julianday(k.at),a.rowid FROM commit_user_evidence k
			JOIN commit_user_evidence a USING(owner,name,sha)
			WHERE k.role='committer' AND a.role='author' AND julianday(k.at) IS NOT NULL
		) SELECT (SELECT count(*) FROM panel_author_time),
			(SELECT count(*) FROM (SELECT * FROM panel_author_time INTERSECT SELECT * FROM expected))`).Scan(&count, &matched)
		if err != nil || count != want || matched != want {
			t.Fatalf("author rows=%d matched=%d want=%d err=%v", count, matched, want, err)
		}
	}
	check(1)
	execCredentialTest(t, db, `INSERT INTO commit_user_evidence VALUES
		('o','r','2','author','late','b','2024-01-01','event','12',''),
		('o','r','2','committer','other','c','2026-01-03','git','',''),
		('o','r','2','committer','second','c','2026-02-01','git','',''),
		('o','r','2','committer','bad','c','invalid','git','',''),
		('o','fork','2','author','fork','x','2026-01-03','git','',''),
		('o','r','3','author','first','d','','event','13',''),
		('o','r','3','committer','last','c','2026-01-04','git','','')`,
		`INSERT OR IGNORE INTO commit_user_evidence SELECT * FROM commit_user_evidence`,
		`BEGIN; INSERT INTO commit_user_evidence VALUES('o','r','2','author','rollback','e','','event','14',''); ROLLBACK`)
	check(4)
}

func TestScanCounterFollowsEpochAndRetry(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	check := func(want int) {
		t.Helper()
		var n int
		if err := s.credentials.QueryRow(CurrentScanCount).Scan(&n); err != nil || n != want {
			t.Fatalf("scan count %d want %d (%v)", n, want, err)
		}
	}
	check(0)
	for _, sha := range []string{"abc", "def", "abc"} {
		if err := s.SaveCredentialCommit(ctx, "o", "r", sha, nil, true); err != nil {
			t.Fatal(err)
		}
	}
	check(2)
	if _, err := s.RequestCredentialRescan(ctx); err != nil {
		t.Fatal(err)
	}
	check(0)
	for _, sha := range []string{"abc", "abc", "ghi"} {
		if err := s.SaveCredentialCommit(ctx, "o", "r", sha, nil, true); err != nil {
			t.Fatal(err)
		}
	}
	check(2)
}
