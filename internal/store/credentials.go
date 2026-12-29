package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"githubarchive/internal/credentialrules"
	"githubarchive/internal/model"
)

// CredentialFinding contains raw archived credentials. Never write these to logs.
type CredentialFinding struct {
	Owner               string `json:"owner"`
	Name                string `json:"name"`
	SHA                 string `json:"sha"`
	Path                string `json:"path"`
	Line                int    `json:"line"`
	Kind                string `json:"kind"`
	Value               string `json:"value"`
	SourceLine          string `json:"source_line,omitempty"`
	SourceLineAvailable bool   `json:"source_line_available,omitempty"`
	SourceLineTruncated bool   `json:"source_line_truncated,omitempty"`
	Occurrences         int    `json:"occurrences,omitempty"`
	Suppressed          bool   `json:"suppressed,omitempty"`
	SuppressionReason   string `json:"suppression_reason,omitempty"`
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
	Engine         string                `json:"engine,omitempty"`
	RescanEpoch    int64                 `json:"rescan_epoch"`
	RescanPending  bool                  `json:"rescan_pending"`
}

// CredentialJob is an epoch- and generation-fenced claim. Only the collector calls
// RecoverCredentialJobs, once, before starting its workers (never from Open).
type CredentialJob struct {
	Owner, Name string
	Generation  int64
	Epoch       int64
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
	if err := s.syncCredentialRescan(ctx); err != nil {
		return j, false, err
	}
	if err := s.syncCredentialOutbox(ctx); err != nil {
		return j, false, err
	}
	err := s.credentials.QueryRowContext(ctx, `UPDATE credential_queue SET state='running'
		WHERE (owner,name) = (SELECT owner,name FROM credential_queue
			WHERE state IN ('pending','failed') AND retry_at<=?
			ORDER BY retry_at,owner,name LIMIT 1)
		RETURNING owner,name,generation,attempts,(SELECT epoch FROM credential_scanner_state WHERE id=1)`, now.Unix()).Scan(&j.Owner, &j.Name, &j.Generation, &j.Attempts, &j.Epoch)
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
		case "cancelled", "mirror_unavailable", "git_read_failed", "unsupported_or_oversized", "invalid_repository",
			"gitleaks_unavailable", "gitleaks_failed", "gitleaks_report_invalid",
			"gitleaks_scan_failed", "gitleaks_invalid_report", "gitleaks_report_too_large",
			"gitleaks_incompatible", "gitleaks_setup_failed", "gitleaks_timeout",
			"betterleaks_unavailable", "betterleaks_incompatible", "betterleaks_setup_failed",
			"betterleaks_scan_failed", "betterleaks_invalid_report", "betterleaks_report_too_large", "betterleaks_timeout":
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
	tx, err := s.credentials.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := credentialEpochLock(ctx, tx, &j.Epoch); err != nil {
		if errors.Is(err, ErrCredentialScanSuperseded) {
			return nil
		}
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE credential_queue SET
		state=CASE WHEN generation<>? THEN 'pending' ELSE ? END,
		attempts=CASE WHEN generation<>? THEN 0 ELSE ? END,
		retry_at=CASE WHEN generation<>? THEN 0 ELSE ? END,error=?
		WHERE owner=? AND name=? AND state='running'`,
		j.Generation, state, j.Generation, attempts, j.Generation, retry, failure, j.Owner, j.Name)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE credential_scanner_state SET rescan_pending=0
		WHERE id=1 AND NOT EXISTS(SELECT 1 FROM credential_queue WHERE state<>'completed')`); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) CredentialCommitScanned(ctx context.Context, owner, name, sha string) (bool, error) {
	var n int
	err := s.credentials.QueryRowContext(ctx, `SELECT 1 FROM credential_commits c
		LEFT JOIN credential_commit_epochs e ON e.commit_id=c.rowid
		WHERE owner=? AND name=? AND sha=?
		AND COALESCE(e.epoch,0)=(SELECT epoch FROM credential_scanner_state WHERE id=1)`, owner, name, sha).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// SaveCredentialCommit atomically saves findings and, only for a complete read,
// the commit completion marker. Partial findings survive retries without dupes.
// This compatibility helper has no worker fence; collectors use SaveCredentialJobCommit.
func (s *Store) SaveCredentialCommit(ctx context.Context, owner, name, sha string, findings []CredentialFinding, complete bool) error {
	return s.saveCredentialCommit(ctx, owner, name, sha, findings, complete, nil)
}

// SaveCredentialJobCommit fences results and completion markers against rescans.
// Generation changes from new archive events do not invalidate useful results.
func (s *Store) SaveCredentialJobCommit(ctx context.Context, j CredentialJob, sha string, findings []CredentialFinding, complete bool) error {
	return s.saveCredentialCommit(ctx, j.Owner, j.Name, sha, findings, complete, &j.Epoch)
}

func (s *Store) CredentialJobCommitScanned(ctx context.Context, j CredentialJob, sha string) (bool, error) {
	var epoch int64
	var scanned bool
	err := s.credentials.QueryRowContext(ctx, `SELECT epoch,EXISTS(
		SELECT 1 FROM credential_commits c LEFT JOIN credential_commit_epochs e ON e.commit_id=c.rowid
		WHERE c.owner=? AND c.name=? AND c.sha=? AND COALESCE(e.epoch,0)=s.epoch)
		FROM credential_scanner_state s WHERE id=1`, j.Owner, j.Name, sha).Scan(&epoch, &scanned)
	if err != nil {
		return false, err
	}
	if epoch != j.Epoch {
		return false, ErrCredentialScanSuperseded
	}
	return scanned, nil
}

func (s *Store) saveCredentialCommit(ctx context.Context, owner, name, sha string, findings []CredentialFinding, complete bool, expected *int64) error {
	tx, err := s.credentials.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	epoch, err := credentialEpochLock(ctx, tx, expected)
	if err != nil {
		return err
	}
	for _, f := range findings {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO credential_findings(owner,name,sha,path,line,kind,value) VALUES(?,?,?,?,?,?,?)`,
			owner, name, sha, f.Path, f.Line, f.Kind, f.Value); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO credential_finding_epochs(finding_id,epoch)
			SELECT rowid,? FROM credential_findings WHERE owner=? AND name=? AND sha=? AND path=? AND line=? AND kind=? AND value=?
			ON CONFLICT(finding_id) DO UPDATE SET epoch=excluded.epoch`,
			epoch, owner, name, sha, f.Path, f.Line, f.Kind, f.Value); err != nil {
			return err
		}
		if f.SourceLineAvailable {
			sourceLine, truncated := boundedCredentialSourceLine(f.SourceLine, f.SourceLineTruncated)
			if _, err := tx.ExecContext(ctx, `INSERT INTO credential_finding_context(finding_id,source_line,truncated)
				SELECT rowid,?,? FROM credential_findings WHERE owner=? AND name=? AND sha=? AND path=? AND line=? AND kind=? AND value=?
				ON CONFLICT(finding_id) DO UPDATE SET source_line=excluded.source_line,truncated=excluded.truncated`,
				sourceLine, truncated, owner, name, sha, f.Path, f.Line, f.Kind, f.Value); err != nil {
				return err
			}
		}
		if err := saveCredentialReview(ctx, tx, f.Kind, f.Path, f.Value); err != nil {
			return err
		}
	}
	if complete {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO credential_commits(owner,name,sha) VALUES(?,?,?)`, owner, name, sha); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO credential_commit_epochs(commit_id,epoch)
			SELECT rowid,? FROM credential_commits WHERE owner=? AND name=? AND sha=?
			ON CONFLICT(commit_id) DO UPDATE SET epoch=excluded.epoch`, epoch, owner, name, sha); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Bound before sanitizing so even untrusted callers cannot cause an unbounded
// allocation. Invalid UTF-8 is replaced, matching JSON's text representation.
// Oversized context remains explicitly partial; raw credential values are intact.
func boundedCredentialSourceLine(line string, truncated bool) (string, bool) {
	const maxSourceLine = 64 << 10
	if len(line) > maxSourceLine {
		end := maxSourceLine
		for end > 0 && !utf8.RuneStart(line[end]) {
			end--
		}
		line, truncated = line[:end], true
	}
	line = strings.ToValidUTF8(line, "\uFFFD")
	if len(line) > maxSourceLine {
		end := maxSourceLine
		for end > 0 && !utf8.RuneStart(line[end]) {
			end--
		}
		line, truncated = line[:end], true
	}
	return line, truncated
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

// CurrentScanCount includes only commits completed in the active epoch.
const CurrentScanCount = `SELECT COALESCE((SELECT commits FROM credential_scan_totals WHERE epoch=(SELECT epoch FROM credential_scanner_state WHERE id=1)),0)`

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
	where := " WHERE 1"
	var args []any
	if owner != "" {
		where += " AND owner=?"
		args = append(args, owner)
	}
	if name != "" {
		where += " AND name=?"
		args = append(args, name)
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return p, err
	}
	defer tx.Rollback()
	if err := tx.QueryRowContext(ctx, `SELECT engine,epoch,rescan_pending FROM credential_scanner_state WHERE id=1`).
		Scan(&p.Engine, &p.RescanEpoch, &p.RescanPending); err != nil {
		return p, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT state,count(*) FROM credential_queue`+where+` GROUP BY state`, args...)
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
	countQuery := CurrentScanCount
	if len(args) > 0 {
		countQuery = `SELECT count(*) FROM credential_commits c
		LEFT JOIN credential_commit_epochs e ON e.commit_id=c.rowid` + where +
			` AND COALESCE(e.epoch,0)=(SELECT epoch FROM credential_scanner_state WHERE id=1)`
	}
	if err = tx.QueryRowContext(ctx, countQuery, args...).Scan(&p.ScannedCommits); err != nil {
		return p, err
	}
	where = " WHERE 1"
	args = []any{credentialrules.Version}
	if owner != "" {
		where += " AND f.owner=?"
		args = append(args, owner)
	}
	if name != "" {
		where += " AND f.name=?"
		args = append(args, name)
	}
	if search != "" {
		where += ` AND instr(lower(f.owner||'/'||f.name||' '||f.sha||' '||f.path||' '||f.kind||' '||f.value),?)>0`
		args = append(args, strings.ToLower(search))
	}
	from := ` FROM credential_findings f LEFT JOIN credential_reviews r
		ON r.kind=f.kind AND r.path=f.path AND r.value=f.value AND r.version=?
		LEFT JOIN credential_finding_epochs e ON e.finding_id=f.rowid
		CROSS JOIN credential_scanner_state scanner`
	active := `COALESCE(e.epoch,0)=scanner.epoch`
	provider := `(substr(f.kind,1,9)='gitleaks:' OR substr(f.kind,1,12)='betterleaks:')`
	accepted := `(` + active + ` AND (` + provider + ` OR r.accepted=1))`
	reason := `CASE WHEN NOT (` + active + `) THEN 'superseded_scan'
		WHEN ` + provider + ` THEN '' ELSE COALESCE(r.reason,'awaiting_review') END`
	if err = tx.QueryRowContext(ctx, `SELECT count(*)`+from+where+` AND NOT COALESCE(`+accepted+`,0)`, args...).Scan(&p.Suppressed); err != nil {
		return p, err
	}
	if !includeSuppressed {
		where += ` AND ` + accepted
	}
	selectSQL := `SELECT f.owner,f.name,f.sha,f.path,f.line,f.kind,f.value,1 AS occurrences,
		NOT COALESCE(` + accepted + `,0) AS suppressed,` + reason + ` AS suppression_reason` + from + where
	if grouped {
		selectSQL = `SELECT f.owner,f.name,min(f.sha) AS sha,f.path,f.line,f.kind,f.value,
			count(DISTINCT f.sha) AS occurrences,NOT COALESCE(` + accepted + `,0) AS suppressed,` + reason + ` AS suppression_reason` +
			from + where + ` GROUP BY f.owner,f.name,f.path,f.line,f.kind,f.value,suppressed,suppression_reason`
	}
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM (`+selectSQL+`)`, args...).Scan(&p.Total); err != nil {
		return p, err
	}
	// Join context only after selecting the representative SHA and paging.
	// A grouped location may have different source text in every commit, or
	// context only in a different commit than the returned sample.
	rows, err = tx.QueryContext(ctx, `SELECT sample.*,COALESCE(context.source_line,''),
		context.finding_id IS NOT NULL,COALESCE(context.truncated,0)
		FROM (SELECT * FROM (`+selectSQL+`)
			ORDER BY owner COLLATE NOCASE,name COLLATE NOCASE,sha,path,line,kind,value LIMIT ? OFFSET ?) sample
		JOIN credential_findings exact ON exact.owner=sample.owner AND exact.name=sample.name
			AND exact.sha=sample.sha AND exact.path=sample.path AND exact.line=sample.line
			AND exact.kind=sample.kind AND exact.value=sample.value
		LEFT JOIN credential_finding_context context ON context.finding_id=exact.rowid
		ORDER BY sample.owner COLLATE NOCASE,sample.name COLLATE NOCASE,sample.sha,sample.path,sample.line,sample.kind,sample.value`, append(args, limit, offset)...)
	if err != nil {
		return p, err
	}
	for rows.Next() {
		var f CredentialFinding
		if err = rows.Scan(&f.Owner, &f.Name, &f.SHA, &f.Path, &f.Line, &f.Kind, &f.Value, &f.Occurrences, &f.Suppressed, &f.SuppressionReason,
			&f.SourceLine, &f.SourceLineAvailable, &f.SourceLineTruncated); err != nil {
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
