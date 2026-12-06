package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// ErrCredentialScanSuperseded means a rescan invalidated this worker's claim.
var ErrCredentialScanSuperseded = errors.New("credential scan superseded")

type CredentialRescanResult struct {
	Epoch        int64 `json:"epoch"`
	Repositories int   `json:"repositories"`
}

func (s *Store) RequestCredentialRescan(ctx context.Context) (CredentialRescanResult, error) {
	return RequestCredentialRescan(ctx, s.db, s.credentials)
}

// RequestCredentialRescan first records durable intent in the archive. Failure
// to reach the sidecar leaves that intent pending for ClaimCredentials to replay.
// Neither database transaction spans a write to the other database.
func RequestCredentialRescan(ctx context.Context, archiveDB, credentialDB *sql.DB) (CredentialRescanResult, error) {
	var request int64
	err := archiveDB.QueryRowContext(ctx, `UPDATE credential_rescan_requests
		SET requested=CASE WHEN requested=dispatched THEN requested+1 ELSE requested END
		WHERE id=1 RETURNING requested`).Scan(&request)
	if err != nil {
		return CredentialRescanResult{}, err
	}
	return deliverCredentialRescan(ctx, archiveDB, credentialDB, request, "")
}

// PrepareCredentialScanner is collector-only, before starting workers. The
// caller supplies a fixed application policy identifier, not runtime input.
// A policy change forces a new epoch even when a previous rescan is unfinished.
// This marks requested policy, not successful installation or completed scans.
func (s *Store) PrepareCredentialScanner(ctx context.Context, engine string) error {
	if !validCredentialEngine(engine) {
		return errors.New("invalid credential scanner policy")
	}
	var current string
	if err := s.credentials.QueryRowContext(ctx, `SELECT engine FROM credential_scanner_state WHERE id=1`).Scan(&current); err != nil {
		return err
	}
	if current == engine {
		return s.syncCredentialRescan(ctx)
	}
	var request int64
	if err := s.db.QueryRowContext(ctx, `UPDATE credential_rescan_requests
		SET requested=CASE WHEN requested=dispatched THEN requested+1 ELSE requested END
		WHERE id=1 RETURNING requested`).Scan(&request); err != nil {
		return err
	}
	_, err := deliverCredentialRescan(ctx, s.db, s.credentials, request, engine)
	return err
}

func validCredentialEngine(engine string) bool {
	if len(engine) > 160 || !(engine == "gitleaks" || strings.HasPrefix(engine, "gitleaks:") ||
		engine == "betterleaks" || strings.HasPrefix(engine, "betterleaks:")) {
		return false
	}
	for _, c := range engine {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune(":._-", c)) {
			return false
		}
	}
	return true
}

func (s *Store) syncCredentialRescan(ctx context.Context) error {
	var requested, dispatched int64
	if err := s.db.QueryRowContext(ctx, `SELECT requested,dispatched FROM credential_rescan_requests WHERE id=1`).Scan(&requested, &dispatched); err != nil {
		return err
	}
	if requested <= dispatched {
		return nil
	}
	_, err := deliverCredentialRescan(ctx, s.db, s.credentials, requested, "")
	return err
}

func deliverCredentialRescan(ctx context.Context, archiveDB, credentialDB *sql.DB, request int64, engine string) (CredentialRescanResult, error) {
	var result CredentialRescanResult
	// Release the archive connection before waiting for a sidecar write lock.
	rows, err := archiveDB.QueryContext(ctx, `SELECT owner,name FROM credential_outbox
		UNION SELECT repo_owner,repo_name FROM activity_events WHERE repo_owner<>'' AND repo_name<>''
		UNION SELECT owner,name FROM ref_changes
		UNION SELECT owner,name FROM discovered_repositories`)
	if err != nil {
		return result, err
	}
	type repository struct{ owner, name string }
	var repositories []repository
	for rows.Next() {
		var r repository
		if err = rows.Scan(&r.owner, &r.name); err != nil {
			break
		}
		repositories = append(repositories, r)
	}
	readErr := rows.Err()
	rows.Close()
	if err != nil {
		return result, err
	}
	if readErr != nil {
		return result, readErr
	}
	tx, err := credentialDB.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	// First statement takes the write lock, fencing concurrent saves/requests.
	var last int64
	var pending bool
	var current string
	if err := tx.QueryRowContext(ctx, `UPDATE credential_scanner_state SET epoch=epoch WHERE id=1
		RETURNING epoch,last_request,rescan_pending,engine`).Scan(&result.Epoch, &last, &pending, &current); err != nil {
		return result, err
	}
	if request > last || engine != "" && engine != current {
		if pending {
			// A permanently missing object or unavailable scanner must not
			// prevent a later explicit request from rechecking completed work.
			// Coalesce only while a full pass has queued/running work.
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM credential_queue
				WHERE state IN ('pending','running'))`).Scan(&pending); err != nil {
				return result, err
			}
		}
		// Coalescing must still include repositories discovered since the
		// first click, without restarting already running/completed work.
		for _, r := range repositories {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO credential_queue(owner,name) VALUES(?,?)`, r.owner, r.name); err != nil {
				return result, err
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO credential_queue(owner,name)
			SELECT owner,name FROM credential_findings UNION SELECT owner,name FROM credential_commits`); err != nil {
			return result, err
		}
		if !pending || engine != "" && engine != current {
			result.Epoch++
			if _, err := tx.ExecContext(ctx, `UPDATE credential_queue SET state='pending',attempts=0,retry_at=0,error=''`); err != nil {
				return result, err
			}
		} else {
			// Clicking after fixing an executable/object also expedites failed
			// repositories instead of retaining a potentially hours-long backoff.
			if _, err := tx.ExecContext(ctx, `UPDATE credential_queue SET state='pending',
				attempts=0,retry_at=0,error='' WHERE state='failed'`); err != nil {
				return result, err
			}
		}
		if engine == "" {
			engine = current
		}
		if _, err := tx.ExecContext(ctx, `UPDATE credential_scanner_state SET epoch=?,engine=?,
			last_request=max(last_request,?),rescan_pending=EXISTS(SELECT 1 FROM credential_queue WHERE state<>'completed')
			WHERE id=1`, result.Epoch, engine, request); err != nil {
			return result, err
		}
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM credential_queue`).Scan(&result.Repositories); err != nil {
		return result, err
	}
	if err := tx.Commit(); err != nil {
		return result, err
	}
	// A crash or failure here is harmless: last_request in the sidecar makes
	// retry idempotent even if workers completed the entire rescan meanwhile.
	_, err = archiveDB.ExecContext(ctx, `UPDATE credential_rescan_requests SET dispatched=max(dispatched,?) WHERE id=1`, request)
	return result, err
}

func credentialEpochLock(ctx context.Context, tx *sql.Tx, expected *int64) (int64, error) {
	var epoch int64
	query := `UPDATE credential_scanner_state SET epoch=epoch WHERE id=1`
	var args []any
	if expected != nil {
		query += ` AND epoch=?`
		args = append(args, *expected)
	}
	err := tx.QueryRowContext(ctx, query+` RETURNING epoch`, args...).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrCredentialScanSuperseded
	}
	return epoch, err
}
