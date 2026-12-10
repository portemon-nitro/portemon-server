// Package store owns SQLite connection mechanics, migrations, the
// service lock, and consistent snapshots. Domain policy stays outside.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"

	_ "modernc.org/sqlite"
)

// driverName is the modernc.org/sqlite registration name.
const driverName = "sqlite"

// Open opens an existing database with mode=rw, a single connection, and
// write-connection PRAGMAs applied through the DSN. It pings before
// returning and closes the pool on failure.
func Open(ctx context.Context, path string) (*sql.DB, error) {
	return open(ctx, path, "rw")
}

// openReadOnly opens an existing database without permission to write.
func openReadOnly(ctx context.Context, path string) (*sql.DB, error) {
	return open(ctx, path, "ro")
}

func open(ctx context.Context, path, mode string) (*sql.DB, error) {
	dsn := dsn(path, mode)
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open database: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if err := db.PingContext(ctx); err != nil {
		if closeErr := db.Close(); closeErr != nil {
			return nil, fmt.Errorf("store: ping database: %w (close: %w)", err, closeErr)
		}
		return nil, fmt.Errorf("store: ping database: %w", err)
	}
	return db, nil
}

func dsn(path, mode string) string {
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	q.Set("mode", mode)
	// PRAGMAs in the DSN are applied to every new writable connection.
	q.Set("_pragma", "busy_timeout(5000)")
	if mode != "ro" {
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "synchronous(FULL)")
	}
	q.Add("_pragma", "foreign_keys(1)")
	u.RawQuery = q.Encode()
	return u.String()
}

// Write runs fn exactly once inside a transaction. A callback error rolls
// back; success is returned only after a successful commit. The callback
// is never retained or retried.
func Write(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	if db == nil {
		return errors.New("store: nil database")
	}
	if fn == nil {
		return errors.New("store: nil callback")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin transaction: %w", err)
	}
	// A panicking callback rolls back before the panic
	// propagates, so the connection is never returned dirty.
	defer func() {
		if recovered := recover(); recovered != nil {
			_ = tx.Rollback()
			panic(recovered)
		}
	}()
	if err := fn(tx); err != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return fmt.Errorf("store: callback failed: %w (rollback: %w)", err, rbErr)
		}
		return fmt.Errorf("store: callback failed: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit transaction: %w", err)
	}
	return nil
}

// Check verifies a database at path using a read-only connection:
// integrity, foreign keys, migration ledger, and required metadata.
func Check(ctx context.Context, path string) error {
	db, err := openReadOnly(ctx, path)
	if err != nil {
		return err
	}
	err = checkDB(ctx, db, true)
	if closeErr := db.Close(); closeErr != nil && err == nil {
		return fmt.Errorf("store: close database: %w", closeErr)
	}
	return err
}

func checkDB(ctx context.Context, db *sql.DB, requireCurrent bool) error {
	if err := physicalCheck(ctx, db); err != nil {
		return err
	}
	_, err := readMeta(ctx, db, requireCurrent)
	return err
}

// physicalCheck verifies only the database's physical integrity and
// foreign keys, independent of schema completeness.
func physicalCheck(ctx context.Context, db *sql.DB) error {
	if err := integrityCheck(ctx, db); err != nil {
		return err
	}
	return foreignKeyCheck(ctx, db)
}

func integrityCheck(ctx context.Context, db *sql.DB) (err error) {
	var result string
	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return fmt.Errorf("store: integrity check: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("store: integrity check close: %w", closeErr)
		}
	}()
	count := 0
	for rows.Next() {
		count++
		if scanErr := rows.Scan(&result); scanErr != nil {
			return fmt.Errorf("store: integrity check scan: %w", scanErr)
		}
		if result != "ok" {
			return fmt.Errorf("store: integrity check: %s", result)
		}
	}
	if err = rows.Err(); err != nil {
		return fmt.Errorf("store: integrity check rows: %w", err)
	}
	if count == 0 {
		return errors.New("store: integrity check produced no result")
	}
	return nil
}

func foreignKeyCheck(ctx context.Context, db *sql.DB) (err error) {
	rows, err := db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("store: foreign key check: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("store: foreign key check close: %w", closeErr)
		}
	}()
	if rows.Next() {
		return errors.New("store: foreign key check found violations")
	}
	if err = rows.Err(); err != nil {
		return fmt.Errorf("store: foreign key check rows: %w", err)
	}
	return nil
}
