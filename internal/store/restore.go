package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

// restoreHook, when set by in-package tests, is called at publication
// stages of a restore, in order: "before-marker" (staged database
// complete and synced, marker not yet published), "after-marker"
// (marker published and synced, live database not yet replaced),
// "after-sidecars" (old WAL/SHM sidecars removed, staged database not
// yet renamed), and "after-rename" (staged database renamed over the
// active file, not yet verified and marker not yet removed). A hook
// error aborts the restore leaving on-disk state as it stood at that
// stage; a hook may also terminate the process to model a crash there.
var restoreHook func(stage string) error

const (
	restoreMarkerName   = ".restore-in-progress"
	restoreMarkerFormat = "portemon-restore-v1"
	stagingDirPrefix    = ".restore-staging-"
)

// RestoreResult describes one completed restore operation.
type RestoreResult struct {
	ServiceID         string    `json:"service_id"`
	SourceEpoch       string    `json:"source_epoch"`
	RecoveryEpoch     string    `json:"recovery_epoch"`
	RecoveryDirectory string    `json:"recovery_directory"`
	RestoredAt        time.Time `json:"restored_at"`
}

// restoreMarker is the durable record of an interrupted restore. The
// service ID is stored in compact (hyphen-less) hex form; it is
// normalized back to canonical form when the marker is read.
type restoreMarker struct {
	Format            string `json:"format"`
	OperationID       string `json:"operation_id"`
	ServiceID         string `json:"service_id"`
	SourceEpoch       string `json:"source_epoch"`
	TargetEpoch       string `json:"target_epoch"`
	SnapshotSHA256    string `json:"snapshot_sha256"`
	SnapshotCreatedAt string `json:"snapshot_created_at"`
	RestoredAt        string `json:"restored_at"`
	TargetSchema      int    `json:"target_schema_version"`
	StagedSHA256      string `json:"staged_sha256"`
	StagedPath        string `json:"staged_path"`
	RecoveryDirectory string `json:"recovery_directory"`
	CreatedAt         string `json:"created_at"`
}

// restoreTarget is the recorded identity a restored database must
// match exactly. knownHash, when non-empty, is the SHA-256 the caller
// already computed over path with no intervening write to path, so
// the file is not re-read; it is still compared against stagedSHA.
// When empty, path is hashed during verification.
type restoreTarget struct {
	path              string
	serviceID         string
	targetEpoch       string
	sourceEpoch       string
	targetSchema      int
	stagedSHA         string
	snapshotSHA       string
	snapshotCreatedAt string
	restoredAt        string
	knownHash         string
}

// targetFromMarker builds the recorded target from a restore marker
// for the database at path (the live file or the retained staged file).
func targetFromMarker(marker restoreMarker, path string) restoreTarget {
	return restoreTarget{
		path:              path,
		serviceID:         marker.ServiceID,
		targetEpoch:       marker.TargetEpoch,
		sourceEpoch:       marker.SourceEpoch,
		targetSchema:      marker.TargetSchema,
		stagedSHA:         marker.StagedSHA256,
		snapshotSHA:       marker.SnapshotSHA256,
		snapshotCreatedAt: marker.SnapshotCreatedAt,
		restoredAt:        marker.RestoredAt,
	}
}

// targetFromManifest builds the restore target for a fresh restore
// from its snapshot manifest and staged result, for the database at
// path. The caller sets knownHash when it has already hashed path
// with no intervening write.
func targetFromManifest(manifest Manifest, path, targetEpoch string, targetSchema int, stagedSHA, restoredAt string) restoreTarget {
	return restoreTarget{
		path:              path,
		serviceID:         manifest.ServiceID,
		targetEpoch:       targetEpoch,
		sourceEpoch:       manifest.RecoveryEpoch,
		targetSchema:      targetSchema,
		stagedSHA:         stagedSHA,
		snapshotSHA:       manifest.DBSHA256,
		snapshotCreatedAt: manifest.CreatedAt,
		restoredAt:        restoredAt,
	}
}

// RequireNoRestore refuses when a restore marker exists in dataDir, in
// any form. Ordinary storage operations call it after acquiring their
// locks and before opening the database, so an interrupted restore
// always fails closed instead of starting against ambiguous state.
func RequireNoRestore(dataDir string) error {
	if _, err := os.Lstat(filepath.Join(dataDir, restoreMarkerName)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("store: inspect restore marker: %w", err)
	}
	return errors.New("store: restore in progress; resume or recover the recorded operation before using the database")
}

func runRestoreHook(stage string) error {
	if restoreHook == nil {
		return nil
	}
	if err := restoreHook(stage); err != nil {
		return fmt.Errorf("store: restore aborted at %s: %w", stage, err)
	}
	return nil
}

func isCanonicalUUID(value string) bool {
	parsed, err := uuid.Parse(value)
	return err == nil && parsed.String() == value && !parsed.IsZero()
}

func compactUUID(value string) string {
	return strings.ReplaceAll(value, "-", "")
}

func normalizeServiceID(value string) string {
	decoded, err := hex.DecodeString(value)
	if err != nil || len(decoded) != 16 || hex.EncodeToString(decoded) != value {
		return value
	}
	return value[0:8] + "-" + value[8:12] + "-" + value[12:16] + "-" + value[16:20] + "-" + value[20:32]
}

// Restore replaces the database in dataDir with a verified copy of the
// snapshot in snapshotDir, preserving service_id and installing one
// fresh recovery epoch with provenance. The caller must already hold
// the service and maintenance locks. With resume false a new operation
// is staged and published; with resume true the recorded operation in
// the restore marker is finished using its assigned target epoch.
func Restore(ctx context.Context, dataDir, snapshotDir, confirmServiceID string, resume bool) (RestoreResult, error) {
	if !filepath.IsAbs(dataDir) {
		return RestoreResult{}, errors.New("store: restore data directory must be an absolute path")
	}
	if !filepath.IsAbs(snapshotDir) {
		return RestoreResult{}, errors.New("store: restore snapshot directory must be an absolute path")
	}
	if !isCanonicalUUID(confirmServiceID) {
		return RestoreResult{}, errors.New("store: restore confirmation service ID is not a canonical UUID")
	}
	dataDir = filepath.Clean(dataDir)
	snapshotDir = filepath.Clean(snapshotDir)
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return RestoreResult{}, fmt.Errorf("store: create restore data directory: %w", err)
	}
	if resume {
		return resumeRestore(ctx, dataDir, snapshotDir, confirmServiceID)
	}
	return freshRestore(ctx, dataDir, snapshotDir, confirmServiceID)
}

// loadSnapshotSource validates one completed snapshot directory and its
// manifest, returning the manifest and the declared schema version.
func loadSnapshotSource(snapshotDir string, migrations []migration) (Manifest, int, error) {
	for _, name := range []string{"portemon.db", "manifest.json"} {
		info, err := os.Lstat(filepath.Join(snapshotDir, name))
		if err != nil {
			return Manifest{}, 0, fmt.Errorf("store: inspect snapshot %s: %w", name, err)
		}
		if !info.Mode().IsRegular() {
			return Manifest{}, 0, fmt.Errorf("store: snapshot %s is not a regular file", name)
		}
	}
	manifest, err := readManifest(snapshotDir)
	if err != nil {
		return Manifest{}, 0, err
	}
	declared, err := strconv.Atoi(manifest.SchemaVersion)
	if err != nil {
		return Manifest{}, 0, errors.New("store: snapshot manifest schema_version is invalid")
	}
	if declared > len(migrations) {
		return Manifest{}, 0, fmt.Errorf("store: snapshot schema version %d is newer than this binary supports (%d)", declared, len(migrations))
	}
	return manifest, declared, nil
}

// stageSnapshotCopy removes staging left by a restore that stopped
// before its marker, creates a fresh staging directory, copies the
// snapshot database into it, and proves the copy matches the manifest
// hash. On failure the new staging directory is removed before
// returning, matching the cleanup a failed fresh restore performs.
func stageSnapshotCopy(dataDir, snapshotDir string, manifest Manifest) (stagingDir, stagedPath string, err error) {
	stale, globErr := filepath.Glob(filepath.Join(dataDir, stagingDirPrefix+"*"))
	if globErr != nil {
		return "", "", fmt.Errorf("store: list stale restore staging directories: %w", globErr)
	}
	for _, dir := range stale {
		if removeErr := os.RemoveAll(dir); removeErr != nil {
			return "", "", fmt.Errorf("store: remove stale restore staging: %w", removeErr)
		}
	}

	stagingDir, err = os.MkdirTemp(dataDir, stagingDirPrefix+"*")
	if err != nil {
		return "", "", fmt.Errorf("store: create restore staging directory: %w", err)
	}
	stagedPath = filepath.Join(stagingDir, "portemon.db")
	fail := func(primary error) (string, string, error) {
		_ = os.RemoveAll(stagingDir)
		return "", "", primary
	}
	if err := copyFileSync(filepath.Join(snapshotDir, "portemon.db"), stagedPath); err != nil {
		return fail(err)
	}
	copiedHash, err := hashFile(stagedPath)
	if err != nil {
		return fail(err)
	}
	if copiedHash != manifest.DBSHA256 {
		return fail(errors.New("store: staged snapshot copy does not match the manifest hash"))
	}
	return stagingDir, stagedPath, nil
}

func freshRestore(ctx context.Context, dataDir, snapshotDir, confirmServiceID string) (RestoreResult, error) {
	if _, err := os.Lstat(filepath.Join(dataDir, restoreMarkerName)); err == nil {
		return RestoreResult{}, errors.New("store: a restore operation is already recorded; resume it instead of starting a new one")
	} else if !errors.Is(err, os.ErrNotExist) {
		return RestoreResult{}, fmt.Errorf("store: inspect restore marker: %w", err)
	}

	migrations, err := currentMigrations()
	if err != nil {
		return RestoreResult{}, err
	}
	manifest, declared, err := loadSnapshotSource(snapshotDir, migrations)
	if err != nil {
		return RestoreResult{}, err
	}
	if confirmServiceID != manifest.ServiceID {
		return RestoreResult{}, fmt.Errorf("store: confirmation service ID %s does not match snapshot service ID %s", confirmServiceID, manifest.ServiceID)
	}

	livePath := filepath.Join(dataDir, "portemon.db")
	if liveMeta, ok := existingLiveMeta(ctx, livePath); ok && liveMeta.ServiceID != manifest.ServiceID {
		return RestoreResult{}, fmt.Errorf("store: snapshot service ID %s does not match the service ID of the existing database %s", manifest.ServiceID, liveMeta.ServiceID)
	}
	carriedHistory := readLiveRestoreHistory(ctx, livePath)

	stagingDir, stagedPath, err := stageSnapshotCopy(dataDir, snapshotDir, manifest)
	if err != nil {
		return RestoreResult{}, err
	}
	markerPublished := false
	defer func() {
		if !markerPublished {
			_ = os.RemoveAll(stagingDir)
		}
	}()

	targetEpoch, restoredAt, err := stageRestoredDatabase(ctx, stagedPath, manifest, declared, migrations, carriedHistory)
	if err != nil {
		return RestoreResult{}, err
	}
	removeSidecars(stagedPath)
	if err := syncFile(stagedPath); err != nil {
		return RestoreResult{}, err
	}
	if err := syncDir(stagingDir); err != nil {
		return RestoreResult{}, err
	}
	// stagedHash is computed here, after staging is complete, and no
	// write to stagedPath occurs between this hash and the staged
	// verify below (the verify only opens the file read-only), so
	// the verify reuses it as knownHash instead of re-hashing the
	// staged file. The post-rename verify still hashes the live file.
	stagedHash, err := hashFile(stagedPath)
	if err != nil {
		return RestoreResult{}, err
	}
	stagedTarget := targetFromManifest(manifest, stagedPath, targetEpoch, len(migrations), stagedHash, restoredAt)
	stagedTarget.knownHash = stagedHash
	if err := verifyRestoredDatabase(ctx, stagedTarget); err != nil {
		return RestoreResult{}, err
	}

	if err := runRestoreHook("before-marker"); err != nil {
		return RestoreResult{}, err
	}

	operationID := newOperationID()
	recoveryDir, err := preserveLiveDatabase(ctx, dataDir, livePath, operationID)
	if err != nil {
		return RestoreResult{}, err
	}

	marker := restoreMarker{
		Format:            restoreMarkerFormat,
		OperationID:       operationID,
		ServiceID:         compactUUID(manifest.ServiceID),
		SourceEpoch:       manifest.RecoveryEpoch,
		TargetEpoch:       targetEpoch,
		SnapshotSHA256:    manifest.DBSHA256,
		SnapshotCreatedAt: manifest.CreatedAt,
		RestoredAt:        restoredAt,
		TargetSchema:      len(migrations),
		StagedSHA256:      stagedHash,
		StagedPath:        stagedPath,
		RecoveryDirectory: recoveryDir,
		CreatedAt:         time.Now().UTC().Format(time.RFC3339),
	}
	if err := publishMarker(dataDir, marker); err != nil {
		return RestoreResult{}, err
	}
	markerPublished = true

	if err := runRestoreHook("after-marker"); err != nil {
		return RestoreResult{}, err
	}
	if err := publishStagedDatabase(dataDir, stagedPath, livePath); err != nil {
		return RestoreResult{}, err
	}
	// No knownHash: the renamed live file is hashed here and
	// compared against the recorded stagedSHA.
	liveTarget := targetFromManifest(manifest, livePath, targetEpoch, len(migrations), stagedHash, restoredAt)
	if err := completeRestore(ctx, dataDir, liveTarget, stagingDir, restoreCleanupMarkerFirst, false); err != nil {
		return RestoreResult{}, err
	}
	restoredTime, err := time.Parse(time.RFC3339, restoredAt)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("store: parse restore timestamp: %w", err)
	}
	return RestoreResult{
		ServiceID:         manifest.ServiceID,
		SourceEpoch:       manifest.RecoveryEpoch,
		RecoveryEpoch:     targetEpoch,
		RecoveryDirectory: recoveryDir,
		RestoredAt:        restoredTime,
	}, nil
}

// stageRestoredDatabase migrates the staged copy forward and, in one
// transaction, installs the new recovery epoch and its provenance row.
// It returns the target epoch and the restore timestamp.
func stageRestoredDatabase(ctx context.Context, stagedPath string, manifest Manifest, declared int, migrations []migration, carriedHistory []restoreHistoryRow) (string, string, error) {
	db, err := Open(ctx, stagedPath)
	if err != nil {
		return "", "", fmt.Errorf("store: open staged database: %w", err)
	}
	fail := func(primary error) (string, string, error) {
		if closeErr := db.Close(); closeErr != nil {
			return "", "", fmt.Errorf("%w (close: %w)", primary, closeErr)
		}
		return "", "", primary
	}

	applied, err := appliedVersions(ctx, db)
	if err != nil {
		return fail(err)
	}
	if err := verifyMigrationPrefix(applied, migrations, declared); err != nil {
		return fail(err)
	}
	if err := checkDB(ctx, db, false); err != nil {
		return fail(err)
	}
	meta, err := readMeta(ctx, db, false)
	if err != nil {
		return fail(err)
	}
	if meta.ServiceID != manifest.ServiceID || meta.RecoveryEpoch != manifest.RecoveryEpoch || meta.SchemaVersion != declared {
		return fail(fmt.Errorf("store: staged database metadata %+v does not match the snapshot manifest", meta))
	}

	if err := Migrate(ctx, db); err != nil {
		return fail(err)
	}

	targetEpoch := uuid.New().String()
	for targetEpoch == manifest.RecoveryEpoch {
		targetEpoch = uuid.New().String()
	}
	restoredAt := time.Now().UTC().Format(time.RFC3339)
	err = Write(ctx, db, func(tx *sql.Tx) error {
		if _, execErr := tx.ExecContext(ctx, "UPDATE server_meta SET recovery_epoch = ? WHERE singleton = 1", targetEpoch); execErr != nil {
			return execErr
		}
		for _, row := range carriedHistory {
			if row.TargetEpoch == targetEpoch {
				continue
			}
			if _, execErr := tx.ExecContext(ctx,
				"INSERT INTO restore_history (source_epoch, target_epoch, snapshot_created_at, restored_at, snapshot_sha256) SELECT ?, ?, ?, ?, ? WHERE NOT EXISTS (SELECT 1 FROM restore_history WHERE target_epoch = ?)",
				row.SourceEpoch, row.TargetEpoch, row.SnapshotCreatedAt, row.RestoredAt, row.SnapshotSHA256, row.TargetEpoch); execErr != nil {
				return execErr
			}
		}
		_, execErr := tx.ExecContext(ctx,
			"INSERT INTO restore_history (source_epoch, target_epoch, snapshot_created_at, restored_at, snapshot_sha256) VALUES (?, ?, ?, ?, ?)",
			manifest.RecoveryEpoch, targetEpoch, manifest.CreatedAt, restoredAt, manifest.DBSHA256)
		return execErr
	})
	if err != nil {
		return fail(fmt.Errorf("store: record recovery epoch: %w", err))
	}
	if err := checkDB(ctx, db, true); err != nil {
		return fail(err)
	}
	var busy, logFrames, checkpointed int
	if err := db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
		return fail(fmt.Errorf("store: checkpoint staged database: %w", err))
	}
	if err := db.Close(); err != nil {
		return "", "", fmt.Errorf("store: close staged database: %w", err)
	}
	return targetEpoch, restoredAt, nil
}

// restoreCleanupOrder selects the marker/staging removal order at
// the tail of a completed restore. The orders are load-bearing and
// differ per call site: a fresh restore removes the marker before
// staging, a resumed restore removes staging before the marker.
type restoreCleanupOrder int

const (
	restoreCleanupMarkerFirst restoreCleanupOrder = iota
	restoreCleanupStagingFirst
)

// completeRestore finishes a restore whose database has been
// published at target.path: it verifies the restored target (unless
// alreadyVerified, for a caller that has just verified it as a gate
// and must fall through on verification failure while still reporting
// cleanup failures), syncs the file and data directory, then removes
// the marker and staging directory in the caller's order, syncing
// the data directory after each removal the fresh order performs and
// once at the end for the staging-first order.
func completeRestore(ctx context.Context, dataDir string, target restoreTarget, stagingDir string, order restoreCleanupOrder, alreadyVerified bool) error {
	if !alreadyVerified {
		if err := verifyRestoredDatabase(ctx, target); err != nil {
			return err
		}
	}
	if err := syncFile(target.path); err != nil {
		return err
	}
	if err := syncDir(dataDir); err != nil {
		return err
	}
	removeMarker := func() error {
		if err := os.Remove(filepath.Join(dataDir, restoreMarkerName)); err != nil {
			return fmt.Errorf("store: remove restore marker: %w", err)
		}
		return nil
	}
	removeStaging := func() error {
		if err := os.RemoveAll(stagingDir); err != nil {
			return fmt.Errorf("store: remove restore staging: %w", err)
		}
		return nil
	}
	if order == restoreCleanupMarkerFirst {
		if err := removeMarker(); err != nil {
			return err
		}
		if err := syncDir(dataDir); err != nil {
			return err
		}
		if err := removeStaging(); err != nil {
			return err
		}
		return syncDir(dataDir)
	}
	if err := removeStaging(); err != nil {
		return err
	}
	if err := removeMarker(); err != nil {
		return err
	}
	return syncDir(dataDir)
}

// verifyRestoredDatabase proves one database file is exactly the
// recorded restore target: digest, integrity, current schema, durable
// identity, and the single matching provenance row. It opens the file
// once and runs physicalCheck and readMeta on that handle.
func verifyRestoredDatabase(ctx context.Context, target restoreTarget) (err error) {
	hash := target.knownHash
	if hash == "" {
		hash, err = hashFile(target.path)
		if err != nil {
			return err
		}
	}
	if hash != target.stagedSHA {
		return errors.New("store: database digest does not match the recorded restore target")
	}
	db, err := openReadOnly(ctx, target.path)
	if err != nil {
		return fmt.Errorf("store: open restored database: %w", err)
	}
	// Named-err deferred closes, as in integrityCheck: a close
	// failure is reported only when the verification itself passed.
	defer func() {
		if closeErr := db.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("store: close restored database: %w", closeErr)
		}
	}()
	if err := physicalCheck(ctx, db); err != nil {
		return err
	}
	meta, err := readMeta(ctx, db, true)
	if err != nil {
		return err
	}
	if meta.ServiceID != target.serviceID || meta.RecoveryEpoch != target.targetEpoch || meta.SchemaVersion != target.targetSchema {
		return fmt.Errorf("store: restored identity %+v does not match the recorded target", meta)
	}
	rows, err := db.QueryContext(ctx,
		"SELECT source_epoch, snapshot_created_at, restored_at, snapshot_sha256 FROM restore_history WHERE target_epoch = ?",
		target.targetEpoch)
	if err != nil {
		return fmt.Errorf("store: read restore history: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("store: read restore history close: %w", closeErr)
		}
	}()
	count := 0
	for rows.Next() {
		count++
		var gotSource, gotCreated, gotRestored, gotHash string
		if scanErr := rows.Scan(&gotSource, &gotCreated, &gotRestored, &gotHash); scanErr != nil {
			return fmt.Errorf("store: scan restore history: %w", scanErr)
		}
		if gotSource != target.sourceEpoch || gotCreated != target.snapshotCreatedAt || gotRestored != target.restoredAt || gotHash != target.snapshotSHA {
			return errors.New("store: restore history row does not match the recorded operation")
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: read restore history rows: %w", err)
	}
	if count != 1 {
		return fmt.Errorf("store: restore history has %d rows for the target epoch, want exactly 1", count)
	}
	return nil
}

type restoreHistoryRow struct {
	SourceEpoch       string
	TargetEpoch       string
	SnapshotCreatedAt string
	RestoredAt        string
	SnapshotSHA256    string
}

// readLiveRestoreHistory returns the existing database's restore
// provenance rows, best effort: a missing or unreadable history table
// yields no rows. Rows are carried into a restored database (deduped
// by target epoch) so provenance survives restoring an older snapshot.
func readLiveRestoreHistory(ctx context.Context, livePath string) []restoreHistoryRow {
	if _, err := os.Lstat(livePath); err != nil {
		return nil
	}
	db, err := openReadOnly(ctx, livePath)
	if err != nil {
		return nil
	}
	// Best effort by contract (see doc comment): this helper has no
	// error return, so rows/db close failures are discarded rather
	// than reported, unlike the strict named-err close in
	// verifyRestoredDatabase. An unreadable history yields no rows.
	defer func() { _ = db.Close() }()
	rows, err := db.QueryContext(ctx, "SELECT source_epoch, target_epoch, snapshot_created_at, restored_at, snapshot_sha256 FROM restore_history ORDER BY id")
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []restoreHistoryRow
	for rows.Next() {
		var row restoreHistoryRow
		if scanErr := rows.Scan(&row.SourceEpoch, &row.TargetEpoch, &row.SnapshotCreatedAt, &row.RestoredAt, &row.SnapshotSHA256); scanErr != nil {
			return nil
		}
		out = append(out, row)
	}
	if rows.Err() != nil {
		return nil
	}
	return out
}

// existingLiveMeta reports the durable identity of the live database
// when it can be read; an unreadable live database reports false and
// is preserved verbatim by the recovery-copy step instead.
func existingLiveMeta(ctx context.Context, livePath string) (Meta, bool) {
	if _, err := os.Lstat(livePath); err != nil {
		return Meta{}, false
	}
	meta, err := verifySnapshotDB(ctx, livePath)
	if err != nil {
		return Meta{}, false
	}
	return meta, true
}

// makeRecoveryDir creates dir under root and syncs both directories,
// so the new recovery directory entry is durable before use.
func makeRecoveryDir(dir, root string) error {
	if err := os.Mkdir(dir, 0o700); err != nil {
		return fmt.Errorf("store: create recovery copy directory: %w", err)
	}
	return syncDirs(dir, root)
}

// preserveLiveDatabase retains the pre-restore database under
// recovery/<operationID>, preferring a consistent snapshot and falling
// back to exact copies of the database and sidecar files. A snapshot
// failure is reported (wrapped with the fallback error) if the
// fallback also fails; a successful fallback still succeeds.
func preserveLiveDatabase(ctx context.Context, dataDir, livePath, operationID string) (string, error) {
	recoveryRoot := filepath.Join(dataDir, "recovery")
	if err := os.MkdirAll(recoveryRoot, 0o700); err != nil {
		return "", fmt.Errorf("store: create recovery directory: %w", err)
	}
	recoveryDir := filepath.Join(recoveryRoot, operationID)
	if _, err := os.Lstat(livePath); errors.Is(err, os.ErrNotExist) {
		if err := makeRecoveryDir(recoveryDir, recoveryRoot); err != nil {
			return "", err
		}
		return recoveryDir, nil
	}
	snapshotErr := Snapshot(ctx, livePath, recoveryDir, "")
	if snapshotErr == nil {
		return recoveryDir, nil
	}
	fallbackErr := func() error {
		if err := makeRecoveryDir(recoveryDir, recoveryRoot); err != nil {
			return err
		}
		for _, suffix := range []string{"", "-wal", "-shm"} {
			src := livePath + suffix
			info, statErr := os.Lstat(src)
			if statErr != nil {
				if errors.Is(statErr, os.ErrNotExist) {
					continue
				}
				return fmt.Errorf("store: inspect live %s for recovery copy: %w", filepath.Base(src), statErr)
			}
			if !info.Mode().IsRegular() {
				continue
			}
			if err := copyFileSync(src, filepath.Join(recoveryDir, filepath.Base(src))); err != nil {
				return err
			}
		}
		unverified := filepath.Join(recoveryDir, "UNVERIFIED")
		if err := writeSyncFile(unverified, []byte("Unverified copy of the pre-restore database files.\n"), 0o600, "label unverified recovery copy", "label unverified recovery copy", filepath.Base(unverified)); err != nil {
			return err
		}
		return syncDirs(recoveryDir, recoveryRoot)
	}()
	if fallbackErr != nil {
		return "", fmt.Errorf("store: unverified recovery copy: %w (verified snapshot: %w)", fallbackErr, snapshotErr)
	}
	return recoveryDir, nil
}

func publishMarker(dataDir string, marker restoreMarker) error {
	data, err := json.Marshal(marker)
	if err != nil {
		return fmt.Errorf("store: marshal restore marker: %w", err)
	}
	tmpPath := filepath.Join(dataDir, restoreMarkerName+".tmp-"+marker.OperationID)
	if err := writeSyncFile(tmpPath, append(data, '\n'), 0o600, "create restore marker", "write restore marker", "restore marker"); err != nil {
		return err
	}
	finalPath := filepath.Join(dataDir, restoreMarkerName)
	if _, err := os.Lstat(finalPath); err == nil {
		return errors.New("store: a restore operation is already recorded; resume it instead of starting a new one")
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		return fmt.Errorf("store: publish restore marker: %w", err)
	}
	return syncDir(dataDir)
}

// publishStagedDatabase removes the old sidecars and atomically renames
// the staged database over the active file. Hooks run at the
// after-sidecars and after-rename stages.
func publishStagedDatabase(dataDir, stagedPath, livePath string) error {
	removeSidecars(livePath)
	if err := syncDir(dataDir); err != nil {
		return err
	}
	if err := runRestoreHook("after-sidecars"); err != nil {
		return err
	}
	if err := os.Rename(stagedPath, livePath); err != nil {
		return fmt.Errorf("store: publish restored database: %w", err)
	}
	if err := syncDir(dataDir); err != nil {
		return err
	}
	if err := syncFile(livePath); err != nil {
		return err
	}
	return runRestoreHook("after-rename")
}

func removeSidecars(dbPath string) {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		_ = os.Remove(dbPath + suffix)
	}
}

func resumeRestore(ctx context.Context, dataDir, snapshotDir, confirmServiceID string) (RestoreResult, error) {
	marker, err := readRestoreMarker(dataDir)
	if err != nil {
		return RestoreResult{}, err
	}
	migrations, err := currentMigrations()
	if err != nil {
		return RestoreResult{}, err
	}
	if marker.TargetSchema != len(migrations) {
		return RestoreResult{}, fmt.Errorf("store: recorded restore targets schema %d but this binary supports %d; resume with the recorded release", marker.TargetSchema, len(migrations))
	}
	if confirmServiceID != marker.ServiceID {
		return RestoreResult{}, errors.New("store: resume confirmation does not match the recorded operation service ID")
	}
	manifest, _, err := loadSnapshotSource(snapshotDir, migrations)
	if err != nil {
		return RestoreResult{}, err
	}
	sourceHash, err := hashFile(filepath.Join(snapshotDir, "portemon.db"))
	if err != nil {
		return RestoreResult{}, err
	}
	if manifest.ServiceID != marker.ServiceID || manifest.RecoveryEpoch != marker.SourceEpoch ||
		manifest.CreatedAt != marker.SnapshotCreatedAt || manifest.DBSHA256 != marker.SnapshotSHA256 ||
		sourceHash != marker.SnapshotSHA256 {
		return RestoreResult{}, errors.New("store: supplied snapshot does not match the recorded restore operation")
	}
	restoredTime, err := time.Parse(time.RFC3339, marker.RestoredAt)
	if err != nil {
		return RestoreResult{}, fmt.Errorf("store: parse recorded restore timestamp: %w", err)
	}
	result := RestoreResult{
		ServiceID:         marker.ServiceID,
		SourceEpoch:       marker.SourceEpoch,
		RecoveryEpoch:     marker.TargetEpoch,
		RecoveryDirectory: marker.RecoveryDirectory,
		RestoredAt:        restoredTime,
	}
	livePath := filepath.Join(dataDir, "portemon.db")

	// Publication may already have happened before the interruption:
	// if the installed database is exactly the recorded target, only
	// marker cleanup remains.
	liveTarget := targetFromMarker(marker, livePath)
	if _, statErr := os.Lstat(livePath); statErr == nil {
		if verifyErr := verifyRestoredDatabase(ctx, liveTarget); verifyErr == nil {
			if err := completeRestore(ctx, dataDir, liveTarget, filepath.Dir(marker.StagedPath), restoreCleanupStagingFirst, true); err != nil {
				return RestoreResult{}, err
			}
			return result, nil
		}
	}

	// Otherwise the retained staged database must still be exactly the
	// recorded target; publish it without minting a second epoch.
	info, statErr := os.Lstat(marker.StagedPath)
	if statErr != nil || !info.Mode().IsRegular() {
		return RestoreResult{}, errors.New("store: recorded restore cannot resume: neither the installed database nor the staged database matches the marker; marker and recovery material retained")
	}
	if err := verifyRestoredDatabase(ctx, targetFromMarker(marker, marker.StagedPath)); err != nil {
		return RestoreResult{}, fmt.Errorf("store: recorded restore cannot resume: %w; marker and recovery material retained", err)
	}
	if marker.RecoveryDirectory != "" {
		if _, err := os.Lstat(marker.RecoveryDirectory); err != nil {
			return RestoreResult{}, fmt.Errorf("store: recorded restore recovery copy is missing: %w; marker retained", err)
		}
	}
	if err := publishStagedDatabase(dataDir, marker.StagedPath, livePath); err != nil {
		return RestoreResult{}, err
	}
	if err := completeRestore(ctx, dataDir, liveTarget, filepath.Dir(marker.StagedPath), restoreCleanupStagingFirst, false); err != nil {
		return RestoreResult{}, err
	}
	return result, nil
}

func readRestoreMarker(dataDir string) (restoreMarker, error) {
	data, err := os.ReadFile(filepath.Join(dataDir, restoreMarkerName)) // #nosec G304 -- path is constructed under the data directory
	if err != nil {
		return restoreMarker{}, fmt.Errorf("store: read restore marker: %w", err)
	}
	var marker restoreMarker
	if err := json.Unmarshal(data, &marker); err != nil {
		return restoreMarker{}, fmt.Errorf("store: restore marker is not interpretable; marker retained: %w", err)
	}
	if marker.Format != restoreMarkerFormat || marker.OperationID == "" {
		return restoreMarker{}, errors.New("store: restore marker is not interpretable; marker retained")
	}
	marker.ServiceID = normalizeServiceID(marker.ServiceID)
	for _, value := range []string{marker.ServiceID, marker.SourceEpoch, marker.TargetEpoch} {
		if !isCanonicalUUID(value) {
			return restoreMarker{}, errors.New("store: restore marker contains a non-canonical UUID; marker retained")
		}
	}
	if marker.SourceEpoch == marker.TargetEpoch {
		return restoreMarker{}, errors.New("store: restore marker target epoch equals its source epoch; marker retained")
	}
	if !isSHA256Hex(marker.SnapshotSHA256) || !isSHA256Hex(marker.StagedSHA256) {
		return restoreMarker{}, errors.New("store: restore marker contains an invalid digest; marker retained")
	}
	if marker.TargetSchema < 1 {
		return restoreMarker{}, errors.New("store: restore marker target schema is invalid; marker retained")
	}
	if _, err := time.Parse(time.RFC3339, marker.RestoredAt); err != nil {
		return restoreMarker{}, errors.New("store: restore marker timestamp is invalid; marker retained")
	}
	for _, path := range []string{marker.StagedPath, marker.RecoveryDirectory} {
		if path == "" {
			continue
		}
		if !filepath.IsAbs(path) || !pathWithin(dataDir, path) {
			return restoreMarker{}, errors.New("store: restore marker path escapes the data directory; marker retained")
		}
	}
	if marker.StagedPath == "" {
		return restoreMarker{}, errors.New("store: restore marker has no staged database path; marker retained")
	}
	return marker, nil
}

func pathWithin(root, path string) bool {
	rel, err := filepath.Rel(root, filepath.Clean(path))
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func newOperationID() string {
	var random [8]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "restore-" + time.Now().UTC().Format("20060102T150405Z")
	}
	return fmt.Sprintf("restore-%s-%s", time.Now().UTC().Format("20060102T150405Z"), hex.EncodeToString(random[:]))
}

func copyFileSync(src, dst string) error {
	in, err := os.Open(src) // #nosec G304 -- restore paths are validated by the caller
	if err != nil {
		return fmt.Errorf("store: open %s for restore copy: %w", filepath.Base(src), err)
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- destination is constructed under the data directory
	if err != nil {
		return joinClose(err, in.Close(), "create restore copy")
	}
	if _, err := io.Copy(out, in); err != nil {
		if closeErr := out.Close(); closeErr != nil {
			return joinClose(err, closeErr, "copy restore file")
		}
		_ = in.Close()
		return fmt.Errorf("store: copy restore file: %w", err)
	}
	if err := in.Close(); err != nil {
		_ = out.Close()
		return fmt.Errorf("store: close restore source: %w", err)
	}
	return syncOpened(out, "restore copy")
}
