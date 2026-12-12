package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

// restoreHook is declared in restore.go; tests set it to abort or
// terminate a restore at a publication stage.

const (
	crashEnvHelper  = "PORTEMON_RESTORE_TEST_CRASH_HELPER"
	crashEnvStage   = "PORTEMON_RESTORE_TEST_CRASH_STAGE"
	crashEnvData    = "PORTEMON_RESTORE_TEST_CRASH_DATA_DIR"
	crashEnvSnap    = "PORTEMON_RESTORE_TEST_CRASH_SNAPSHOT_DIR"
	crashEnvConfirm = "PORTEMON_RESTORE_TEST_CRASH_CONFIRM"
	crashExitCode   = 86
)

func restoreMarkerPath(dataDir string) string {
	return filepath.Join(dataDir, ".restore-in-progress")
}

// newRestoreDataDir creates a data directory holding an initialized
// database with the given fixture labels, and returns its path, the
// database path, and the durable identity. The database is closed on
// return so a restore may replace the file.
func newRestoreDataDir(t *testing.T, labels ...string) (string, string, Meta) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "portemon.db")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- test-only temp path
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := Init(ctx, db); err != nil {
		t.Fatal(err)
	}
	meta, err := ReadMeta(ctx, db, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := seedRestoreFixture(ctx, db, labels); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return dir, path, meta
}

func seedRestoreFixture(ctx context.Context, db *sql.DB, labels []string) error {
	return Write(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS fixture (label TEXT NOT NULL, n INTEGER NOT NULL)"); err != nil {
			return err
		}
		for i, label := range labels {
			if _, err := tx.ExecContext(ctx, "INSERT INTO fixture (label, n) VALUES (?, ?)", label, i); err != nil {
				return err
			}
		}
		return nil
	})
}

func insertRestoreLabels(t *testing.T, path string, labels ...string) {
	t.Helper()
	ctx := context.Background()
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := seedRestoreFixture(ctx, db, labels); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
}

func restoreMetaAt(t *testing.T, path string, requireCurrent bool) Meta {
	t.Helper()
	ctx := context.Background()
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer mustClose(t, db)
	meta, err := ReadMeta(ctx, db, requireCurrent)
	if err != nil {
		t.Fatal(err)
	}
	return meta
}

func restoreLabels(t *testing.T, path string) []string {
	t.Helper()
	ctx := context.Background()
	db, err := openReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer mustClose(t, db)
	rows, err := db.QueryContext(ctx, "SELECT label FROM fixture ORDER BY n")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			t.Errorf("close rows: %v", closeErr)
		}
	}()
	var out []string
	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			t.Fatal(err)
		}
		out = append(out, label)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func snapshotOf(t *testing.T, dbPath string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "snap")
	if err := Snapshot(context.Background(), dbPath, out, "testcommit"); err != nil {
		t.Fatal(err)
	}
	return out
}

func readRestoreManifest(t *testing.T, snapDir string) Manifest {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(snapDir, "manifest.json")) // #nosec G304 -- test-only temp path
	if err != nil {
		t.Fatal(err)
	}
	var manifest Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	return manifest
}

func writeRestoreManifest(t *testing.T, snapDir string, manifest Manifest) {
	t.Helper()
	data, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(snapDir, "manifest.json")
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func acquireRestoreLocks(t *testing.T, dataDir string) (ioCloser, ioCloser) {
	t.Helper()
	service, err := AcquireServiceLock(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	maintenance, err := AcquireMaintenanceLock(dataDir)
	if err != nil {
		if closeErr := service.Close(); closeErr != nil {
			t.Fatal(closeErr)
		}
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := maintenance.Close(); err != nil {
			t.Error(err)
		}
		if err := service.Close(); err != nil {
			t.Error(err)
		}
	})
	return service, maintenance
}

type ioCloser interface {
	Close() error
}

func statLockInodes(t *testing.T, dataDir string) (os.FileInfo, os.FileInfo) {
	t.Helper()
	service, err := os.Stat(filepath.Join(dataDir, ".service.lock"))
	if err != nil {
		t.Fatal(err)
	}
	maintenance, err := os.Stat(filepath.Join(dataDir, ".maintenance.lock"))
	if err != nil {
		t.Fatal(err)
	}
	return service, maintenance
}

func restoreHistory(t *testing.T, path string) (rows []struct {
	SourceEpoch  string
	TargetEpoch  string
	CreatedAt    string
	SnapshotHash string
},
) {
	t.Helper()
	ctx := context.Background()
	db, err := openReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer mustClose(t, db)
	sqlRows, err := db.QueryContext(ctx, "SELECT source_epoch, target_epoch, snapshot_created_at, snapshot_sha256 FROM restore_history ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if closeErr := sqlRows.Close(); closeErr != nil {
			t.Errorf("close rows: %v", closeErr)
		}
	}()
	for sqlRows.Next() {
		var row struct {
			SourceEpoch  string
			TargetEpoch  string
			CreatedAt    string
			SnapshotHash string
		}
		if err := sqlRows.Scan(&row.SourceEpoch, &row.TargetEpoch, &row.CreatedAt, &row.SnapshotHash); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	if err := sqlRows.Err(); err != nil {
		t.Fatal(err)
	}
	return rows
}

var uuidPattern = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// markerTargetEpoch extracts the one UUID in the marker that is not
// among known (the source epoch and the canonical service ID): the
// epoch the interrupted operation assigned before it stopped.
func markerTargetEpoch(t *testing.T, dataDir string, known ...string) string {
	t.Helper()
	data, err := os.ReadFile(restoreMarkerPath(dataDir)) // #nosec G304 -- test-only temp path
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	var found []string
	for _, candidate := range uuidPattern.FindAllString(string(data), -1) {
		if slices.Contains(known, candidate) || seen[candidate] {
			continue
		}
		seen[candidate] = true
		found = append(found, candidate)
	}
	if len(found) != 1 {
		t.Fatalf("marker contains %d unknown epochs %v, want exactly the assigned target", len(found), found)
	}
	return found[0]
}

// findRecoveryLabel reports whether some database file preserved under
// dir contains the fixture label.
func findRecoveryLabel(t *testing.T, dir, label string) bool {
	t.Helper()
	found := false
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || found || entry.IsDir() {
			return walkErr
		}
		db, openErr := openReadOnly(context.Background(), path)
		if openErr != nil {
			return nil
		}
		defer func() { _ = db.Close() }()
		var count int
		if err := db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM fixture WHERE label = ?", label).Scan(&count); err == nil && count > 0 {
			found = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// makeOldSchemaDB builds a database carrying only the first migration
// (with the given identity) plus the fixture rows, in its own temp
// directory, and returns its path.
func makeOldSchemaDB(t *testing.T, serviceID, epoch string, labels []string, extraDDL string) string {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "old", "portemon.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- test-only temp path
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	migrations, err := currentMigrations()
	if err != nil {
		t.Fatal(err)
	}
	first := migrations[0]
	err = Write(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, ledgerDDL); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, first.body); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO server_meta (singleton, service_id, recovery_epoch) VALUES (1, ?, ?)", serviceID, epoch); err != nil {
			return err
		}
		if _, err := insertLedger(ctx, tx, first); err != nil {
			return err
		}
		if extraDDL != "" {
			if _, err := tx.ExecContext(ctx, extraDDL); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := seedRestoreFixture(ctx, db, labels); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRestorePreservesServiceAndRotatesEpochOnce(t *testing.T) {
	ctx := context.Background()
	dataDir, livePath, meta := newRestoreDataDir(t, "snap-row")
	snapDir := snapshotOf(t, livePath)
	insertRestoreLabels(t, livePath, "later-row")

	serviceLock, maintenanceLock := acquireRestoreLocks(t, dataDir)
	_ = serviceLock
	_ = maintenanceLock
	serviceBefore, maintenanceBefore := statLockInodes(t, dataDir)

	result, err := Restore(ctx, dataDir, snapDir, meta.ServiceID, false)
	if err != nil {
		t.Fatal(err)
	}
	if result.ServiceID != meta.ServiceID {
		t.Errorf("service_id = %q, want preserved %q", result.ServiceID, meta.ServiceID)
	}
	if result.SourceEpoch != meta.RecoveryEpoch {
		t.Errorf("source_epoch = %q, want snapshot epoch %q", result.SourceEpoch, meta.RecoveryEpoch)
	}
	if result.RecoveryEpoch == "" || result.RecoveryEpoch == meta.RecoveryEpoch {
		t.Fatalf("recovery_epoch = %q, want one fresh epoch distinct from %q", result.RecoveryEpoch, meta.RecoveryEpoch)
	}
	if parsed, parseErr := uuid.Parse(result.RecoveryEpoch); parseErr != nil || parsed.IsZero() {
		t.Errorf("recovery_epoch %q is not a canonical UUID", result.RecoveryEpoch)
	}
	if fmt.Sprintf("%v", result.RestoredAt) == "" || strings.HasPrefix(fmt.Sprintf("%v", result.RestoredAt), "0001-01-01") {
		t.Errorf("restored_at is unset: %v", result.RestoredAt)
	}
	if result.RecoveryDirectory == "" {
		t.Fatal("recovery_directory is empty after restoring over live data")
	}
	if info, statErr := os.Stat(result.RecoveryDirectory); statErr != nil || !info.IsDir() {
		t.Fatalf("recovery_directory %q is not a directory: %v", result.RecoveryDirectory, statErr)
	}
	if !findRecoveryLabel(t, result.RecoveryDirectory, "later-row") {
		t.Error("recovery copy does not contain the pre-restore live row")
	}
	if _, err := os.Stat(restoreMarkerPath(dataDir)); !os.IsNotExist(err) {
		t.Errorf("marker still present after successful restore (err=%v)", err)
	}

	serviceAfter, maintenanceAfter := statLockInodes(t, dataDir)
	if !os.SameFile(serviceBefore, serviceAfter) {
		t.Error("service lock inode changed across restore")
	}
	if !os.SameFile(maintenanceBefore, maintenanceAfter) {
		t.Error("maintenance lock inode changed across restore")
	}

	after := restoreMetaAt(t, livePath, true)
	if after.ServiceID != meta.ServiceID || after.RecoveryEpoch != result.RecoveryEpoch {
		t.Errorf("installed identity = %+v, want service %q epoch %q", after, meta.ServiceID, result.RecoveryEpoch)
	}
	migrations, err := currentMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if after.SchemaVersion != len(migrations) {
		t.Errorf("schema version = %d, want current %d", after.SchemaVersion, len(migrations))
	}
	if labels := restoreLabels(t, livePath); !slices.Equal(labels, []string{"snap-row"}) {
		t.Errorf("restored labels = %v, want snapshot contents only", labels)
	}
	manifest := readRestoreManifest(t, snapDir)
	history := restoreHistory(t, livePath)
	if len(history) != 1 {
		t.Fatalf("restore history rows = %d, want exactly 1", len(history))
	}
	if history[0].SourceEpoch != meta.RecoveryEpoch || history[0].TargetEpoch != result.RecoveryEpoch {
		t.Errorf("history row = %+v, want source %q target %q", history[0], meta.RecoveryEpoch, result.RecoveryEpoch)
	}
	if history[0].SnapshotHash != manifest.DBSHA256 {
		t.Errorf("history snapshot hash = %q, want manifest %q", history[0].SnapshotHash, manifest.DBSHA256)
	}
	if history[0].CreatedAt != manifest.CreatedAt {
		t.Errorf("history snapshot_created_at = %q, want manifest %q", history[0].CreatedAt, manifest.CreatedAt)
	}

	// A plain restart (fresh handle) preserves the new epoch.
	restarted := restoreMetaAt(t, livePath, true)
	if restarted.RecoveryEpoch != result.RecoveryEpoch {
		t.Errorf("epoch changed across restart: %q -> %q", result.RecoveryEpoch, restarted.RecoveryEpoch)
	}

	// A second explicit restore rotates exactly once more.
	second, err := Restore(ctx, dataDir, snapDir, meta.ServiceID, false)
	if err != nil {
		t.Fatal(err)
	}
	if second.RecoveryEpoch == result.RecoveryEpoch || second.RecoveryEpoch == meta.RecoveryEpoch {
		t.Errorf("second restore epoch = %q, want a new distinct epoch", second.RecoveryEpoch)
	}
	if got := len(restoreHistory(t, livePath)); got != 2 {
		t.Errorf("restore history rows after second restore = %d, want 2", got)
	}
}

func TestRestoreIntoEmptyDataDir(t *testing.T) {
	ctx := context.Background()
	_, sourcePath, sourceMeta := newRestoreDataDir(t, "only-in-snapshot")
	snapDir := snapshotOf(t, sourcePath)

	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	acquireRestoreLocks(t, dataDir)

	result, err := Restore(ctx, dataDir, snapDir, sourceMeta.ServiceID, false)
	if err != nil {
		t.Fatal(err)
	}
	if result.ServiceID != sourceMeta.ServiceID {
		t.Errorf("service_id = %q, want %q", result.ServiceID, sourceMeta.ServiceID)
	}
	if result.RecoveryEpoch == sourceMeta.RecoveryEpoch {
		t.Error("recovery epoch was not rotated on restore into an empty directory")
	}
	livePath := filepath.Join(dataDir, "portemon.db")
	meta := restoreMetaAt(t, livePath, true)
	if meta.RecoveryEpoch != result.RecoveryEpoch {
		t.Errorf("installed epoch = %q, want %q", meta.RecoveryEpoch, result.RecoveryEpoch)
	}
	if labels := restoreLabels(t, livePath); !slices.Equal(labels, []string{"only-in-snapshot"}) {
		t.Errorf("labels = %v, want snapshot contents", labels)
	}
	if got := len(restoreHistory(t, livePath)); got != 1 {
		t.Errorf("restore history rows = %d, want 1", got)
	}
	if _, err := os.Stat(restoreMarkerPath(dataDir)); !os.IsNotExist(err) {
		t.Errorf("marker still present after successful restore (err=%v)", err)
	}
}

func TestRestoreOldSchemaSnapshotRejected(t *testing.T) {
	ctx := context.Background()
	dataDir, livePath, meta := newRestoreDataDir(t, "current-row")

	oldDBPath := makeOldSchemaDB(t, meta.ServiceID, meta.RecoveryEpoch, []string{"from-old-snapshot"}, "")
	snapDir := snapshotOf(t, oldDBPath)
	manifest := readRestoreManifest(t, snapDir)
	if manifest.SchemaVersion != "1" {
		t.Fatalf("fixture snapshot schema_version = %q, want \"1\"", manifest.SchemaVersion)
	}

	acquireRestoreLocks(t, dataDir)
	if _, err := Restore(ctx, dataDir, snapDir, meta.ServiceID, false); err == nil {
		t.Fatal("restore of an old-schema snapshot succeeded, want rejection")
	} else if !strings.Contains(err.Error(), "snapshot schema version 1 does not match") {
		t.Errorf("restore error = %v, want old-schema rejection", err)
	}
	if _, err := os.Stat(restoreMarkerPath(dataDir)); !os.IsNotExist(err) {
		t.Errorf("rejected restore left a marker behind (err=%v)", err)
	}
	after := restoreMetaAt(t, livePath, true)
	if after.ServiceID != meta.ServiceID || after.RecoveryEpoch != meta.RecoveryEpoch {
		t.Errorf("identity changed after rejected restore: %+v -> %+v", meta, after)
	}
	if labels := restoreLabels(t, livePath); !slices.Equal(labels, []string{"current-row"}) {
		t.Errorf("labels = %v after rejected restore, want live rows untouched", labels)
	}
	if got := len(restoreHistory(t, livePath)); got != 0 {
		t.Errorf("restore history rows = %d after rejected restore, want 0", got)
	}
}

func TestRestoreRejectsInvalidInputWithoutTouchingLive(t *testing.T) {
	ctx := context.Background()

	flipHash := func(hash string) string {
		if strings.HasPrefix(hash, "0") {
			return "1" + hash[1:]
		}
		return "0" + hash[1:]
	}

	cases := []struct {
		name   string
		mutate func(t *testing.T, snapDir string, live Meta) string
	}{
		{
			name: "corrupt database bytes",
			mutate: func(t *testing.T, snapDir string, _ Meta) string {
				t.Helper()
				path := filepath.Join(snapDir, "portemon.db")
				data, err := os.ReadFile(path) // #nosec G304 -- test-only temp path
				if err != nil {
					t.Fatal(err)
				}
				for i := range data {
					if i%97 == 0 {
						data[i] ^= 0xff
					}
				}
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
				return ""
			},
		},
		{
			name: "manifest hash mismatch",
			mutate: func(t *testing.T, snapDir string, _ Meta) string {
				t.Helper()
				manifest := readRestoreManifest(t, snapDir)
				manifest.DBSHA256 = flipHash(manifest.DBSHA256)
				writeRestoreManifest(t, snapDir, manifest)
				return ""
			},
		},
		{
			name: "unknown manifest format",
			mutate: func(t *testing.T, snapDir string, _ Meta) string {
				t.Helper()
				manifest := readRestoreManifest(t, snapDir)
				manifest.Format = "portemon-backup-v999"
				writeRestoreManifest(t, snapDir, manifest)
				return ""
			},
		},
		{
			name: "malformed manifest JSON",
			mutate: func(t *testing.T, snapDir string, _ Meta) string {
				t.Helper()
				if err := os.WriteFile(filepath.Join(snapDir, "manifest.json"), []byte("{broken\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return ""
			},
		},
		{
			name: "missing manifest",
			mutate: func(t *testing.T, snapDir string, _ Meta) string {
				t.Helper()
				if err := os.Remove(filepath.Join(snapDir, "manifest.json")); err != nil {
					t.Fatal(err)
				}
				return ""
			},
		},
		{
			name: "missing database",
			mutate: func(t *testing.T, snapDir string, _ Meta) string {
				t.Helper()
				if err := os.Remove(filepath.Join(snapDir, "portemon.db")); err != nil {
					t.Fatal(err)
				}
				return ""
			},
		},
		{
			name: "symlinked database",
			mutate: func(t *testing.T, snapDir string, _ Meta) string {
				t.Helper()
				path := filepath.Join(snapDir, "portemon.db")
				target := path + ".real"
				if err := os.Rename(path, target); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
				return ""
			},
		},
		{
			name:   "wrong confirmation identity",
			mutate: func(t *testing.T, _ string, _ Meta) string { return uuid.New().String() },
		},
		{
			name: "foreign service snapshot",
			mutate: func(t *testing.T, _ string, _ Meta) string {
				t.Helper()
				_, otherPath, otherMeta := newRestoreDataDir(t, "foreign-row")
				otherSnap := snapshotOf(t, otherPath)
				// Replace the offered snapshot with the foreign one by
				// pointing the case at it through a copy swap: the
				// caller passes snapDir, so instead stash the path in
				// the manifest mutation via a sentinel file is avoided
				// by returning the foreign service ID as confirmation
				// and letting the swap below handle the directory.
				foreignSnapDir = otherSnap
				return otherMeta.ServiceID
			},
		},
		{
			name: "newer schema than binary",
			mutate: func(t *testing.T, snapDir string, _ Meta) string {
				t.Helper()
				migrations, err := currentMigrations()
				if err != nil {
					t.Fatal(err)
				}
				manifest := readRestoreManifest(t, snapDir)
				manifest.SchemaVersion = strconv.Itoa(len(migrations) + 5)
				writeRestoreManifest(t, snapDir, manifest)
				return ""
			},
		},
		{
			name: "tampered migration ledger",
			mutate: func(t *testing.T, snapDir string, _ Meta) string {
				t.Helper()
				path := filepath.Join(snapDir, "portemon.db")
				db, err := Open(context.Background(), path)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(context.Background(), "UPDATE schema_migrations SET sha256 = ? WHERE version = 1", strings.Repeat("0", 64)); err != nil {
					t.Fatal(err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				hash, err := hashFile(path)
				if err != nil {
					t.Fatal(err)
				}
				manifest := readRestoreManifest(t, snapDir)
				manifest.DBSHA256 = hash
				writeRestoreManifest(t, snapDir, manifest)
				return ""
			},
		},
		{
			name: "staged migration cannot apply",
			mutate: func(t *testing.T, snapDir string, live Meta) (confirm string) {
				t.Helper()
				_ = snapDir
				oldDBPath := makeOldSchemaDB(t, live.ServiceID, live.RecoveryEpoch, []string{"blocked-row"}, "CREATE TABLE restore_history (dummy TEXT)")
				foreignSnapDir = snapshotOf(t, oldDBPath)
				return live.ServiceID
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			foreignSnapDir = ""
			dataDir, livePath, meta := newRestoreDataDir(t, "live-row")
			snapDir := snapshotOf(t, livePath)
			confirm := meta.ServiceID
			if tc.mutate != nil {
				if override := tc.mutate(t, snapDir, meta); override != "" {
					confirm = override
				}
			}
			if foreignSnapDir != "" {
				snapDir = foreignSnapDir
				foreignSnapDir = ""
			}
			liveHash, err := hashFile(livePath)
			if err != nil {
				t.Fatal(err)
			}
			acquireRestoreLocks(t, dataDir)
			if _, err := Restore(ctx, dataDir, snapDir, confirm, false); err == nil {
				t.Fatal("restore succeeded for invalid input")
			}
			if _, err := os.Stat(restoreMarkerPath(dataDir)); !os.IsNotExist(err) {
				t.Errorf("rejected restore left a marker behind (err=%v)", err)
			}
			afterHash, err := hashFile(livePath)
			if err != nil {
				t.Fatal(err)
			}
			if afterHash != liveHash {
				t.Error("rejected restore modified the active database file")
			}
			after := restoreMetaAt(t, livePath, true)
			if after.ServiceID != meta.ServiceID || after.RecoveryEpoch != meta.RecoveryEpoch {
				t.Errorf("identity changed after rejected restore: %+v -> %+v", meta, after)
			}
			if labels := restoreLabels(t, livePath); !slices.Equal(labels, []string{"live-row"}) {
				t.Errorf("labels = %v after rejected restore, want live rows untouched", labels)
			}
			if got := len(restoreHistory(t, livePath)); got != 0 {
				t.Errorf("restore history rows = %d after rejected restore, want 0", got)
			}
		})
	}

	// A relative snapshot path is not an absolute completed snapshot.
	t.Run("relative snapshot path", func(t *testing.T) {
		dataDir, livePath, meta := newRestoreDataDir(t, "live-row")
		snapDir := snapshotOf(t, livePath)
		rel, err := filepath.Rel(mustwd(t), snapDir)
		if err != nil {
			t.Fatal(err)
		}
		acquireRestoreLocks(t, dataDir)
		if _, err := Restore(ctx, dataDir, rel, meta.ServiceID, false); err == nil {
			t.Fatal("restore from a relative snapshot path succeeded")
		}
		if labels := restoreLabels(t, livePath); !slices.Equal(labels, []string{"live-row"}) {
			t.Errorf("labels = %v, want live rows untouched", labels)
		}
	})
}

var foreignSnapDir string

func mustwd(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return wd
}

func TestRequireNoRestoreRejectsAnyMarker(t *testing.T) {
	dir := t.TempDir()
	if err := RequireNoRestore(dir); err != nil {
		t.Fatalf("absent marker refused: %v", err)
	}
	for name, content := range map[string]string{
		"garbage":  "not a marker\n",
		"empty":    "",
		"json-ish": "{}\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := restoreMarkerPath(dir)
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := RequireNoRestore(dir); err == nil {
				t.Errorf("marker containing %q was treated as no restore", content)
			}
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRestoreRefusesToStartOverExistingMarker(t *testing.T) {
	ctx := context.Background()
	dataDir, livePath, meta := newRestoreDataDir(t, "live-row")
	snapDir := snapshotOf(t, livePath)
	if err := os.WriteFile(restoreMarkerPath(dataDir), []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	liveHash, err := hashFile(livePath)
	if err != nil {
		t.Fatal(err)
	}
	acquireRestoreLocks(t, dataDir)
	for _, resume := range []bool{false, true} {
		if _, err := Restore(ctx, dataDir, snapDir, meta.ServiceID, resume); err == nil {
			t.Errorf("restore (resume=%v) over an unrecognized marker succeeded", resume)
		}
	}
	if data, err := os.ReadFile(restoreMarkerPath(dataDir)); err != nil || string(data) != "garbage\n" { // #nosec G304 -- test-only temp path
		t.Errorf("unrecognized marker was modified: %q err=%v", data, err)
	}
	if afterHash, err := hashFile(livePath); err != nil || afterHash != liveHash {
		t.Errorf("active database changed under an existing marker (err=%v)", err)
	}
}

func TestMaintenanceLockExcludesAndStaysIndependent(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, ".maintenance.lock")

	first, err := AcquireMaintenanceLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	infoBefore, err := os.Stat(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if infoBefore.Mode().Perm() != 0o600 {
		t.Errorf("maintenance lock perms = %v, want 0600", infoBefore.Mode().Perm())
	}
	if _, err := AcquireMaintenanceLock(dir); !errors.Is(err, ErrLockHeld) {
		t.Fatalf("second maintenance lock err = %v, want ErrLockHeld", err)
	}
	// Holding maintenance does not block the service lock, and a held
	// service lock does not block maintenance acquisition after release.
	service, err := AcquireServiceLock(dir)
	if err != nil {
		t.Fatalf("service lock under maintenance lock: %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	second, err := AcquireMaintenanceLock(dir)
	if err != nil {
		t.Fatalf("maintenance lock after release while service held: %v", err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if err := service.Close(); err != nil {
		t.Fatal(err)
	}
	third, err := AcquireMaintenanceLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer mustClose(t, third)
	infoAfter, err := os.Stat(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(infoBefore, infoAfter) {
		t.Fatal("maintenance lock inode changed across release/reacquire")
	}
}

// TestRestoreCrashHelper is the subprocess body for crash-stage cases.
// It is inert in normal runs.
func TestRestoreCrashHelper(t *testing.T) {
	if os.Getenv(crashEnvHelper) == "" {
		return
	}
	stage := os.Getenv(crashEnvStage)
	dataDir := os.Getenv(crashEnvData)
	snapDir := os.Getenv(crashEnvSnap)
	confirm := os.Getenv(crashEnvConfirm)
	restoreHook = func(at string) error {
		if at == stage {
			os.Exit(crashExitCode)
		}
		return nil
	}
	service, err := AcquireServiceLock(dataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(87)
	}
	defer func() { _ = service.Close() }()
	maintenance, err := AcquireMaintenanceLock(dataDir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(87)
	}
	defer func() { _ = maintenance.Close() }()
	if _, err := Restore(context.Background(), dataDir, snapDir, confirm, false); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(88)
	}
	os.Exit(0)
}

func runRestoreCrashChild(t *testing.T, stage, dataDir, snapDir, confirm string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRestoreCrashHelper$", "-test.count=1")
	cmd.Env = append(os.Environ(),
		crashEnvHelper+"=1",
		crashEnvStage+"="+stage,
		crashEnvData+"="+dataDir,
		crashEnvSnap+"="+snapDir,
		crashEnvConfirm+"="+confirm,
	)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != crashExitCode {
		t.Fatalf("crash child at stage %q err = %v, want exit %d; output:\n%s", stage, err, crashExitCode, out)
	}
}

// crashFixture builds a live database that a snapshot was taken from,
// then gains a later row that only the recovery copy should retain.
func crashFixture(t *testing.T) (dataDir, livePath, snapDir string, meta Meta) {
	t.Helper()
	dataDir, livePath, meta = newRestoreDataDir(t, "snap-row")
	snapDir = snapshotOf(t, livePath)
	insertRestoreLabels(t, livePath, "later-row")
	return dataDir, livePath, snapDir, meta
}

func TestRestoreCrashBeforeMarkerPreservesLive(t *testing.T) {
	ctx := context.Background()
	dataDir, livePath, snapDir, meta := crashFixture(t)
	liveHash, err := hashFile(livePath)
	if err != nil {
		t.Fatal(err)
	}
	runRestoreCrashChild(t, "before-marker", dataDir, snapDir, meta.ServiceID)

	if _, err := os.Stat(restoreMarkerPath(dataDir)); !os.IsNotExist(err) {
		t.Fatalf("pre-marker crash left a marker (err=%v)", err)
	}
	if err := RequireNoRestore(dataDir); err != nil {
		t.Fatalf("startup check refused after pre-marker crash: %v", err)
	}
	if afterHash, err := hashFile(livePath); err != nil || afterHash != liveHash {
		t.Fatalf("pre-marker crash changed the active database (err=%v)", err)
	}
	if labels := restoreLabels(t, livePath); !slices.Equal(labels, []string{"snap-row", "later-row"}) {
		t.Fatalf("labels = %v after pre-marker crash, want live rows intact", labels)
	}

	// A fresh restore still works afterwards and rotates once.
	acquireRestoreLocks(t, dataDir)
	result, err := Restore(ctx, dataDir, snapDir, meta.ServiceID, false)
	if err != nil {
		t.Fatal(err)
	}
	if result.RecoveryEpoch == meta.RecoveryEpoch {
		t.Error("epoch not rotated by restore after pre-marker crash")
	}
	if labels := restoreLabels(t, livePath); !slices.Equal(labels, []string{"snap-row"}) {
		t.Errorf("labels = %v, want snapshot contents", labels)
	}
	if got := len(restoreHistory(t, livePath)); got != 1 {
		t.Errorf("history rows = %d, want 1", got)
	}
}

func TestRestoreCrashAfterMarkerResumesWithSameEpoch(t *testing.T) {
	ctx := context.Background()
	dataDir, livePath, snapDir, meta := crashFixture(t)
	runRestoreCrashChild(t, "after-marker", dataDir, snapDir, meta.ServiceID)

	if _, err := os.Stat(restoreMarkerPath(dataDir)); err != nil {
		t.Fatalf("post-marker crash left no marker: %v", err)
	}
	if err := RequireNoRestore(dataDir); err == nil {
		t.Fatal("startup check allowed a post-marker crash state")
	}
	targetEpoch := markerTargetEpoch(t, dataDir, meta.RecoveryEpoch, meta.ServiceID)
	if targetEpoch == meta.RecoveryEpoch {
		t.Fatal("marker target epoch equals the source epoch")
	}
	if labels := restoreLabels(t, livePath); !slices.Equal(labels, []string{"snap-row", "later-row"}) {
		t.Fatalf("labels = %v after post-marker crash, want pre-restore live rows still installed", labels)
	}

	serviceLock, maintenanceLock := acquireRestoreLocks(t, dataDir)
	_, _ = serviceLock, maintenanceLock
	serviceBefore, maintenanceBefore := statLockInodes(t, dataDir)

	// Resume under a wrong confirmation and with a different snapshot
	// are both refused, and neither disturbs the recorded operation.
	if _, err := Restore(ctx, dataDir, snapDir, uuid.New().String(), true); err == nil {
		t.Fatal("resume with wrong confirmation succeeded")
	}
	otherSnap := snapshotOf(t, livePath)
	if _, err := Restore(ctx, dataDir, otherSnap, meta.ServiceID, true); err == nil {
		t.Fatal("resume with a different snapshot digest succeeded")
	}
	if err := RequireNoRestore(dataDir); err == nil {
		t.Fatal("marker vanished after refused resume attempts")
	}

	result, err := Restore(ctx, dataDir, snapDir, meta.ServiceID, true)
	if err != nil {
		t.Fatal(err)
	}
	if result.RecoveryEpoch != targetEpoch {
		t.Errorf("resumed epoch = %q, want the marker's assigned %q (no second epoch)", result.RecoveryEpoch, targetEpoch)
	}
	if result.SourceEpoch != meta.RecoveryEpoch {
		t.Errorf("source_epoch = %q, want %q", result.SourceEpoch, meta.RecoveryEpoch)
	}
	if labels := restoreLabels(t, livePath); !slices.Equal(labels, []string{"snap-row"}) {
		t.Errorf("labels = %v after resume, want snapshot contents", labels)
	}
	history := restoreHistory(t, livePath)
	if len(history) != 1 || history[0].TargetEpoch != targetEpoch {
		t.Errorf("history = %+v, want exactly one row for the resumed target epoch", history)
	}
	if result.RecoveryDirectory == "" || !findRecoveryLabel(t, result.RecoveryDirectory, "later-row") {
		t.Error("resume did not retain the original recovery copy containing the pre-restore row")
	}
	if _, err := os.Stat(restoreMarkerPath(dataDir)); !os.IsNotExist(err) {
		t.Errorf("marker still present after successful resume (err=%v)", err)
	}
	serviceAfter, maintenanceAfter := statLockInodes(t, dataDir)
	if !os.SameFile(serviceBefore, serviceAfter) || !os.SameFile(maintenanceBefore, maintenanceAfter) {
		t.Error("lock inode changed across interrupted restore and resume")
	}
}

func TestRestoreCrashAfterSidecarsResumes(t *testing.T) {
	ctx := context.Background()
	dataDir, livePath, snapDir, meta := crashFixture(t)
	runRestoreCrashChild(t, "after-sidecars", dataDir, snapDir, meta.ServiceID)

	targetEpoch := markerTargetEpoch(t, dataDir, meta.RecoveryEpoch, meta.ServiceID)
	if _, err := os.Stat(livePath + "-wal"); !os.IsNotExist(err) {
		t.Errorf("old WAL sidecar still present after sidecar-cleanup crash point (err=%v)", err)
	}

	acquireRestoreLocks(t, dataDir)
	result, err := Restore(ctx, dataDir, snapDir, meta.ServiceID, true)
	if err != nil {
		t.Fatal(err)
	}
	if result.RecoveryEpoch != targetEpoch {
		t.Errorf("resumed epoch = %q, want marker target %q", result.RecoveryEpoch, targetEpoch)
	}
	if labels := restoreLabels(t, livePath); !slices.Equal(labels, []string{"snap-row"}) {
		t.Errorf("labels = %v after resume, want snapshot contents", labels)
	}
	if got := len(restoreHistory(t, livePath)); got != 1 {
		t.Errorf("history rows = %d, want 1", got)
	}
	if result.RecoveryDirectory == "" || !findRecoveryLabel(t, result.RecoveryDirectory, "later-row") {
		t.Error("recovery copy lost the committed pre-restore row held only in the old WAL")
	}
}

func TestRestoreCrashAfterRenameResumesWithoutSecondEpoch(t *testing.T) {
	ctx := context.Background()
	dataDir, livePath, snapDir, meta := crashFixture(t)
	runRestoreCrashChild(t, "after-rename", dataDir, snapDir, meta.ServiceID)

	targetEpoch := markerTargetEpoch(t, dataDir, meta.RecoveryEpoch, meta.ServiceID)
	// The rename already published the target; startup is still
	// blocked by the marker until resume finishes the operation.
	if err := RequireNoRestore(dataDir); err == nil {
		t.Fatal("startup check allowed a renamed-but-unfinished restore")
	}
	installed := restoreMetaAt(t, livePath, true)
	if installed.RecoveryEpoch != targetEpoch || installed.ServiceID != meta.ServiceID {
		t.Fatalf("installed identity after rename = %+v, want service %q epoch %q", installed, meta.ServiceID, targetEpoch)
	}
	if got := len(restoreHistory(t, livePath)); got != 1 {
		t.Fatalf("history rows after rename = %d, want the single committed row", got)
	}

	acquireRestoreLocks(t, dataDir)
	result, err := Restore(ctx, dataDir, snapDir, meta.ServiceID, true)
	if err != nil {
		t.Fatal(err)
	}
	if result.RecoveryEpoch != targetEpoch {
		t.Errorf("resume after rename minted epoch %q, want reuse of %q", result.RecoveryEpoch, targetEpoch)
	}
	if labels := restoreLabels(t, livePath); !slices.Equal(labels, []string{"snap-row"}) {
		t.Errorf("labels = %v after resume, want snapshot contents", labels)
	}
	if got := len(restoreHistory(t, livePath)); got != 1 {
		t.Errorf("history rows after resume = %d, want still exactly 1 (no second row)", got)
	}
	if _, err := os.Stat(restoreMarkerPath(dataDir)); !os.IsNotExist(err) {
		t.Errorf("marker still present after resume finished the rename (err=%v)", err)
	}
}

func TestRestoreResumeWithNeitherStageNorTargetFailsClosed(t *testing.T) {
	ctx := context.Background()
	dataDir, livePath, snapDir, meta := crashFixture(t)
	runRestoreCrashChild(t, "after-marker", dataDir, snapDir, meta.ServiceID)
	_ = markerTargetEpoch(t, dataDir, meta.RecoveryEpoch, meta.ServiceID)

	// Remove every staged candidate under the data directory while
	// keeping the active database, its sidecars, the locks, the
	// marker, and any recovery material. The installed database is
	// still the pre-restore one, so neither resume source is valid.
	keep := map[string]bool{
		"portemon.db": true, "portemon.db-wal": true, "portemon.db-shm": true,
		".service.lock": true, ".maintenance.lock": true, ".restore-in-progress": true,
	}
	removed := 0
	err := filepath.WalkDir(dataDir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil || entry.IsDir() {
			return walkErr
		}
		rel, relErr := filepath.Rel(dataDir, path)
		if relErr != nil {
			return relErr
		}
		if keep[rel] || strings.HasPrefix(rel, "recovery"+string(filepath.Separator)) {
			return nil
		}
		if removeErr := os.Remove(path); removeErr != nil {
			return removeErr
		}
		removed++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if removed == 0 {
		t.Fatal("no staged candidate found under the data directory to invalidate; resume coverage would be vacuous")
	}
	liveHash, err := hashFile(livePath)
	if err != nil {
		t.Fatal(err)
	}

	acquireRestoreLocks(t, dataDir)
	if _, err := Restore(ctx, dataDir, snapDir, meta.ServiceID, true); err == nil {
		t.Fatal("resume with neither a valid stage nor a matching installed target succeeded")
	}
	if err := RequireNoRestore(dataDir); err == nil {
		t.Fatal("marker was cleared by a failed resume; operator recovery state was destroyed")
	}
	if afterHash, err := hashFile(livePath); err != nil || afterHash != liveHash {
		t.Errorf("failed resume changed the active database (err=%v)", err)
	}
	if labels := restoreLabels(t, livePath); !slices.Equal(labels, []string{"snap-row", "later-row"}) {
		t.Errorf("labels = %v after failed resume, want pre-restore live rows", labels)
	}
	if got := len(restoreHistory(t, livePath)); got != 0 {
		t.Errorf("history rows = %d after failed resume, want 0", got)
	}
}

func TestRestoreHookErrorAfterMarkerKeepsMarkerForResume(t *testing.T) {
	ctx := context.Background()
	dataDir, livePath, snapDir, meta := crashFixture(t)

	sentinel := errors.New("injected publication failure")
	restoreHook = func(stage string) error {
		if stage == "after-marker" {
			return sentinel
		}
		return nil
	}
	defer func() { restoreHook = nil }()

	acquireRestoreLocks(t, dataDir)
	if _, err := Restore(ctx, dataDir, snapDir, meta.ServiceID, false); !errors.Is(err, sentinel) {
		t.Fatalf("restore err = %v, want the injected stage failure", err)
	}
	if err := RequireNoRestore(dataDir); err == nil {
		t.Fatal("marker missing after post-marker failure")
	}
	targetEpoch := markerTargetEpoch(t, dataDir, meta.RecoveryEpoch, meta.ServiceID)

	restoreHook = nil
	result, err := Restore(ctx, dataDir, snapDir, meta.ServiceID, true)
	if err != nil {
		t.Fatal(err)
	}
	if result.RecoveryEpoch != targetEpoch {
		t.Errorf("resumed epoch = %q, want marker target %q", result.RecoveryEpoch, targetEpoch)
	}
	if labels := restoreLabels(t, livePath); !slices.Equal(labels, []string{"snap-row"}) {
		t.Errorf("labels = %v after resume, want snapshot contents", labels)
	}
	if got := len(restoreHistory(t, livePath)); got != 1 {
		t.Errorf("history rows = %d, want exactly 1", got)
	}
}
