package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// OpenCredentialDB opens the scanner sidecar without recovering running jobs or
// touching the event archive. Call Open first when upgrading a legacy archive.
func OpenCredentialDB(root string) (*sql.DB, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	db, err := openDatabase(filepath.Join(root, "credentials.sqlite"))
	if err != nil {
		return nil, err
	}
	if err := applyCredentialSchema(db); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// Initialization holds archive first, sidecar second. The ordinary outbox pump
// holds no archive lock while writing the sidecar, and releases the sidecar
// before acknowledging archive generations. There is no locking cycle.
// These are deliberately NOT attached-database transactions: WAL cannot make
// such transactions crash-atomic.
func (s *Store) withCredentialArchive(ctx context.Context, fn func(*sql.Conn) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	defer conn.ExecContext(context.Background(), `ROLLBACK`)
	if err := fn(conn); err != nil {
		return err
	}
	_, err = conn.ExecContext(ctx, `COMMIT`)
	return err
}

type legacyCredentialTable struct {
	name, columns, key string
}

var legacyCredentialTables = []legacyCredentialTable{
	{"credential_findings", "owner,name,sha,path,line,kind,value", "owner,name,sha,path,line,kind,value"},
	{"credential_commits", "owner,name,sha", "owner,name,sha"},
	{"credential_queue", "owner,name,generation,state,attempts,retry_at,error", "owner,name"},
	{"credential_reviews", "kind,path,value,version,accepted,reason", "kind,path,value,version"},
	{"credential_migrations", "version", "version"},
}

func legacyTables(ctx context.Context, conn *sql.Conn) ([]legacyCredentialTable, error) {
	var out []legacyCredentialTable
	for _, table := range legacyCredentialTables {
		var exists int
		if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, table.name).Scan(&exists); err != nil {
			return nil, err
		}
		if exists != 0 {
			out = append(out, table)
		}
	}
	return out, nil
}

// walkLegacy streams rows while the main BEGIN IMMEDIATE freezes the source.
// Table/column names come exclusively from the constants above.
func walkLegacy(ctx context.Context, conn *sql.Conn, table legacyCredentialTable, visit func([]any) error) error {
	rows, err := conn.QueryContext(ctx, `SELECT `+table.columns+` FROM `+table.name)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		values := make([]any, len(strings.Split(table.columns, ",")))
		pointers := make([]any, len(values))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := rows.Scan(pointers...); err != nil {
			return err
		}
		if err := visit(values); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *Store) initializeCredentials() error {
	ctx := context.Background()
	return s.withCredentialArchive(ctx, func(conn *sql.Conn) error {
		tables, err := legacyTables(ctx, conn)
		if err != nil {
			return err
		}
		// Keep queue-only/configured repositories in the permanent registry too.
		for _, table := range tables {
			switch table.name {
			case "credential_queue", "credential_findings", "credential_commits":
				if _, err := conn.ExecContext(ctx, `INSERT OR IGNORE INTO credential_outbox(owner,name) SELECT owner,name FROM `+table.name); err != nil {
					return err
				}
			}
		}
		tx, err := s.credentials.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		for _, table := range tables {
			err := walkLegacy(ctx, conn, table, func(values []any) error {
				marks := strings.TrimSuffix(strings.Repeat("?,", len(values)), ",")
				query := `INSERT OR IGNORE INTO ` + table.name + `(` + table.columns + `) VALUES(` + marks + `)`
				if table.name == "credential_queue" {
					query = `INSERT INTO credential_queue(` + table.columns + `) VALUES(` + marks + `)
						ON CONFLICT(owner,name) DO UPDATE SET generation=excluded.generation,
						state=CASE WHEN credential_queue.state='running' THEN 'running' ELSE 'pending' END,
						retry_at=0 WHERE excluded.generation>credential_queue.generation`
				}
				_, err := tx.ExecContext(ctx, query, values...)
				return err
			})
			if err != nil {
				return err
			}
		}
		if len(tables) != 0 {
			// Old finding rowids are not the destination rowids. Derived decisions
			// are preserved, but never import the old review watermark.
			if _, err := tx.ExecContext(ctx, `DELETE FROM credential_review_progress`); err != nil {
				return err
			}
		}
		var bootstrapped int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM credential_storage_migrations WHERE name='archive_bootstrap_v1'`).Scan(&bootstrapped); err != nil {
			return err
		}
		if bootstrapped == 0 {
			// Replay the permanent registry even when main's outbox was already
			// acknowledged. Deleting only the sidecar therefore backfills history.
			if err := dispatchCredentialRows(ctx, conn, tx); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO credential_storage_migrations(name) VALUES('archive_bootstrap_v1')`); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		// Verify the committed destination before removing ANY legacy data.
		for _, table := range tables {
			err := walkLegacy(ctx, conn, table, func(values []any) error {
				keys := strings.Split(table.key, ",")
				args := values[:len(keys)]
				where := strings.Join(keys, "=? AND ") + "=?"
				if table.name == "credential_queue" {
					where += " AND generation>=?"
					args = append(append([]any{}, args...), values[2])
				}
				var exists int
				err := s.credentials.QueryRowContext(ctx, `SELECT 1 FROM `+table.name+` WHERE `+where, args...).Scan(&exists)
				if err != nil {
					return errors.New("credential migration verification failed")
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		if bootstrapped == 0 {
			if _, err := conn.ExecContext(ctx, `UPDATE credential_outbox SET dispatched_generation=generation`); err != nil {
				return err
			}
		}
		for _, table := range tables {
			if _, err := conn.ExecContext(ctx, `DROP TABLE `+table.name); err != nil {
				return err
			}
		}
		_, err = conn.ExecContext(ctx, `DROP TABLE IF EXISTS credential_review_progress`)
		return err
	})
}

const enqueueCredentialSQL = `INSERT INTO credential_queue(owner,name) VALUES(?,?)
	ON CONFLICT(owner,name) DO UPDATE SET generation=generation+1,
	state=CASE WHEN state='running' THEN state ELSE 'pending' END,retry_at=0`

// dispatchCredentialRows commits queue changes and replay watermarks together.
// A replay after a crash between destination commit and archive ack is a no-op.
func dispatchCredentialRows(ctx context.Context, conn *sql.Conn, tx *sql.Tx) error {
	rows, err := conn.QueryContext(ctx, `SELECT owner,name,generation FROM credential_outbox`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var owner, name string
		var generation int64
		if err := rows.Scan(&owner, &name, &generation); err != nil {
			return err
		}
		if err := dispatchCredentialGeneration(ctx, tx, owner, name, generation); err != nil {
			return err
		}
	}
	return rows.Err()
}

func dispatchCredentialGeneration(ctx context.Context, tx *sql.Tx, owner, name string, generation int64) error {
	var delivered int64
	// Acquire the destination write lock before reading its replay watermark.
	// Concurrent Store handles can deliver snapshots in either order.
	err := tx.QueryRowContext(ctx, `INSERT INTO credential_dispatches(owner,name,generation) VALUES(?,?,?)
		ON CONFLICT(owner,name) DO UPDATE SET generation=excluded.generation
		WHERE credential_dispatches.generation<excluded.generation
		RETURNING generation`, owner, name, generation).Scan(&delivered)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, enqueueCredentialSQL, owner, name)
	return err
}

func (s *Store) syncCredentialOutbox(ctx context.Context) error {
	s.credentialSync.Lock()
	defer s.credentialSync.Unlock()
	// Snapshot and release the main connection before any sidecar work. A busy
	// scanner database must not block event/ref transactions.
	rows, err := s.db.QueryContext(ctx, `SELECT owner,name,generation FROM credential_outbox
		WHERE generation>dispatched_generation ORDER BY owner,name LIMIT 256`)
	if err != nil {
		return err
	}
	type ack struct {
		owner, name string
		generation  int64
	}
	var acks []ack
	for rows.Next() {
		var a ack
		if err = rows.Scan(&a.owner, &a.name, &a.generation); err != nil {
			break
		}
		acks = append(acks, a)
	}
	readErr := rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	if readErr != nil {
		return readErr
	}
	if len(acks) == 0 {
		return nil
	}
	tx, err := s.credentials.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, a := range acks {
		if err := dispatchCredentialGeneration(ctx, tx, a.owner, a.name, a.generation); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	// Acknowledge a whole page with a single durable archive commit, after
	// the independent scanner commit succeeds. A retry remains idempotent.
	ackTx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer ackTx.Rollback()
	stmt, err := ackTx.PrepareContext(ctx, `UPDATE credential_outbox SET dispatched_generation=?
			WHERE owner=? AND name=? AND generation=?`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, a := range acks {
		// A source insert after our snapshot must remain undispatched.
		if _, err := stmt.ExecContext(ctx, a.generation, a.owner, a.name, a.generation); err != nil {
			return fmt.Errorf("acknowledge credential repository: %w", err)
		}
	}
	return ackTx.Commit()
}
