package store

import (
	"context"
	"database/sql"
)

// Commit-user metadata belongs to the archive, never the credential database.
func applyCommitUserSchema(db *sql.DB) error {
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
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS commit_user_queue(owner TEXT COLLATE NOCASE,name TEXT COLLATE NOCASE,generation INTEGER NOT NULL DEFAULT 1,state TEXT NOT NULL DEFAULT 'pending',attempts INTEGER NOT NULL DEFAULT 0,retry_at INTEGER NOT NULL DEFAULT 0,error TEXT NOT NULL DEFAULT '',PRIMARY KEY(owner,name))`,
		`CREATE INDEX IF NOT EXISTS commit_user_queue_ready ON commit_user_queue(state,retry_at)`,
		`CREATE TABLE IF NOT EXISTS commit_user_commits(owner TEXT COLLATE NOCASE,name TEXT COLLATE NOCASE,sha TEXT,subject TEXT NOT NULL,PRIMARY KEY(owner,name,sha))`,
		`CREATE TABLE IF NOT EXISTS commit_user_evidence(owner TEXT COLLATE NOCASE,name TEXT COLLATE NOCASE,sha TEXT,role TEXT,person TEXT,email TEXT,at TEXT,source TEXT,event_id TEXT,subject TEXT,PRIMARY KEY(owner,name,sha,role,person,email,source,event_id))`,
		`CREATE INDEX IF NOT EXISTS commit_user_evidence_commit ON commit_user_evidence(owner,name,sha)`,
		// Lists identities in id order and covers the search columns without reading commit subjects.
		`CREATE INDEX IF NOT EXISTS commit_user_evidence_identity ON commit_user_evidence(email,person,owner,name)`,
		// Commit-date windows for panel statistics; one row per commit role.
		`CREATE INDEX IF NOT EXISTS commit_user_evidence_committed ON commit_user_evidence(julianday(at)) WHERE role='committer'`,
		`CREATE TABLE IF NOT EXISTS commit_user_pushes(owner TEXT COLLATE NOCASE,name TEXT COLLATE NOCASE,event_id TEXT,login TEXT COLLATE NOCASE,at TEXT,before_sha TEXT,head_sha TEXT,raw TEXT,complete INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(owner,name,event_id))`,
		`CREATE TABLE IF NOT EXISTS commit_user_push_links(owner TEXT COLLATE NOCASE,name TEXT COLLATE NOCASE,event_id TEXT,login TEXT COLLATE NOCASE,sha TEXT,at TEXT,PRIMARY KEY(owner,name,event_id,sha))`,
		`CREATE INDEX IF NOT EXISTS commit_user_push_pending ON commit_user_pushes(owner,name,complete,event_id)`,
		`CREATE TRIGGER IF NOT EXISTS commit_user_event_enqueue AFTER INSERT ON activity_events WHEN NEW.repo_owner<>'' AND NEW.repo_name<>'' BEGIN
			INSERT INTO commit_user_queue(owner,name) VALUES(NEW.repo_owner,NEW.repo_name) ON CONFLICT(owner,name) DO UPDATE SET generation=generation+1,state=CASE WHEN state='running' THEN state ELSE 'pending' END,retry_at=0;
			INSERT OR IGNORE INTO commit_user_pushes(owner,name,event_id,login,at,before_sha,head_sha,raw) SELECT NEW.repo_owner,NEW.repo_name,NEW.event_id,NEW.login,NEW.at,'','',NEW.raw WHERE NEW.event_type='PushEvent';
		END`,
		`CREATE TRIGGER IF NOT EXISTS commit_user_ref_enqueue AFTER INSERT ON ref_changes BEGIN
			INSERT INTO commit_user_queue(owner,name) VALUES(NEW.owner,NEW.name) ON CONFLICT(owner,name) DO UPDATE SET generation=generation+1,state=CASE WHEN state='running' THEN state ELSE 'pending' END,retry_at=0;
		END`,
		`CREATE TRIGGER IF NOT EXISTS commit_user_discovered_enqueue AFTER INSERT ON discovered_repositories BEGIN
			INSERT INTO commit_user_queue(owner,name) VALUES(NEW.owner,NEW.name) ON CONFLICT(owner,name) DO UPDATE SET generation=generation+1,state=CASE WHEN state='running' THEN state ELSE 'pending' END,retry_at=0;
		END`,
	} {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	var seeded bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE name='commit_users_v1')`).Scan(&seeded); err != nil {
		return err
	}
	if !seeded {
		for _, q := range []string{
			`INSERT OR IGNORE INTO commit_user_queue(owner,name) SELECT repo_owner,repo_name FROM activity_events WHERE repo_owner<>'' AND repo_name<>''`,
			`INSERT OR IGNORE INTO commit_user_queue(owner,name) SELECT owner,name FROM ref_changes`,
			`INSERT OR IGNORE INTO commit_user_queue(owner,name) SELECT owner,name FROM discovered_repositories`,
			`INSERT OR IGNORE INTO commit_user_pushes(owner,name,event_id,login,at,before_sha,head_sha,raw) SELECT repo_owner,repo_name,event_id,login,at,'','',raw FROM activity_events WHERE event_type='PushEvent' AND repo_owner<>'' AND repo_name<>'' ORDER BY rowid`,
			`INSERT OR IGNORE INTO archive_metadata(name) VALUES('commit_users_v1')`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
	}
	if err := applyPanelSchema(ctx, tx); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `COMMIT`)
	return err
}
