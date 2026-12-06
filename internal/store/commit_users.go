package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"githubarchive/internal/model"
)

type CommitUserJob struct {
	Owner, Name string
	Generation  int64
	Attempts    int
}

func (s *Store) RecoverCommitUserJobs(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE commit_user_queue SET state='pending',retry_at=0 WHERE state='running'`)
	return err
}

func (s *Store) EnqueueCommitUsers(ctx context.Context, owner, name string) error {
	if !model.ValidSegment(owner) || !model.ValidSegment(name) {
		return errors.New("invalid repository")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO commit_user_queue(owner,name) VALUES(?,?) ON CONFLICT(owner,name) DO UPDATE SET generation=generation+1,state=CASE WHEN state='running' THEN state ELSE 'pending' END,retry_at=0`, owner, name)
	return err
}

func (s *Store) ClaimCommitUsers(ctx context.Context, now time.Time) (CommitUserJob, bool, error) {
	var j CommitUserJob
	err := s.db.QueryRowContext(ctx, `UPDATE commit_user_queue SET state='running' WHERE (owner,name)=(SELECT owner,name FROM commit_user_queue WHERE state IN ('pending','failed') AND retry_at<=? ORDER BY retry_at,owner,name LIMIT 1) RETURNING owner,name,generation,attempts`, now.Unix()).Scan(&j.Owner, &j.Name, &j.Generation, &j.Attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return j, false, nil
	}
	return j, err == nil, err
}

func (s *Store) FinishCommitUsers(ctx context.Context, j CommitUserJob, failure string, now time.Time) error {
	state, attempts, retry := "completed", 0, int64(0)
	if failure != "" {
		switch failure {
		case "cancelled", "mirror_unavailable", "invalid_repository":
		default:
			failure = "git_read_failed"
		}
		state, attempts, retry = "failed", j.Attempts+1, now.Add(min(time.Minute*time.Duration(1<<min(j.Attempts, 10)), 6*time.Hour)).Unix()
		if failure == "cancelled" {
			state, attempts, retry = "pending", j.Attempts, 0
		}
	}
	_, err := s.db.ExecContext(ctx, `UPDATE commit_user_queue SET state=CASE WHEN generation<>? THEN 'pending' ELSE ? END,attempts=CASE WHEN generation<>? THEN 0 ELSE ? END,retry_at=CASE WHEN generation<>? THEN 0 ELSE ? END,error=? WHERE owner=? AND name=? AND state='running'`, j.Generation, state, j.Generation, attempts, j.Generation, retry, failure, j.Owner, j.Name)
	return err
}

type CommitUserIdentity struct{ Name, Email, Role, At string }
type CommitUserCommit struct {
	SHA, Subject string
	Identities   []CommitUserIdentity
}

func (s *Store) CommitUserIndexed(ctx context.Context, owner, name, sha string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM commit_user_commits WHERE owner=? AND name=? AND sha=?`, owner, name, sha).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) SaveCommitUserCommit(ctx context.Context, owner, name string, c CommitUserCommit) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, i := range c.Identities {
		if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO commit_user_evidence VALUES(?,?,?,?,?,?,?,'git','',?)`, owner, name, c.SHA, i.Role, i.Name, i.Email, i.At, c.Subject); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO commit_user_commits VALUES(?,?,?,?)`, owner, name, c.SHA, c.Subject); err != nil {
		return err
	}
	return tx.Commit()
}

type CommitUserPush struct {
	EventID, Login, At, Before, Head, Raw string
}

// CommitUserRoots supplements retained ref history with event-only tips.
func (s *Store) CommitUserRoots(ctx context.Context, owner, name, after string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT sha FROM commit_user_push_links WHERE owner=? AND name=? AND sha>? UNION SELECT before_sha FROM commit_user_pushes WHERE owner=? AND name=? AND before_sha>? ORDER BY 1 LIMIT 256`, owner, name, after, owner, name, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			return nil, err
		}
		out = append(out, sha)
	}
	return out, rows.Err()
}

func (s *Store) CommitUserPushes(ctx context.Context, owner, name, after string) ([]CommitUserPush, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT event_id,login,at,before_sha,head_sha,raw FROM commit_user_pushes WHERE owner=? AND name=? AND complete=0 AND event_id>? ORDER BY event_id LIMIT 64`, owner, name, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []CommitUserPush
	for rows.Next() {
		var p CommitUserPush
		if err := rows.Scan(&p.EventID, &p.Login, &p.At, &p.Before, &p.Head, &p.Raw); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Event evidence is never a fully indexed Git commit. All inserts are
// idempotent across feed scopes, interrupted range expansion, and restarts.
func (s *Store) SaveCommitUserPush(ctx context.Context, owner, name string, p CommitUserPush, commits []CommitUserCommit, complete bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, c := range commits {
		if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO commit_user_push_links VALUES(?,?,?,?,?,?)`, owner, name, p.EventID, p.Login, c.SHA, p.At); err != nil {
			return err
		}
		for _, i := range c.Identities {
			if _, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO commit_user_evidence VALUES(?,?,?,?,?,?,?,'event',?,?)`, owner, name, c.SHA, i.Role, i.Name, i.Email, p.At, p.EventID, c.Subject); err != nil {
				return err
			}
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE commit_user_pushes SET before_sha=?,head_sha=?,complete=? WHERE owner=? AND name=? AND event_id=?`, p.Before, p.Head, complete, owner, name, p.EventID); err != nil {
		return err
	}
	return tx.Commit()
}
