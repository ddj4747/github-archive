package store

import (
	"context"
	"database/sql"
	"fmt"
)

// Derived indexes are seeded once under the same BEGIN IMMEDIATE as the
// commit-user schema. The collector and panel may open an old archive together.
// Only successful inserts into the append-only archive advance these tables.
func applyPanelSchema(ctx context.Context, conn *sql.Conn) error {
	var ready bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE name='panel_indexes_v1')`).Scan(&ready); err != nil || ready {
		return err
	}
	for _, q := range []string{
		`CREATE TABLE IF NOT EXISTS panel_totals(id INTEGER PRIMARY KEY CHECK(id=1),events INTEGER,refs INTEGER,commits INTEGER)`,
		`INSERT OR REPLACE INTO panel_totals SELECT 1,(SELECT count(*) FROM activity_events),(SELECT count(*) FROM ref_changes),(SELECT count(*) FROM commit_user_commits)`,
		`CREATE TABLE IF NOT EXISTS panel_event_types(event_type TEXT PRIMARY KEY) WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS panel_actors(login TEXT COLLATE NOCASE PRIMARY KEY) WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS panel_event_repos(repo_owner TEXT COLLATE NOCASE,repo_name TEXT COLLATE NOCASE,PRIMARY KEY(repo_owner,repo_name)) WITHOUT ROWID`,
		`INSERT OR IGNORE INTO panel_event_types SELECT DISTINCT event_type FROM activity_events WHERE event_type<>''`,
		`INSERT OR IGNORE INTO panel_actors SELECT DISTINCT login COLLATE NOCASE FROM activity_events WHERE login<>''`,
		`INSERT OR IGNORE INTO panel_event_repos SELECT DISTINCT repo_owner COLLATE NOCASE,repo_name COLLATE NOCASE FROM activity_events WHERE repo_owner<>'' AND repo_name<>''`,
		`CREATE TRIGGER IF NOT EXISTS panel_event_insert AFTER INSERT ON activity_events BEGIN
				UPDATE panel_totals SET events=events+1;
				INSERT INTO panel_event_types SELECT NEW.event_type WHERE NEW.event_type<>'' ON CONFLICT DO NOTHING;
				INSERT INTO panel_actors SELECT NEW.login WHERE NEW.login<>'' ON CONFLICT DO NOTHING;
				INSERT INTO panel_event_repos SELECT NEW.repo_owner,NEW.repo_name WHERE NEW.repo_owner<>'' AND NEW.repo_name<>'' ON CONFLICT DO NOTHING;
		END`,
		`CREATE INDEX IF NOT EXISTS event_type_time ON activity_events(event_type,julianday(at),event_id,scope)`,
		`CREATE INDEX IF NOT EXISTS event_actor_time ON activity_events(login COLLATE NOCASE,julianday(at),event_id,scope)`,
		`CREATE INDEX IF NOT EXISTS event_repo_time ON activity_events(repo_owner COLLATE NOCASE,repo_name COLLATE NOCASE,julianday(at),event_id,scope)`,
		`CREATE INDEX IF NOT EXISTS event_scope_time ON activity_events(scope,julianday(at),event_id)`,
		`CREATE INDEX IF NOT EXISTS credential_outbox_pending ON credential_outbox(owner,name) WHERE generation>dispatched_generation`,

		`CREATE TABLE IF NOT EXISTS panel_ref_repos(owner TEXT COLLATE NOCASE,name TEXT COLLATE NOCASE,PRIMARY KEY(owner,name)) WITHOUT ROWID`,
		`INSERT OR REPLACE INTO panel_ref_repos SELECT min(owner),min(name) FROM ref_changes GROUP BY owner COLLATE NOCASE,name COLLATE NOCASE`,
		`CREATE TRIGGER IF NOT EXISTS panel_ref_insert AFTER INSERT ON ref_changes BEGIN
				UPDATE panel_totals SET refs=refs+1;
				INSERT INTO panel_ref_repos VALUES(NEW.owner,NEW.name) ON CONFLICT DO UPDATE SET
					owner=min(owner COLLATE BINARY,NEW.owner),name=min(name COLLATE BINARY,NEW.name)
					WHERE NEW.owner<owner COLLATE BINARY OR NEW.name<name COLLATE BINARY;
		END`,
		`CREATE INDEX IF NOT EXISTS ref_observations_first ON ref_observations(owner,name,detected_at)`,
		// Store a narrow key per change, leaving the full five-column identity
		// in ref_changes. Undated rows use insertion order, dated ties use the
		// original binary identity ordering. Either direction can use this index.
		`CREATE TABLE IF NOT EXISTS ref_timeline(change_id INTEGER PRIMARY KEY,at TEXT,source TEXT NOT NULL,kind TEXT NOT NULL)`,
		// Match the TEXT affinity of ref_changes.new_sha in both expressions,
		// so SQLite can seek to the tip instead of scanning a repository.
		`CREATE INDEX IF NOT EXISTS push_by_tip ON activity_events(repo_owner COLLATE NOCASE,repo_name COLLATE NOCASE,
					CAST(COALESCE(json_extract(CASE WHEN json_valid(raw) THEN raw END,'$.payload.head'),
						json_extract(CASE WHEN json_valid(raw) THEN raw END,'$.payload.after')) AS TEXT),julianday(at),event_id,scope)
					WHERE event_type='PushEvent'`,
		refClockView,
		`INSERT OR REPLACE INTO ref_timeline SELECT * FROM resolved_ref_clock`,
		`CREATE INDEX IF NOT EXISTS ref_time ON ref_timeline(julianday(at),CASE WHEN at IS NULL THEN change_id END)`,
		`CREATE INDEX IF NOT EXISTS ref_rewrite_time ON ref_timeline(julianday(at),CASE WHEN at IS NULL THEN change_id END) WHERE kind IN ('force_push','delete')`,
		`CREATE INDEX IF NOT EXISTS ref_recent_time ON ref_timeline(julianday(at)) WHERE source='observation' OR kind IN ('force_push','delete')`,
		`CREATE INDEX IF NOT EXISTS ref_kind_time ON ref_timeline(kind COLLATE NOCASE,julianday(at),CASE WHEN at IS NULL THEN change_id END)`,
		`CREATE INDEX IF NOT EXISTS ref_legacy ON ref_timeline(change_id) WHERE source<>'observation'`,
		// record_ref_observation fires for every new ref. Index its exact clock
		// directly, without searching historical event payloads.
		`CREATE TRIGGER IF NOT EXISTS ref_clock_insert AFTER INSERT ON ref_observations BEGIN
				INSERT INTO ref_timeline SELECT rowid,NEW.detected_at,'observation',kind FROM ref_changes
					WHERE (owner,name,ref_name,old_sha,new_sha)=(NEW.owner,NEW.name,NEW.ref_name,NEW.old_sha,NEW.new_sha)
				ON CONFLICT(change_id) DO UPDATE SET at=excluded.at,source=excluded.source;
		END`,
		`CREATE TRIGGER IF NOT EXISTS ref_clock_update AFTER UPDATE OF detected_at ON ref_observations BEGIN
				UPDATE ref_timeline SET at=NEW.detected_at WHERE change_id=(SELECT rowid FROM ref_changes
					WHERE (owner,name,ref_name,old_sha,new_sha)=(NEW.owner,NEW.name,NEW.ref_name,NEW.old_sha,NEW.new_sha));
		END`,
		`CREATE TRIGGER IF NOT EXISTS ref_clock_delete AFTER DELETE ON ref_observations BEGIN
				INSERT INTO ref_timeline SELECT * FROM resolved_ref_clock WHERE change_id=(SELECT rowid FROM ref_changes
					WHERE (owner,name,ref_name,old_sha,new_sha)=(OLD.owner,OLD.name,OLD.ref_name,OLD.old_sha,OLD.new_sha))
				ON CONFLICT(change_id) DO UPDATE SET at=excluded.at,source=excluded.source;
		END`,
		`CREATE TRIGGER IF NOT EXISTS ref_clock_tip AFTER INSERT ON ref_tip_dates BEGIN
				UPDATE ref_timeline SET at=NEW.committed_at,source='tip_commit' WHERE source='' AND change_id IN (
					SELECT rowid FROM ref_changes WHERE owner=NEW.owner COLLATE NOCASE AND name=NEW.name COLLATE NOCASE
						AND owner=NEW.owner AND name=NEW.name AND new_sha=NEW.sha);
		END`,
		`CREATE TRIGGER IF NOT EXISTS ref_clock_push AFTER INSERT ON activity_events
			WHEN NEW.event_type='PushEvent' AND EXISTS(SELECT 1 FROM ref_timeline WHERE source<>'observation') BEGIN
				INSERT INTO ref_timeline SELECT * FROM resolved_ref_clock WHERE change_id IN (
					SELECT rowid FROM ref_changes WHERE owner=NEW.repo_owner COLLATE NOCASE AND name=NEW.repo_name COLLATE NOCASE
						AND new_sha<>'' AND new_sha=COALESCE(json_extract(CASE WHEN json_valid(NEW.raw) THEN NEW.raw END,'$.payload.head'),
						json_extract(CASE WHEN json_valid(NEW.raw) THEN NEW.raw END,'$.payload.after')))
				ON CONFLICT(change_id) DO UPDATE SET at=excluded.at,source=excluded.source WHERE ref_timeline.source<>'observation';
		END`,

		// Match identities before expanding their aliases. The unfiltered list
		// needs only one key per identity, independent of commit count.
		`CREATE TABLE IF NOT EXISTS commit_user_directory(grp INTEGER,value TEXT,PRIMARY KEY(grp,value)) WITHOUT ROWID`,
		`INSERT OR IGNORE INTO commit_user_directory SELECT 0,lower(login) FROM commit_user_pushes WHERE login<>''`,
		`INSERT OR IGNORE INTO commit_user_directory SELECT 0,lower(login) FROM commit_user_push_links WHERE login<>''`,
		`INSERT OR IGNORE INTO commit_user_directory SELECT 1,email FROM commit_user_evidence WHERE email<>'' GROUP BY email`,
		`INSERT OR IGNORE INTO commit_user_directory SELECT 2,person FROM commit_user_evidence WHERE email='' AND person<>'' GROUP BY person`,
		`CREATE TRIGGER IF NOT EXISTS directory_push AFTER INSERT ON commit_user_pushes WHEN NEW.login<>'' BEGIN
				INSERT INTO commit_user_directory VALUES(0,lower(NEW.login)) ON CONFLICT DO NOTHING; END`,
		`CREATE TRIGGER IF NOT EXISTS directory_link AFTER INSERT ON commit_user_push_links WHEN NEW.login<>'' BEGIN
				INSERT INTO commit_user_directory VALUES(0,lower(NEW.login)) ON CONFLICT DO NOTHING; END`,
		`CREATE TRIGGER IF NOT EXISTS directory_evidence AFTER INSERT ON commit_user_evidence WHEN NEW.email<>'' OR (NEW.email='' AND NEW.person<>'') BEGIN
				INSERT INTO commit_user_directory VALUES(CASE WHEN NEW.email<>'' THEN 1 ELSE 2 END,
					CASE WHEN NEW.email<>'' THEN NEW.email ELSE NEW.person END) ON CONFLICT DO NOTHING; END`,
		`CREATE TRIGGER IF NOT EXISTS panel_commit_insert AFTER INSERT ON commit_user_commits BEGIN UPDATE panel_totals SET commits=commits+1; END`,
		`CREATE INDEX IF NOT EXISTS push_links_by_actor ON commit_user_push_links(lower(login))`,
		`CREATE INDEX IF NOT EXISTS pushes_by_actor ON commit_user_pushes(lower(login))`,
		`CREATE INDEX IF NOT EXISTS push_links_by_tip ON commit_user_push_links(owner,name,sha)`,
		`CREATE INDEX IF NOT EXISTS pushes_by_base ON commit_user_pushes(owner,name,before_sha)`,
		`CREATE INDEX IF NOT EXISTS incomplete_pushes ON commit_user_pushes(complete) WHERE complete=0`,
		`INSERT INTO archive_metadata(name) VALUES('panel_indexes_v1')`,
	} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("build panel indexes: %w", err)
		}
	}
	return nil
}

// The event index covers the summary and reporting projections without
// loading the much larger JSON payloads. Retire only indexes whose keys
// are now prefixes of other indexes, including the evidence primary key.
func applyReportSchema(ctx context.Context, conn *sql.Conn) error {
	var ready bool
	if err := conn.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM archive_metadata WHERE name='report_indexes_v1')`).Scan(&ready); err != nil || ready {
		return err
	}
	for _, q := range []string{
		`DROP INDEX IF EXISTS activity_events_by_type`,
		`DROP INDEX IF EXISTS activity_events_by_actor`,
		`DROP INDEX IF EXISTS activity_events_by_repo`,
		`DROP INDEX IF EXISTS activity_events_by_time`,
		`DROP INDEX IF EXISTS commit_user_evidence_commit`,
		`CREATE INDEX IF NOT EXISTS event_summary_time ON activity_events(julianday(at) DESC,event_id DESC,scope,event_type,login,repo_owner,repo_name,at)`,
		// Record only the timestamp and author row id. Author evidence can
		// arrive from Git or a late event, before or after the committer.
		// A repeated author at the same instant contributes just once.
		`CREATE TABLE IF NOT EXISTS panel_author_time(committed REAL,author_id INTEGER,PRIMARY KEY(committed,author_id)) WITHOUT ROWID`,
		`INSERT OR IGNORE INTO panel_author_time
			SELECT julianday(k.at),a.rowid FROM commit_user_evidence k
			CROSS JOIN commit_user_evidence a ON a.owner=k.owner AND a.name=k.name AND a.sha=k.sha AND a.role='author'
			WHERE k.role='committer' AND julianday(k.at) IS NOT NULL`,
		`CREATE TRIGGER IF NOT EXISTS panel_committer_insert AFTER INSERT ON commit_user_evidence
			WHEN NEW.role='committer' AND julianday(NEW.at) IS NOT NULL BEGIN
				INSERT INTO panel_author_time SELECT julianday(NEW.at),rowid FROM commit_user_evidence
					WHERE owner=NEW.owner AND name=NEW.name AND sha=NEW.sha AND role='author'
					ON CONFLICT DO NOTHING;
		END`,
		`CREATE TRIGGER IF NOT EXISTS panel_author_insert AFTER INSERT ON commit_user_evidence WHEN NEW.role='author' BEGIN
				INSERT INTO panel_author_time SELECT julianday(at),NEW.rowid FROM commit_user_evidence
					WHERE owner=NEW.owner AND name=NEW.name AND sha=NEW.sha AND role='committer' AND julianday(at) IS NOT NULL
					ON CONFLICT DO NOTHING;
		END`,
		`INSERT INTO archive_metadata(name) VALUES('report_indexes_v1')`,
	} {
		if _, err := conn.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("build report indexes: %w", err)
		}
	}
	return nil
}

// Historical rows have no observation. A matching push must identify both
// endpoints and the ref. A later delivery can replace a tip date or supply an
// earlier matching event. Never write these derived times to ref_observations.
const refClockView = `CREATE VIEW IF NOT EXISTS resolved_ref_clock(change_id,at,source,kind) AS
	SELECT c.rowid,COALESCE(o.detected_at,e.at,g.committed_at),
	CASE WHEN o.detected_at IS NOT NULL THEN 'observation'
		WHEN e.at IS NOT NULL THEN 'github_push'
		WHEN g.committed_at IS NOT NULL THEN 'tip_commit' ELSE '' END,c.kind
	FROM ref_changes c LEFT JOIN ref_observations o USING(owner,name,ref_name,old_sha,new_sha)
	LEFT JOIN ref_tip_dates g ON o.detected_at IS NULL AND g.owner=c.owner AND g.name=c.name AND g.sha=c.new_sha
	LEFT JOIN activity_events e ON e.rowid=(
		SELECT a.rowid FROM activity_events a
		WHERE o.detected_at IS NULL AND c.new_sha<>'' AND a.event_type='PushEvent'
			AND a.repo_owner=c.owner COLLATE NOCASE AND a.repo_name=c.name COLLATE NOCASE
			AND julianday(a.at) IS NOT NULL
			AND json_extract(CASE WHEN json_valid(a.raw) THEN a.raw END,'$.payload.ref')=c.ref_name
			AND CAST(COALESCE(json_extract(CASE WHEN json_valid(a.raw) THEN a.raw END,'$.payload.head'),
			json_extract(CASE WHEN json_valid(a.raw) THEN a.raw END,'$.payload.after')) AS TEXT)=c.new_sha
			AND json_extract(CASE WHEN json_valid(a.raw) THEN a.raw END,'$.payload.before')=
			CASE WHEN c.old_sha='' THEN substr('0000000000000000000000000000000000000000000000000000000000000000',1,length(c.new_sha)) ELSE c.old_sha END
		ORDER BY julianday(a.at),a.event_id,a.scope LIMIT 1
	)`
