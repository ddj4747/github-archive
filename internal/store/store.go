package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"githubarchive/internal/model"
	"modernc.org/sqlite"
)

type Store struct {
	db             *sql.DB
	credentials    *sql.DB
	credentialSync sync.Mutex
}
type Tx struct{ tx *sql.Tx }
type queryer interface {
	Exec(string, ...any) (sql.Result, error)
	QueryRow(string, ...any) *sql.Row
}

// OpenArchive keeps mirrors and logs under dataRoot. Never silently start an
// empty database over an existing archive after a storage setting changes.
func OpenArchive(dataRoot, databaseRoot string) (*Store, error) {
	if dataRoot != databaseRoot {
		if _, err := os.Stat(filepath.Join(databaseRoot, "archive.sqlite")); os.IsNotExist(err) {
			if _, err := os.Stat(filepath.Join(dataRoot, "archive.sqlite")); err == nil {
				return nil, errors.New("archive.sqlite still exists in data_root: stop both services and copy both SQLite databases and their sidecars to database_root before restarting")
			} else if !os.IsNotExist(err) {
				return nil, err
			}
		}
		if err := os.MkdirAll(dataRoot, 0700); err != nil {
			return nil, err
		}
	}
	return Open(databaseRoot)
}

func Open(root string) (*Store, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	db, err := openDatabase(filepath.Join(root, "archive.sqlite"))
	if err != nil {
		return nil, err
	}
	// The first upgrade builds indexes under a single writer lock. Allow
	// the other service to finish the migration when both start together.
	if _, err = db.Exec("PRAGMA busy_timeout=120000"); err == nil {
		err = Apply(db)
	}
	if err == nil {
		_, err = db.Exec("PRAGMA busy_timeout=5000")
	}
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("initialize archive schema: %w", err)
	}
	credentials, err := OpenCredentialDB(root)
	if err != nil {
		db.Close()
		return nil, err
	}
	s := &Store{db: db, credentials: credentials}
	if err = s.initializeCredentials(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func openDatabase(filename string) (*sql.DB, error) {
	path, err := filepath.Abs(filename)
	if err != nil {
		return nil, err
	}
	sqlite.StrictPragmas(true)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	for _, q := range []string{"PRAGMA busy_timeout=5000", "PRAGMA journal_mode=WAL", "PRAGMA synchronous=FULL"} {
		if _, err = db.Exec(q); err != nil {
			db.Close()
			return nil, fmt.Errorf("configure SQLite (%s): %w", q, err)
		}
	}
	return db, nil
}
func (s *Store) Close() error { return errors.Join(s.credentials.Close(), s.db.Close()) }
func insertEvent(q queryer, e model.ActivityEvent) (bool, error) {
	r, err := q.Exec(`INSERT INTO activity_events (scope,event_id,event_type,login,repo_owner,repo_name,at,raw) VALUES (?,?,?,?,?,?,?,?) ON CONFLICT(scope,event_id) DO NOTHING`, e.Scope, e.EventID, e.Type, e.Login, e.RepoOwner, e.RepoName, e.At.Format(time.RFC3339Nano), e.Raw)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n == 1, err
}
func insertRef(q queryer, r model.RefChange) (bool, error) {
	result, err := q.Exec(`INSERT INTO ref_changes (owner,name,ref_name,old_sha,new_sha,kind) VALUES (?,?,?,?,?,?) ON CONFLICT(owner,name,ref_name,old_sha,new_sha) DO NOTHING`, r.Owner, r.Name, r.RefName, r.OldSHA, r.NewSHA, r.Kind)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}
func getCursor(q queryer, feed string) (string, error) {
	var c string
	err := q.QueryRow(`SELECT cursor FROM poll_cursors WHERE feed=?`, feed).Scan(&c)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return c, err
}
func setCursor(q queryer, feed, cursor string) error {
	_, err := q.Exec(`INSERT INTO poll_cursors(feed,cursor) VALUES(?,?) ON CONFLICT(feed) DO UPDATE SET cursor=excluded.cursor`, feed, cursor)
	return err
}
func (s *Store) InsertEvent(e model.ActivityEvent) (bool, error) { return insertEvent(s.db, e) }
func (s *Store) InsertRefChange(r model.RefChange) (bool, error) { return insertRef(s.db, r) }
func (s *Store) GetCursor(feed string) (string, error)           { return getCursor(s.db, feed) }
func (s *Store) SetCursor(feed, cursor string) error             { return setCursor(s.db, feed, cursor) }

const HeartbeatFeed = "service:heartbeat"
const WorkerStateFeed = "service:worker_state"

// MarkHeartbeat records the worker's last successful heartbeat in UTC.
func (s *Store) MarkHeartbeat(at time.Time) error {
	return s.InTx(func(tx *Tx) error {
		if err := tx.SetCursor(HeartbeatFeed, at.UTC().Format(time.RFC3339Nano)); err != nil {
			return err
		}
		return tx.SetCursor(WorkerStateFeed, "running")
	})
}

// ScheduleFeed holds the collector's current polling plan for the panel.
const ScheduleFeed = "service:schedule"

type Schedule struct {
	UpdatedAt         time.Time `json:"updated_at"`
	Workers           int       `json:"workers"`
	SelectedTargets   int       `json:"selected_targets"`
	FriendTargets     int       `json:"friend_targets"`
	FriendPeriodSec   int64     `json:"friend_period_seconds"`
	FriendSpacingMs   int64     `json:"friend_spacing_ms"`
	AverageRepoPollMs int64     `json:"average_repo_poll_ms"`
	RepositoriesBusy  int       `json:"repositories_busy"`
	TriggeredWaiting  int       `json:"triggered_waiting"`
	StartedAt         time.Time `json:"started_at"`
	// SelectedDue counts selected repositories that are due and waiting for a
	// worker; FriendFresh counts friend targets polled within the current rotation.
	SelectedDue  int             `json:"selected_due"`
	FriendFresh  int             `json:"friend_fresh"`
	NextFriendAt *time.Time      `json:"next_friend_at,omitempty"`
	Running      []ScheduleJob   `json:"running"`
	Recent       []ScheduleJob   `json:"recent"`
	LastHour     []ScheduleCount `json:"last_hour"`
}

// ScheduleJob describes one collector poll. Kind is feed, authenticated_feed,
// discovery, or repository; Target is a login or owner/name.
type ScheduleJob struct {
	Kind       string    `json:"kind"`
	Target     string    `json:"target"`
	Reason     string    `json:"reason"`
	Friend     bool      `json:"friend,omitempty"`
	Started    time.Time `json:"started"`
	DurationMs int64     `json:"duration_ms,omitempty"`
	Failed     bool      `json:"failed,omitempty"`
}

type ScheduleCount struct {
	Kind   string `json:"kind"`
	Friend bool   `json:"friend,omitempty"`
	Done   int    `json:"done"`
	Failed int    `json:"failed"`
}

func (s *Store) SetSchedule(v Schedule) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.SetCursor(ScheduleFeed, string(b))
}

// StopHeartbeat retains the last-seen time while marking a clean shutdown.
func (s *Store) StopHeartbeat() error { return s.SetCursor(WorkerStateFeed, "stopped") }

// Heartbeat returns a zero time if the worker has never been seen.
func (s *Store) Heartbeat() (time.Time, error) {
	v, err := s.GetCursor(HeartbeatFeed)
	if err != nil || v == "" {
		return time.Time{}, err
	}
	return time.Parse(time.RFC3339Nano, v)
}
func (t *Tx) InsertEvent(e model.ActivityEvent) (bool, error) { return insertEvent(t.tx, e) }
func (t *Tx) InsertRefChange(r model.RefChange) (bool, error) { return insertRef(t.tx, r) }
func (t *Tx) GetCursor(feed string) (string, error)           { return getCursor(t.tx, feed) }
func (t *Tx) SetCursor(feed, cursor string) error             { return setCursor(t.tx, feed, cursor) }
func (s *Store) InTx(fn func(*Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(&Tx{tx: tx}); err != nil {
		return err
	}
	return tx.Commit()
}

// UpsertDiscovered preserves an existing repository's original source and
// polling time. It can be committed atomically with the discovering event.
func (t *Tx) UpsertDiscovered(owner, name, sourceLogin string) error {
	if !model.ValidSegment(owner) || !model.ValidSegment(name) || !model.ValidSegment(sourceLogin) {
		return fmt.Errorf("invalid discovered repository or login")
	}
	_, err := t.tx.Exec(`INSERT INTO discovered_repositories(owner,name,source_login,last_polled) VALUES(?,?,?,'') ON CONFLICT(owner,name) DO NOTHING`, owner, name, sourceLogin)
	return err
}

// NextDiscovered returns the least recently polled repository for a source.
func (s *Store) NextDiscovered(sourceLogin string) (model.Repository, time.Time, bool, error) {
	var repo model.Repository
	var last string
	err := s.db.QueryRow(`SELECT owner,name,last_polled FROM discovered_repositories WHERE source_login=? COLLATE NOCASE ORDER BY last_polled ASC, owner COLLATE NOCASE, name COLLATE NOCASE LIMIT 1`, sourceLogin).Scan(&repo.Owner, &repo.Name, &last)
	if err == sql.ErrNoRows {
		return model.Repository{}, time.Time{}, false, nil
	}
	if err != nil {
		return model.Repository{}, time.Time{}, false, err
	}
	if last == "" {
		return repo, time.Time{}, true, nil
	}
	at, err := time.Parse(time.RFC3339Nano, last)
	if err != nil {
		return model.Repository{}, time.Time{}, false, fmt.Errorf("invalid discovered repository poll time: %w", err)
	}
	return repo, at.UTC(), true, nil
}

// DiscoveredRepository is a queued repository with its source and last poll.
type DiscoveredRepository struct {
	Repo       model.Repository
	Source     string
	LastPolled time.Time
}

// ListDiscovered returns every queued repository. A zero LastPolled time means
// the repository has never been polled.
func (s *Store) ListDiscovered() ([]DiscoveredRepository, error) {
	rows, err := s.db.Query(`SELECT owner,name,source_login,last_polled FROM discovered_repositories`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DiscoveredRepository
	for rows.Next() {
		var d DiscoveredRepository
		var last string
		if err := rows.Scan(&d.Repo.Owner, &d.Repo.Name, &d.Source, &last); err != nil {
			return nil, err
		}
		if last != "" {
			at, err := time.Parse(time.RFC3339Nano, last)
			if err != nil {
				return nil, fmt.Errorf("invalid discovered repository poll time: %w", err)
			}
			d.LastPolled = at.UTC()
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// LastEventRowID marks the current end of the activity table.
func (s *Store) LastEventRowID() (int64, error) {
	var id int64
	err := s.db.QueryRow(`SELECT COALESCE(max(rowid),0) FROM activity_events`).Scan(&id)
	return id, err
}

// RefEventReposSince lists repositories named by ref-moving events that were
// inserted into a scope after the given row.
func (s *Store) RefEventReposSince(scope string, after int64) ([]model.Repository, error) {
	rows, err := s.db.Query(`SELECT DISTINCT repo_owner,repo_name FROM activity_events
		WHERE rowid>? AND scope=? AND event_type IN ('PushEvent','CreateEvent','DeleteEvent')
		AND repo_owner<>'' AND repo_name<>''`, after, scope)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []model.Repository
	for rows.Next() {
		var r model.Repository
		if err := rows.Scan(&r.Owner, &r.Name); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// MarkDiscoveredPolled records a UTC timestamp for a case-insensitive key.
func (s *Store) MarkDiscoveredPolled(owner, name string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE discovered_repositories SET last_polled=? WHERE owner=? COLLATE NOCASE AND name=? COLLATE NOCASE`, at.UTC().Format("2006-01-02T15:04:05.000000000Z"), owner, name)
	return err
}
func (s *Store) ListEvents(scope string, limit int) ([]model.ActivityEvent, error) {
	if limit < 1 || limit > 100 {
		limit = 100
	}
	rows, err := s.db.Query(`SELECT scope,event_id,event_type,login,repo_owner,repo_name,at,raw FROM activity_events WHERE scope=? ORDER BY at DESC,event_id DESC LIMIT ?`, scope, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var events []model.ActivityEvent
	for rows.Next() {
		var e model.ActivityEvent
		var at string
		if err := rows.Scan(&e.Scope, &e.EventID, &e.Type, &e.Login, &e.RepoOwner, &e.RepoName, &at, &e.Raw); err != nil {
			return nil, err
		}
		e.At, err = time.Parse(time.RFC3339Nano, at)
		if err != nil {
			return nil, fmt.Errorf("invalid event time: %w", err)
		}
		events = append(events, e)
	}
	return events, rows.Err()
}
