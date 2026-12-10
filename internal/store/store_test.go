package store

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// initTestDB creates a fresh initialized database file and returns its
// path and an open handle owned by the test.
func initTestDB(t *testing.T) (string, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "portemon.db")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- test-only temp directory path
	if err != nil {
		t.Fatal(err)
	}
	if closeErr := file.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	db, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mustClose(t, db) })
	if err := Init(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	return path, db
}

func TestOpenAppliesPragmas(t *testing.T) {
	_, db := initTestDB(t)
	ctx := context.Background()
	// One connection at a time: a dedicated conn sees the DSN PRAGMAs,
	// and a replacement conn (new pool on the same file) sees them too.
	for range 2 {
		conn, err := db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var synchronous, foreignKeys, busyTimeout int64
		var journalName string
		if err := conn.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journalName); err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&synchronous); err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
			t.Fatal(err)
		}
		if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout); err != nil {
			t.Fatal(err)
		}
		if journalName != "wal" {
			t.Errorf("journal_mode = %q, want wal", journalName)
		}
		if synchronous != 2 {
			t.Errorf("synchronous = %d, want 2 (FULL)", synchronous)
		}
		if foreignKeys != 1 {
			t.Errorf("foreign_keys = %d, want 1", foreignKeys)
		}
		if busyTimeout != 5000 {
			t.Errorf("busy_timeout = %d, want 5000", busyTimeout)
		}
		if err := conn.Close(); err != nil {
			t.Fatal(err)
		}
	}
	stats := db.Stats()
	if stats.MaxOpenConnections != 1 {
		t.Errorf("MaxOpenConnections = %d, want 1", stats.MaxOpenConnections)
	}
}

func TestWriteCommitRollbackAndCancel(t *testing.T) {
	_, db := initTestDB(t)
	ctx := context.Background()
	if err := Write(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "CREATE TABLE items (id INTEGER PRIMARY KEY, v INTEGER NOT NULL)")
		return err
	}); err != nil {
		t.Fatal(err)
	}

	calls := 0
	err := Write(ctx, db, func(tx *sql.Tx) error {
		calls++
		_, err := tx.ExecContext(ctx, "INSERT INTO items (v) VALUES (1)")
		if err != nil {
			return err
		}
		return errors.New("boom")
	})
	if err == nil {
		t.Fatal("Write with failing callback succeeded")
	}
	if calls != 1 {
		t.Errorf("callback ran %d times, want exactly 1", calls)
	}

	err = Write(ctx, db, func(tx *sql.Tx) error {
		_, insertErr := tx.ExecContext(ctx, "INSERT INTO items (v) VALUES (2)")
		return insertErr
	})
	if err != nil {
		t.Fatal(err)
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	err = Write(canceled, db, func(tx *sql.Tx) error {
		_, insertErr := tx.ExecContext(canceled, "INSERT INTO items (v) VALUES (3)")
		return insertErr
	})
	if err == nil {
		t.Fatal("Write with canceled context succeeded")
	}

	var count int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM items").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Errorf("items count = %d, want 1 (only the committed row)", count)
	}
	var v int
	if err := db.QueryRowContext(ctx, "SELECT v FROM items").Scan(&v); err != nil {
		t.Fatal(err)
	}
	if v != 2 {
		t.Errorf("committed v = %d, want 2", v)
	}
}

func mustClose(t *testing.T, closer io.Closer) {
	t.Helper()
	if err := closer.Close(); err != nil {
		t.Errorf("close: %v", err)
	}
}
