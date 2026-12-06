package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"githubarchive/internal/credentialrules"
	"githubarchive/internal/model"
)

// CredentialFinding contains raw archived credentials. Never write these to logs.
type CredentialFinding struct {
	Owner             string `json:"owner"`
	Name              string `json:"name"`
	SHA               string `json:"sha"`
	Path              string `json:"path"`
	Line              int    `json:"line"`
	Kind              string `json:"kind"`
	Value             string `json:"value"`
	Occurrences       int    `json:"occurrences,omitempty"`
	Suppressed        bool   `json:"suppressed,omitempty"`
	SuppressionReason string `json:"suppression_reason,omitempty"`
}

type CredentialQueueCounts struct {
	Pending   int `json:"pending"`
	Running   int `json:"running"`
	Failed    int `json:"failed"`
	Completed int `json:"completed"`
}

type CredentialPage struct {
	Items          []CredentialFinding   `json:"items"`
	Total          int                   `json:"total"`
	Queue          CredentialQueueCounts `json:"queue"`
	ScannedCommits int                   `json:"scanned_commits"`
	Suppressed     int                   `json:"suppressed"`
}

// CredentialJob is a generation-fenced claim. Only the single collector calls
// RecoverCredentialJobs, once, before starting its workers (never from Open).
type CredentialJob struct {
	Owner, Name string
	Generation  int64
	Attempts    int
}

func (s *Store) RecoverCredentialJobs(ctx context.Context) error {
	_, err := s.credentials.ExecContext(ctx, `UPDATE credential_queue SET state='pending',retry_at=0 WHERE state='running'`)
	return err
}

// EnqueueCredentials also permits configured archive-only repositories to scan.
func (s *Store) EnqueueCredentials(ctx context.Context, owner, name string) error {
	if !model.ValidSegment(owner) || !model.ValidSegment(name) {
		return errors.New("invalid credential repository")
	}
	// Registration is durable even if the scanner database is unavailable.
	if _, err := s.db.ExecContext(ctx, `INSERT INTO credential_outbox(owner,name) VALUES(?,?)
		ON CONFLICT(owner,name) DO UPDATE SET generation=generation+1`, owner, name); err != nil {
		return err
	}
	return s.syncCredentialOutbox(ctx)
}

func (s *Store) ClaimCredentials(ctx context.Context, now time.Time) (CredentialJob, bool, error) {
	var j CredentialJob
	if err := s.syncCredentialOutbox(ctx); err != nil {
		return j, false, err
	}
	err := s.credentials.QueryRowContext(ctx, `UPDATE credential_queue SET state='running'
		WHERE (owner,name) = (SELECT owner,name FROM credential_queue
			WHERE state IN ('pending','failed') AND retry_at<=?
			ORDER BY retry_at,owner,name LIMIT 1)
		RETURNING owner,name,generation,attempts`, now.Unix()).Scan(&j.Owner, &j.Name, &j.Generation, &j.Attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return j, false, nil
	}
	return j, err == nil, err
}

// FinishCredentials preserves any new generation queued while the job ran.
// failure is a fixed diagnostic code, never Git output or source content.
func (s *Store) FinishCredentials(ctx context.Context, j CredentialJob, failure string, now time.Time) error {
	state := "completed"
	attempts, retry := 0, int64(0)
	if failure != "" {
		switch failure {
		case "cancelled", "mirror_unavailable", "git_read_failed", "unsupported_or_oversized", "invalid_repository":
		default:
			failure = "git_read_failed"
		}
		state = "failed"
		attempts = j.Attempts + 1
		shift := min(j.Attempts, 10)
		delay := min(time.Minute*time.Duration(1<<shift), 6*time.Hour)
		retry = now.Add(delay).Unix()
		if failure == "cancelled" {
			state, attempts, retry = "pending", j.Attempts, 0
		}
	}
	_, err := s.credentials.ExecContext(ctx, `UPDATE credential_queue SET
		state=CASE WHEN generation<>? THEN 'pending' ELSE ? END,
		attempts=CASE WHEN generation<>? THEN 0 ELSE ? END,
		retry_at=CASE WHEN generation<>? THEN 0 ELSE ? END,error=?
		WHERE owner=? AND name=? AND state='running'`,
		j.Generation, state, j.Generation, attempts, j.Generation, retry, failure, j.Owner, j.Name)
	return err
}

func (s *Store) CredentialCommitScanned(ctx context.Context, owner, name, sha string) (bool, error) {
	var n int
	err := s.credentials.QueryRowContext(ctx, `SELECT 1 FROM credential_commits WHERE owner=? AND name=? AND sha=?`, owner, name, sha).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// SaveCredentialCommit atomically saves findings and, only for a complete read,
// the commit completion marker. Partial findings survive retries without dupes.
func (s *Store) SaveCredentialCommit(ctx context.Context, owner, name, sha string, findings []CredentialFinding, complete bool) error {
	tx, err := s.credentials.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, f := range findings {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO credential_findings(owner,name,sha,path,line,kind,value) VALUES(?,?,?,?,?,?,?)`,
			owner, name, sha, f.Path, f.Line, f.Kind, f.Value); err != nil {
			return err
		}
		if err := saveCredentialReview(ctx, tx, f.Kind, f.Path, f.Value); err != nil {
			return err
		}
	}
	if complete {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO credential_commits(owner,name,sha) VALUES(?,?,?)`, owner, name, sha); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// CredentialRoots visits saved ref tips in bounded pages, including tips which
// have not yet acquired a refs/keep pin. Empty absent tips are intentionally omitted.
func (s *Store) CredentialRoots(ctx context.Context, owner, name, after string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT old_sha AS sha FROM ref_changes
		WHERE owner=? COLLATE NOCASE AND name=? COLLATE NOCASE AND old_sha<>'' AND old_sha>?
		UNION SELECT new_sha AS sha FROM ref_changes
		WHERE owner=? COLLATE NOCASE AND name=? COLLATE NOCASE AND new_sha<>'' AND new_sha>?
		ORDER BY sha LIMIT 256`, owner, name, after, owner, name, after)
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

func (s *Store) ListCredentials(owner, name, search string, limit, offset int) (CredentialPage, error) {
	return QueryCredentials(s.credentials, owner, name, search, limit, offset)
}

// QueryCredentials shares the list contract with the panel's credential
// handle. Reviews are refreshed incrementally, including findings inserted by
// an older collector. No archived row or scanned-commit marker is rewritten.
func QueryCredentials(db *sql.DB, owner, name, search string, limit, offset int) (CredentialPage, error) {
	return QueryCredentialFindings(context.Background(), db, owner, name, search, limit, offset, false, false)
}

// QueryCredentialFindings optionally collapses an identical finding at the same
// location across commits. Filtering and review decisions precede pagination;
// raw per-commit callers keep the original contract through QueryCredentials.
func QueryCredentialFindings(ctx context.Context, db *sql.DB, owner, name, search string, limit, offset int, grouped, includeSuppressed bool) (CredentialPage, error) {
	p := CredentialPage{Items: []CredentialFinding{}}
	if err := ReviewCredentials(ctx, db); err != nil {
		return p, err
	}
	limit = min(max(limit, 1), 200)
	offset = max(offset, 0)
	where := ` WHERE (?='' OR owner=? COLLATE NOCASE) AND (?='' OR name=? COLLATE NOCASE)`
	args := []any{owner, owner, name, name}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return p, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT state,count(*) FROM credential_queue`+where+` GROUP BY state`, args...)
	if err != nil {
		return p, err
	}
	for rows.Next() {
		var state string
		var n int
		if err = rows.Scan(&state, &n); err != nil {
			break
		}
		switch state {
		case "pending":
			p.Queue.Pending = n
		case "running":
			p.Queue.Running = n
		case "failed":
			p.Queue.Failed = n
		case "completed":
			p.Queue.Completed = n
		}
	}
	readErr := rows.Err()
	rows.Close()
	if err != nil {
		return p, err
	}
	if readErr != nil {
		return p, readErr
	}
	if err = tx.QueryRow(`SELECT count(*) FROM credential_commits`+where, args...).Scan(&p.ScannedCommits); err != nil {
		return p, err
	}
	where = ` WHERE (?='' OR f.owner=? COLLATE NOCASE) AND (?='' OR f.name=? COLLATE NOCASE)
		AND (?='' OR instr(lower(f.owner||'/'||f.name||' '||f.sha||' '||f.path||' '||f.kind||' '||f.value),?)>0)`
	search = strings.ToLower(search)
	args = []any{credentialrules.Version, owner, owner, name, name, search, search}
	from := ` FROM credential_findings f LEFT JOIN credential_reviews r
		ON r.kind=f.kind AND r.path=f.path AND r.value=f.value AND r.version=?`
	if err = tx.QueryRow(`SELECT count(*)`+from+where+` AND COALESCE(r.accepted,0)=0`, args...).Scan(&p.Suppressed); err != nil {
		return p, err
	}
	if !includeSuppressed {
		where += ` AND r.accepted=1`
	}
	selectSQL := `SELECT f.owner,f.name,f.sha,f.path,f.line,f.kind,f.value,1 AS occurrences,
		COALESCE(r.accepted,0)=0 AS suppressed,COALESCE(r.reason,'awaiting_review') AS suppression_reason` + from + where
	if grouped {
		selectSQL = `SELECT f.owner,f.name,min(f.sha) AS sha,f.path,f.line,f.kind,f.value,
			count(DISTINCT f.sha) AS occurrences,COALESCE(r.accepted,0)=0 AS suppressed,COALESCE(r.reason,'awaiting_review') AS suppression_reason` +
			from + where + ` GROUP BY f.owner,f.name,f.path,f.line,f.kind,f.value`
	}
	if err = tx.QueryRow(`SELECT count(*) FROM (`+selectSQL+`)`, args...).Scan(&p.Total); err != nil {
		return p, err
	}
	rows, err = tx.Query(`SELECT * FROM (`+selectSQL+`)
		ORDER BY owner COLLATE NOCASE,name COLLATE NOCASE,sha,path,line,kind,value LIMIT ? OFFSET ?`, append(args, limit, offset)...)
	if err != nil {
		return p, err
	}
	for rows.Next() {
		var f CredentialFinding
		if err = rows.Scan(&f.Owner, &f.Name, &f.SHA, &f.Path, &f.Line, &f.Kind, &f.Value, &f.Occurrences, &f.Suppressed, &f.SuppressionReason); err != nil {
			break
		}
		p.Items = append(p.Items, f)
	}
	readErr = rows.Err()
	rows.Close()
	if err != nil {
		return p, err
	}
	if readErr != nil {
		return p, fmt.Errorf("credential query failed: %w", readErr)
	}
	return p, tx.Commit()
}
