package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

func TestSnapshotConsistentUnderWriters(t *testing.T) {
	ctx := context.Background()
	path, db := initTestDB(t)
	if err := Write(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "CREATE TABLE pair (a INTEGER NOT NULL, b INTEGER NOT NULL)")
		return err
	}); err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	writeErrs := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		n := 0
		for {
			select {
			case <-stop:
				return
			default:
			}
			n++
			if writeErr := Write(ctx, db, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, "DELETE FROM pair"); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, "INSERT INTO pair (a, b) VALUES (?, ?)", n, n)
				return err
			}); writeErr != nil {
				select {
				case writeErrs <- writeErr:
				default:
				}
				return
			}
		}
	}()
	defer func() {
		close(stop)
		wg.Wait()
		select {
		case writeErr := <-writeErrs:
			t.Errorf("concurrent writer failed: %v", writeErr)
		default:
		}
	}()

	out := filepath.Join(t.TempDir(), "snap")
	if err := Snapshot(ctx, path, out, "testcommit"); err != nil {
		t.Fatal(err)
	}

	// Wait for at least one more live write after the snapshot.
	if err := Write(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO pair (a, b) VALUES (999999, 999999)")
		return err
	}); err != nil {
		t.Fatal(err)
	}

	meta, err := ReadMeta(ctx, db, true)
	if err != nil {
		t.Fatal(err)
	}

	// Manifest matches destination bytes and identity.
	manifestBytes, err := os.ReadFile(filepath.Join(out, "manifest.json")) // #nosec G304 -- test-only snapshot output path
	if err != nil {
		t.Fatal(err)
	}
	var manifest Manifest
	if unmarshalErr := json.Unmarshal(manifestBytes, &manifest); unmarshalErr != nil {
		t.Fatal(unmarshalErr)
	}
	if manifest.Format != "portemon-backup-v1" {
		t.Errorf("format = %q", manifest.Format)
	}
	if manifest.ServiceID != meta.ServiceID || manifest.RecoveryEpoch != meta.RecoveryEpoch {
		t.Errorf("manifest identity mismatch: %+v vs %+v", manifest, meta)
	}
	migrations, err := currentMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if want := strconv.Itoa(len(migrations)); manifest.SchemaVersion != want {
		t.Errorf("schema_version = %q, want %q (current migration count)", manifest.SchemaVersion, want)
	}
	if manifest.ServerCommit != "testcommit" {
		t.Errorf("server_commit = %q", manifest.ServerCommit)
	}
	dbBytes, err := os.ReadFile(filepath.Join(out, "portemon.db")) // #nosec G304 -- test-only snapshot output path
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(dbBytes)
	if fmt.Sprintf("%x", sum) != manifest.DBSHA256 {
		t.Error("manifest db_sha256 does not match snapshot database bytes")
	}
	info, err := os.Stat(filepath.Join(out, "portemon.db"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("snapshot db perms = %v, want 0600", info.Mode().Perm())
	}

	// Pair invariant holds in the snapshot and it verifies cleanly.
	snapDB, err := openReadOnly(ctx, filepath.Join(out, "portemon.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer mustClose(t, snapDB)
	if checkErr := checkDB(ctx, snapDB, true); checkErr != nil {
		t.Fatalf("snapshot check: %v", checkErr)
	}
	var violations int
	if queryErr := snapDB.QueryRowContext(ctx, "SELECT COUNT(*) FROM pair WHERE a <> b").Scan(&violations); queryErr != nil {
		t.Fatal(queryErr)
	}
	if violations != 0 {
		t.Errorf("snapshot pair invariant violated %d times", violations)
	}
	entries, err := os.ReadDir(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Errorf("snapshot dir has %d entries, want exactly portemon.db and manifest.json", len(entries))
	}
}

func TestSnapshotRefusesExistingOutput(t *testing.T) {
	ctx := context.Background()
	path, _ := initTestDB(t)
	out := t.TempDir()
	sentinel := filepath.Join(out, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Snapshot(ctx, path, out, "x"); err == nil {
		t.Fatal("snapshot into existing directory succeeded")
	}
	data, err := os.ReadFile(sentinel) // #nosec G304 -- test-only temp path
	if err != nil || string(data) != "keep" {
		t.Fatalf("existing output was modified: %q err=%v", data, err)
	}
}

func TestSnapshotFailureLeavesNothingPublished(t *testing.T) {
	ctx := context.Background()
	path, _ := initTestDB(t)
	parent := t.TempDir()
	out := filepath.Join(parent, "snap")
	snapshotHook = func() error { return errors.New("injected failure") }
	defer func() { snapshotHook = nil }()
	if err := Snapshot(ctx, path, out, "x"); err == nil {
		t.Fatal("snapshot succeeded despite injected failure")
	}
	if _, err := os.Lstat(out); !os.IsNotExist(err) {
		t.Fatalf("failed snapshot published output (err=%v)", err)
	}
	leftovers, err := filepath.Glob(filepath.Join(parent, ".snapshot-staging-*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) != 0 {
		t.Fatalf("staging directories left behind: %v", leftovers)
	}
	// A retry without the failure succeeds.
	snapshotHook = nil
	if err := Snapshot(ctx, path, out, "x"); err != nil {
		t.Fatalf("retry snapshot: %v", err)
	}
}

func TestSnapshotMissingSource(t *testing.T) {
	ctx := context.Background()
	parent := t.TempDir()
	out := filepath.Join(parent, "snap")
	missing := filepath.Join(parent, "nope.db")
	if err := Snapshot(ctx, missing, out, "x"); err == nil {
		t.Fatal("snapshot of missing database succeeded")
	}
	if _, err := os.Lstat(out); !os.IsNotExist(err) {
		t.Fatalf("output published for missing source (err=%v)", err)
	}
}
