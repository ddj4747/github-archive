package store

import "database/sql"

// Apply creates the append-only archive schema, if needed.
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
		`CREATE TABLE IF NOT EXISTS credential_migrations (version INTEGER PRIMARY KEY)`,
		`CREATE INDEX IF NOT EXISTS ref_changes_credential_old_roots ON ref_changes(owner COLLATE NOCASE,name COLLATE NOCASE,old_sha)`,
		`CREATE INDEX IF NOT EXISTS ref_changes_credential_new_roots ON ref_changes(owner COLLATE NOCASE,name COLLATE NOCASE,new_sha)`,
		`CREATE TRIGGER IF NOT EXISTS credential_event_enqueue AFTER INSERT ON activity_events
			WHEN NEW.repo_owner <> '' AND NEW.repo_name <> ''
			BEGIN
				INSERT INTO credential_queue(owner,name) VALUES(NEW.repo_owner,NEW.repo_name)
				ON CONFLICT(owner,name) DO UPDATE SET generation=generation+1,
					state=CASE WHEN state='running' THEN state ELSE 'pending' END, retry_at=0;
			END`,
		`CREATE TRIGGER IF NOT EXISTS credential_ref_enqueue AFTER INSERT ON ref_changes
			BEGIN
				INSERT INTO credential_queue(owner,name) VALUES(NEW.owner,NEW.name)
				ON CONFLICT(owner,name) DO UPDATE SET generation=generation+1,
					state=CASE WHEN state='running' THEN state ELSE 'pending' END, retry_at=0;
			END`,
		`CREATE TRIGGER IF NOT EXISTS credential_discovered_enqueue AFTER INSERT ON discovered_repositories
			BEGIN INSERT OR IGNORE INTO credential_queue(owner,name) VALUES(NEW.owner,NEW.name); END`,
		// Backfill is SQL-only: retained history never has to fit in Go memory.
		// Its marker is written last, so interruption repeats only idempotent work.
		`INSERT OR IGNORE INTO credential_queue(owner,name)
			SELECT repo_owner,repo_name FROM activity_events WHERE repo_owner<>'' AND repo_name<>''
			AND NOT EXISTS(SELECT 1 FROM credential_migrations WHERE version=1)`,
		`INSERT OR IGNORE INTO credential_queue(owner,name) SELECT owner,name FROM ref_changes
			WHERE NOT EXISTS(SELECT 1 FROM credential_migrations WHERE version=1)`,
		`INSERT OR IGNORE INTO credential_queue(owner,name) SELECT owner,name FROM discovered_repositories
			WHERE NOT EXISTS(SELECT 1 FROM credential_migrations WHERE version=1)`,
		`INSERT OR IGNORE INTO credential_migrations(version) VALUES(1)`,
	}
	for _, statement := range statements {
		if _, err := db.Exec(statement); err != nil {
			return err
		}
	}
	return nil
}
