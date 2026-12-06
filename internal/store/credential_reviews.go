package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"githubarchive/internal/credentialrules"
	"modernc.org/sqlite"
)

type CredentialReviewStats struct {
	Total      int `json:"total"`
	Accepted   int `json:"accepted"`
	Suppressed int `json:"suppressed"`
}

func saveCredentialReview(ctx context.Context, tx *sql.Tx, kind, path, value string) error {
	accepted, reason := evaluateCredentialCandidate(kind, path, value)
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO credential_reviews(kind,path,value,version,accepted,reason) VALUES(?,?,?,?,?,?)`,
		kind, path, value, credentialrules.Version, accepted, reason)
	return err
}

func evaluateCredentialCandidate(kind, path, value string) (bool, string) {
	// Provider engines own their validation and allowlists. Legacy assignment
	// heuristics must not overrule their accepted findings, including archived
	// Gitleaks rows from before the Betterleaks migration.
	if strings.HasPrefix(kind, "gitleaks:") || strings.HasPrefix(kind, "betterleaks:") {
		return true, ""
	}
	return credentialrules.Evaluate(kind, path, value)
}

// ReviewCredentials annotates old findings using the current rules without
// changing their raw values, archive rows, queue, or scanned-commit markers.
// A durable watermark makes repeated calls incremental and interruption safe.
func ReviewCredentials(ctx context.Context, db *sql.DB) error {
	var after, through int64
	if err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT last_rowid FROM credential_review_progress WHERE version=?),0),
		COALESCE((SELECT max(rowid) FROM credential_findings),0)`, credentialrules.Version).Scan(&after, &through); err != nil {
		return err
	}
	type candidate struct {
		id                int64
		kind, path, value string
		reviewed          bool
	}
	for after < through {
		rows, err := db.QueryContext(ctx, `SELECT f.rowid,f.kind,f.path,f.value,r.version IS NOT NULL
			FROM credential_findings f LEFT JOIN credential_reviews r
			ON r.kind=f.kind AND r.path=f.path AND r.value=f.value AND r.version=?
			WHERE f.rowid>? AND f.rowid<=? ORDER BY f.rowid LIMIT 64`, credentialrules.Version, after, through)
		if err != nil {
			return err
		}
		var page []candidate
		for rows.Next() {
			var c candidate
			if err = rows.Scan(&c.id, &c.kind, &c.path, &c.value, &c.reviewed); err != nil {
				break
			}
			page = append(page, c)
		}
		readErr := rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		if readErr != nil {
			return readErr
		}
		if len(page) == 0 {
			break
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		for _, c := range page {
			if !c.reviewed {
				if err = saveCredentialReview(ctx, tx, c.kind, c.path, c.value); err != nil {
					break
				}
			}
		}
		last := page[len(page)-1].id
		if err == nil {
			_, err = tx.ExecContext(ctx, `INSERT INTO credential_review_progress(version,last_rowid) VALUES(?,?)
				ON CONFLICT(version) DO UPDATE SET last_rowid=max(last_rowid,excluded.last_rowid)`, credentialrules.Version, last)
		}
		if err != nil {
			tx.Rollback()
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		after = last
	}
	return nil
}

// ReviewCredentialFile is an explicit maintenance entry point for an existing
// credentials.sqlite or a legacy archive outside the configured data root.
// It emits counts only. Dry runs use a read-only handle and change nothing.
func ReviewCredentialFile(ctx context.Context, filename string, dryRun bool) (CredentialReviewStats, error) {
	var stats CredentialReviewStats
	info, err := os.Stat(filename)
	if err != nil || !info.Mode().IsRegular() {
		return stats, errors.New("an existing SQLite file containing credential findings is required")
	}
	filename, err = filepath.Abs(filename)
	if err != nil {
		return stats, err
	}
	sqlite.StrictPragmas(true)
	db, err := sql.Open("sqlite", filename)
	if err != nil {
		return stats, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `PRAGMA busy_timeout=5000`); err != nil {
		return stats, err
	}
	if dryRun {
		if _, err := db.ExecContext(ctx, `PRAGMA query_only=ON`); err != nil {
			return stats, err
		}
		return credentialFileReviewStats(ctx, db)
	}
	var exists int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name='credential_findings'`).Scan(&exists); err != nil || exists != 1 {
		return stats, errors.New("database does not contain credential findings")
	}
	if err := applyCredentialReviewSchema(db); err != nil {
		return stats, err
	}
	if err := ReviewCredentials(ctx, db); err != nil {
		return stats, err
	}
	return credentialFileReviewStats(ctx, db)
}

func credentialFileReviewStats(ctx context.Context, db *sql.DB) (CredentialReviewStats, error) {
	var stats CredentialReviewStats
	var epochTables int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table'
		AND name IN ('credential_finding_epochs','credential_scanner_state')`).Scan(&epochTables); err != nil {
		return stats, err
	}
	query := `SELECT f.kind,f.path,f.value,1 FROM credential_findings f`
	if epochTables == 2 {
		query = `SELECT f.kind,f.path,f.value,COALESCE(e.epoch,0)=s.epoch FROM credential_findings f
			LEFT JOIN credential_finding_epochs e ON e.finding_id=f.rowid CROSS JOIN credential_scanner_state s`
	}
	rows, err := db.QueryContext(ctx, query)
	if err != nil {
		return stats, err
	}
	defer rows.Close()
	for rows.Next() {
		var kind, path, value string
		var active bool
		if err := rows.Scan(&kind, &path, &value, &active); err != nil {
			return stats, err
		}
		stats.Total++
		if accepted, _ := evaluateCredentialCandidate(kind, path, value); active && accepted {
			stats.Accepted++
		} else {
			stats.Suppressed++
		}
	}
	return stats, rows.Err()
}
