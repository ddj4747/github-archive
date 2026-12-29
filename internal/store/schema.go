package store

import (
	"context"
	"database/sql"
)

// Apply creates the archive schema. Credential contents live only in the
// separate database; this database retains a repository-only durable outbox.
func Apply(db *sql.DB) error {
	statements := []string{
		`CREATE TABLE IF NOT EXISTS activity_events (scope TEXT NOT NULL, event_id TEXT NOT NULL, event_type TEXT NOT NULL, login TEXT NOT NULL, repo_owner TEXT NOT NULL, repo_name TEXT NOT NULL, at TEXT NOT NULL, raw TEXT NOT NULL, PRIMARY KEY(scope, event_id))`,
		`CREATE INDEX IF NOT EXISTS activity_events_by_type ON activity_events(event_type)`,
		`CREATE INDEX IF NOT EXISTS activity_events_by_time ON activity_events(julianday(at),event_id,scope)`,
		`CREATE INDEX IF NOT EXISTS activity_events_by_actor ON activity_events(login COLLATE NOCASE)`,
		`CREATE INDEX IF NOT EXISTS activity_events_by_repo ON activity_events(repo_owner COLLATE NOCASE,repo_name COLLATE NOCASE)`,
		`CREATE TABLE IF NOT EXISTS ref_changes (owner TEXT NOT NULL, name TEXT NOT NULL, ref_name TEXT NOT NULL, old_sha TEXT NOT NULL, new_sha TEXT NOT NULL, kind TEXT NOT NULL, PRIMARY KEY(owner, name, ref_name, old_sha, new_sha))`,
		`CREATE INDEX IF NOT EXISTS ref_changes_rewrites_before ON ref_changes(owner COLLATE NOCASE,name COLLATE NOCASE,old_sha) WHERE kind IN ('force_push','delete')`,
		`CREATE INDEX IF NOT EXISTS ref_changes_rewrites_after ON ref_changes(owner COLLATE NOCASE,name COLLATE NOCASE,new_sha) WHERE kind IN ('force_push','delete')`,
		`CREATE TABLE IF NOT EXISTS ref_observations (
			owner TEXT NOT NULL, name TEXT NOT NULL, ref_name TEXT NOT NULL, old_sha TEXT NOT NULL, new_sha TEXT NOT NULL,
			detected_at TEXT NOT NULL,
			PRIMARY KEY(owner,name,ref_name,old_sha,new_sha)
		)`,
		`CREATE INDEX IF NOT EXISTS ref_observations_by_time ON ref_observations(detected_at DESC)`,
		`CREATE TABLE IF NOT EXISTS ref_tip_dates (
			owner TEXT NOT NULL, name TEXT NOT NULL, sha TEXT NOT NULL, committed_at TEXT NOT NULL,
			PRIMARY KEY(owner,name,sha)
		)`,
		`CREATE TRIGGER IF NOT EXISTS record_ref_observation AFTER INSERT ON ref_changes
			BEGIN INSERT INTO ref_observations VALUES (NEW.owner,NEW.name,NEW.ref_name,NEW.old_sha,NEW.new_sha,strftime('%Y-%m-%dT%H:%M:%fZ','now')); END`,
		`CREATE TABLE IF NOT EXISTS poll_cursors (feed TEXT NOT NULL PRIMARY KEY, cursor TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS discovered_repositories (owner TEXT NOT NULL COLLATE NOCASE, name TEXT NOT NULL COLLATE NOCASE, source_login TEXT NOT NULL COLLATE NOCASE, last_polled TEXT NOT NULL, PRIMARY KEY(owner, name))`,
		`CREATE INDEX IF NOT EXISTS discovered_repositories_schedule ON discovered_repositories(source_login, last_polled, owner, name)`,
		`CREATE TABLE IF NOT EXISTS archive_metadata (name TEXT PRIMARY KEY)`,
		`CREATE TABLE IF NOT EXISTS credential_outbox (
			owner TEXT NOT NULL COLLATE NOCASE, name TEXT NOT NULL COLLATE NOCASE,
			generation INTEGER NOT NULL DEFAULT 1,
			dispatched_generation INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(owner,name)
		)`,
		`CREATE TABLE IF NOT EXISTS credential_rescan_requests (
			id INTEGER PRIMARY KEY CHECK(id=1), requested INTEGER NOT NULL DEFAULT 0,
			dispatched INTEGER NOT NULL DEFAULT 0
		)`,
		`INSERT OR IGNORE INTO credential_rescan_requests(id) VALUES(1)`,
		`CREATE INDEX IF NOT EXISTS ref_changes_credential_old_roots ON ref_changes(owner COLLATE NOCASE,name COLLATE NOCASE,old_sha)`,
		`CREATE INDEX IF NOT EXISTS ref_changes_credential_new_roots ON ref_changes(owner COLLATE NOCASE,name COLLATE NOCASE,new_sha)`,
		`DROP TRIGGER IF EXISTS credential_event_enqueue`,
		`DROP TRIGGER IF EXISTS credential_ref_enqueue`,
		`DROP TRIGGER IF EXISTS credential_discovered_enqueue`,
		`CREATE TRIGGER credential_event_enqueue AFTER INSERT ON activity_events
			WHEN NEW.repo_owner <> '' AND NEW.repo_name <> ''
			BEGIN
				INSERT INTO credential_outbox(owner,name) VALUES(NEW.repo_owner,NEW.repo_name)
				ON CONFLICT(owner,name) DO UPDATE SET generation=generation+1;
			END`,
		`CREATE TRIGGER credential_ref_enqueue AFTER INSERT ON ref_changes
			BEGIN
				INSERT INTO credential_outbox(owner,name) VALUES(NEW.owner,NEW.name)
				ON CONFLICT(owner,name) DO UPDATE SET generation=generation+1;
			END`,
		`CREATE TRIGGER credential_discovered_enqueue AFTER INSERT ON discovered_repositories
			BEGIN
				INSERT INTO credential_outbox(owner,name) VALUES(NEW.owner,NEW.name)
				ON CONFLICT(owner,name) DO UPDATE SET generation=generation+1;
			END`,
	}
	ctx := context.Background()
	tx, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer tx.Close()
	if _, err := tx.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	defer tx.ExecContext(ctx, `ROLLBACK`)
	for _, statement := range statements {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	var seeded int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM archive_metadata WHERE name='credential_outbox_v1'`).Scan(&seeded); err != nil {
		return err
	}
	if seeded == 0 {
		for _, statement := range []string{
			`INSERT OR IGNORE INTO credential_outbox(owner,name) SELECT repo_owner,repo_name FROM activity_events WHERE repo_owner<>'' AND repo_name<>''`,
			`INSERT OR IGNORE INTO credential_outbox(owner,name) SELECT owner,name FROM ref_changes`,
			`INSERT OR IGNORE INTO credential_outbox(owner,name) SELECT owner,name FROM discovered_repositories`,
			`INSERT INTO archive_metadata(name) VALUES('credential_outbox_v1')`,
		} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return err
			}
		}
	}
	_, err = tx.ExecContext(ctx, `COMMIT`)
	if err != nil {
		return err
	}
	tx.Close()
	return applyCommitUserSchema(db)
}

func applyCredentialSchema(db *sql.DB) error {
	for _, statement := range []string{
		`CREATE TABLE IF NOT EXISTS credential_queue (
			owner TEXT NOT NULL COLLATE NOCASE, name TEXT NOT NULL COLLATE NOCASE,
			generation INTEGER NOT NULL DEFAULT 1, state TEXT NOT NULL DEFAULT 'pending',
			attempts INTEGER NOT NULL DEFAULT 0, retry_at INTEGER NOT NULL DEFAULT 0,
			error TEXT NOT NULL DEFAULT '', PRIMARY KEY(owner,name)
		)`,
		`CREATE INDEX IF NOT EXISTS credential_queue_ready ON credential_queue(state,retry_at)`,
		`CREATE TABLE IF NOT EXISTS credential_commits (
			owner TEXT NOT NULL COLLATE NOCASE, name TEXT NOT NULL COLLATE NOCASE,
			sha TEXT NOT NULL, PRIMARY KEY(owner,name,sha)
		)`,
		`CREATE TABLE IF NOT EXISTS credential_findings (
			owner TEXT NOT NULL COLLATE NOCASE, name TEXT NOT NULL COLLATE NOCASE,
			sha TEXT NOT NULL, path TEXT NOT NULL, line INTEGER NOT NULL,
			kind TEXT NOT NULL, value TEXT NOT NULL,
			PRIMARY KEY(owner,name,sha,path,line,kind,value)
		)`,
		`CREATE TABLE IF NOT EXISTS credential_finding_context (
			finding_id INTEGER PRIMARY KEY, source_line TEXT NOT NULL,
			truncated INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE IF NOT EXISTS credential_migrations (version INTEGER PRIMARY KEY)`,
		`CREATE TABLE IF NOT EXISTS credential_storage_migrations (name TEXT PRIMARY KEY)`,
		`CREATE TABLE IF NOT EXISTS credential_dispatches (
			owner TEXT NOT NULL COLLATE NOCASE, name TEXT NOT NULL COLLATE NOCASE,
			generation INTEGER NOT NULL, PRIMARY KEY(owner,name)
		)`,
	} {
		if _, err := db.Exec(statement); err != nil {
			return err
		}
	}
	if err := applyCredentialRescanSchema(db); err != nil {
		return err
	}
	if err := applyCredentialReviewSchema(db); err != nil {
		return err
	}
	return applyScanCounts(db)
}

func applyCredentialRescanSchema(db *sql.DB) error {
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS credential_scanner_state (
			id INTEGER PRIMARY KEY CHECK(id=1), epoch INTEGER NOT NULL DEFAULT 0,
			engine TEXT NOT NULL DEFAULT '', rescan_pending INTEGER NOT NULL DEFAULT 0,
			last_request INTEGER NOT NULL DEFAULT 0
		)`,
		`INSERT OR IGNORE INTO credential_scanner_state(id) VALUES(1)`,
		`CREATE TABLE IF NOT EXISTS credential_finding_epochs (
			finding_id INTEGER PRIMARY KEY, epoch INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS credential_commit_epochs (
			commit_id INTEGER PRIMARY KEY, epoch INTEGER NOT NULL
		)`,
	} {
		if _, err := db.Exec(q); err != nil {
			return err
		}
	}
	return nil
}

// Reviews are derived annotations. Never delete or rewrite archived findings
// when a detector's precision rules change.
func applyCredentialReviewSchema(db *sql.DB) error {
	for _, statement := range []string{
		`CREATE TABLE IF NOT EXISTS credential_reviews (
			kind TEXT NOT NULL, path TEXT NOT NULL, value TEXT NOT NULL,
			version INTEGER NOT NULL, accepted INTEGER NOT NULL, reason TEXT NOT NULL,
			PRIMARY KEY(kind,path,value,version)
		)`,
		`CREATE TABLE IF NOT EXISTS credential_review_progress (
			version INTEGER PRIMARY KEY, last_rowid INTEGER NOT NULL
		)`,
	} {
		if _, err := db.Exec(statement); err != nil {
			return err
		}
	}
	return nil
}

// Commits without an epoch marker belong to epoch zero. A rescan moves
// existing markers between epochs, so retries must not add another commit.
func applyScanCounts(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Take the writer lock before checking the one-time backfill marker.
	res, err := tx.Exec(`INSERT OR IGNORE INTO credential_storage_migrations(name) VALUES('scan_counts_v1')`)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	for _, q := range []string{
		`CREATE TABLE credential_scan_totals(epoch INTEGER PRIMARY KEY,commits INTEGER NOT NULL)`,
		`INSERT INTO credential_scan_totals SELECT COALESCE(e.epoch,0),count(*) FROM credential_commits c
			LEFT JOIN credential_commit_epochs e ON e.commit_id=c.rowid GROUP BY COALESCE(e.epoch,0)`,
		`CREATE TRIGGER scan_counter_new AFTER INSERT ON credential_commits BEGIN
			INSERT INTO credential_scan_totals VALUES(0,1) ON CONFLICT DO UPDATE SET commits=commits+1;
		END`,
		`CREATE TRIGGER scan_counter_epoch AFTER INSERT ON credential_commit_epochs WHEN NEW.epoch<>0 BEGIN
			UPDATE credential_scan_totals SET commits=commits-1 WHERE epoch=0;
			INSERT INTO credential_scan_totals VALUES(NEW.epoch,1) ON CONFLICT DO UPDATE SET commits=commits+1;
		END`,
		`CREATE TRIGGER scan_counter_rescan AFTER UPDATE OF epoch ON credential_commit_epochs WHEN NEW.epoch<>OLD.epoch BEGIN
			UPDATE credential_scan_totals SET commits=commits-1 WHERE epoch=OLD.epoch;
			INSERT INTO credential_scan_totals VALUES(NEW.epoch,1) ON CONFLICT DO UPDATE SET commits=commits+1;
		END`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return tx.Commit()
}
