package store

import (
	"context"
	"crypto/sha256"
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
)

// SnapshotFormat identifies the on-disk snapshot layout.
const SnapshotFormat = "portemon-backup-v1"

// Manifest is the snapshot metadata file. Field order is part of the
// format. SchemaVersion is a decimal string.
type Manifest struct {
	Format        string `json:"format"`
	ServiceID     string `json:"service_id"`
	RecoveryEpoch string `json:"recovery_epoch"`
	SchemaVersion string `json:"schema_version"`
	CreatedAt     string `json:"created_at"`
	ServerCommit  string `json:"server_commit"`
	DBSHA256      string `json:"db_sha256"`
}

// snapshotHook, when set by in-package tests, runs just before the
// staging directory is published.
var snapshotHook func() error

// Snapshot creates a consistent, verified snapshot of the database at
// dbPath and publishes it at outputDir, which must not already exist:
// the directory contains portemon.db and manifest.json. Publication is
// by rename from a private staging sibling; failure never leaves a
// completed-looking directory behind.
func Snapshot(ctx context.Context, dbPath, outputDir, serverCommit string) (err error) {
	if outputDir == "" {
		return errors.New("store: snapshot output directory is required")
	}
	if err := ensureAbsent(outputDir, outputDir); err != nil {
		return err
	}
	absOutput, err := filepath.Abs(outputDir)
	if err != nil {
		return fmt.Errorf("store: resolve snapshot output: %w", err)
	}
	parent := filepath.Dir(absOutput)
	staging, err := os.MkdirTemp(parent, ".snapshot-staging-*")
	if err != nil {
		return fmt.Errorf("store: create snapshot staging directory: %w", err)
	}
	published := false
	defer func() {
		if !published {
			if removeErr := os.RemoveAll(staging); removeErr != nil && err == nil {
				err = fmt.Errorf("store: remove snapshot staging directory: %w", removeErr)
			}
		}
	}()

	stagedDB := filepath.Join(staging, "portemon.db")
	if err := vacuumCopy(ctx, dbPath, stagedDB); err != nil {
		return err
	}

	// Verify the destination copy and read its metadata; the manifest
	// is never derived from live state after the copy.
	meta, err := verifySnapshotDB(ctx, stagedDB)
	if err != nil {
		return err
	}
	hash, err := hashFile(stagedDB)
	if err != nil {
		return err
	}
	manifest := Manifest{
		Format:        SnapshotFormat,
		ServiceID:     meta.ServiceID,
		RecoveryEpoch: meta.RecoveryEpoch,
		SchemaVersion: strconv.Itoa(meta.SchemaVersion),
		CreatedAt:     time.Now().UTC().Format(time.RFC3339),
		ServerCommit:  serverCommit,
		DBSHA256:      hash,
	}
	if err := writeManifest(staging, manifest); err != nil {
		return err
	}
	if err := syncDir(staging); err != nil {
		return err
	}
	if snapshotHook != nil {
		if err := snapshotHook(); err != nil {
			return fmt.Errorf("store: snapshot aborted before publication: %w", err)
		}
	}
	if err := publishDir(staging, absOutput, outputDir); err != nil {
		return err
	}
	published = true
	if err := syncDir(parent); err != nil {
		return fmt.Errorf("store: sync snapshot parent directory: %w", err)
	}
	return nil
}

// ensureAbsent reports an error if path exists. displayPath is the
// path quoted in the already-exists error, preserving the caller's
// original outputDir spelling when path is its absolute form.
func ensureAbsent(path, displayPath string) error {
	if _, statErr := os.Lstat(path); statErr == nil {
		return fmt.Errorf("store: snapshot output %q already exists", displayPath)
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("store: inspect snapshot output: %w", statErr)
	}
	return nil
}

// vacuumCopy copies the live database with VACUUM INTO from a
// read-only source connection. The live database and its WAL files
// are never copied directly.
func vacuumCopy(ctx context.Context, dbPath, stagedDB string) error {
	src, err := openReadOnly(ctx, dbPath)
	if err != nil {
		return fmt.Errorf("store: snapshot source: %w", err)
	}
	vacuum := "VACUUM INTO '" + strings.ReplaceAll(stagedDB, "'", "''") + "'" // #nosec G202 -- VACUUM INTO cannot bind parameters; the destination is a server-generated staging path with quotes escaped
	_, vacuumErr := src.ExecContext(ctx, vacuum)
	closeErr := src.Close()
	if vacuumErr != nil {
		return fmt.Errorf("store: snapshot copy: %w", vacuumErr)
	}
	if closeErr != nil {
		return fmt.Errorf("store: close snapshot source: %w", closeErr)
	}
	if err := os.Chmod(stagedDB, 0o600); err != nil {
		return fmt.Errorf("store: snapshot database permissions: %w", err)
	}
	if err := syncFile(stagedDB); err != nil {
		return err
	}
	return nil
}

func writeManifest(staging string, m Manifest) error {
	manifestBytes, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("store: marshal snapshot manifest: %w", err)
	}
	manifestPath := filepath.Join(staging, "manifest.json")
	return writeSyncFile(manifestPath, append(manifestBytes, '\n'), 0o600, "write snapshot manifest", "write snapshot manifest", filepath.Base(manifestPath))
}

func publishDir(staging, absOutput, outputDir string) error {
	if err := ensureAbsent(absOutput, outputDir); err != nil {
		return err
	}
	if err := os.Rename(staging, absOutput); err != nil {
		return fmt.Errorf("store: publish snapshot: %w", err)
	}
	return nil
}

func verifySnapshotDB(ctx context.Context, path string) (Meta, error) {
	db, openErr := openReadOnly(ctx, path)
	if openErr != nil {
		return Meta{}, fmt.Errorf("store: verify snapshot database: %w", openErr)
	}
	closeWithErr := func(primary error) (Meta, error) {
		if closeErr := db.Close(); closeErr != nil {
			return Meta{}, fmt.Errorf("%w (close: %w)", primary, closeErr)
		}
		return Meta{}, primary
	}
	if checkErr := physicalCheck(ctx, db); checkErr != nil {
		return closeWithErr(checkErr)
	}
	meta, readErr := readMeta(ctx, db, false)
	if readErr != nil {
		return closeWithErr(fmt.Errorf("store: verify snapshot metadata: %w", readErr))
	}
	if closeErr := db.Close(); closeErr != nil {
		return Meta{}, fmt.Errorf("store: close snapshot database: %w", closeErr)
	}
	return meta, nil
}

// parseManifest decodes and validates one snapshot manifest document.
// The wire shape is unchanged; validation rejects malformed metadata
// before any database bytes are trusted.
func parseManifest(data []byte) (Manifest, error) {
	var manifest Manifest
	if err := json.Unmarshal(data, &manifest, json.RejectUnknownMembers(true)); err != nil {
		return Manifest{}, fmt.Errorf("store: parse snapshot manifest: %w", err)
	}
	if manifest.Format != SnapshotFormat {
		return Manifest{}, fmt.Errorf("store: snapshot manifest format %q is not supported", manifest.Format)
	}
	for _, value := range []string{manifest.ServiceID, manifest.RecoveryEpoch} {
		if !isCanonicalUUID(value) {
			return Manifest{}, errors.New("store: snapshot manifest contains a non-canonical UUID")
		}
	}
	version, err := strconv.Atoi(manifest.SchemaVersion)
	if err != nil || version < 1 || strconv.Itoa(version) != manifest.SchemaVersion {
		return Manifest{}, errors.New("store: snapshot manifest schema_version is invalid")
	}
	if _, err := time.Parse(time.RFC3339, manifest.CreatedAt); err != nil {
		return Manifest{}, errors.New("store: snapshot manifest created_at is invalid")
	}
	if !isSHA256Hex(manifest.DBSHA256) {
		return Manifest{}, errors.New("store: snapshot manifest db_sha256 is invalid")
	}
	return manifest, nil
}

func readManifest(snapshotDir string) (Manifest, error) {
	data, err := os.ReadFile(filepath.Join(snapshotDir, "manifest.json")) // #nosec G304 -- path is the operator-supplied snapshot directory
	if err != nil {
		return Manifest{}, fmt.Errorf("store: read snapshot manifest: %w", err)
	}
	return parseManifest(data)
}

func isSHA256Hex(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 32
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path) // #nosec G304 -- path is the server-generated staging snapshot
	if err != nil {
		return "", fmt.Errorf("store: open snapshot database for hashing: %w", err)
	}
	h := sha256.New()
	if _, copyErr := io.Copy(h, f); copyErr != nil {
		if closeErr := f.Close(); closeErr != nil {
			return "", fmt.Errorf("store: hash snapshot database: %w (close: %w)", copyErr, closeErr)
		}
		return "", fmt.Errorf("store: hash snapshot database: %w", copyErr)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("store: close snapshot database: %w", err)
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// joinClose wraps primary with the "store: <ctx>:" prefix, adding a
// dual "(close: %w)" wrap when a companion close also failed.
func joinClose(primary, closeErr error, ctx string) error {
	if closeErr != nil {
		return fmt.Errorf("store: %s: %w (close: %w)", ctx, primary, closeErr)
	}
	return fmt.Errorf("store: %s: %w", ctx, primary)
}

// syncOpened syncs and closes an already-open file, reporting sync
// failures (dual-wrapped with any close failure) and close failures
// against what.
func syncOpened(f *os.File, what string) error {
	if syncErr := f.Sync(); syncErr != nil {
		return joinClose(syncErr, f.Close(), "sync "+what)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("store: close %s: %w", what, err)
	}
	return nil
}

// writeSyncFile creates path with O_EXCL, writes data, then syncs and
// closes it. openLabel is the "store:"-less prefix for a create
// failure, writeLabel for a write failure (dual-wrapped with any
// close failure), and syncWhat names the file for sync/close errors.
// Labels are caller-supplied because the historic call sites report
// these failures under different prefixes (for example os.WriteFile
// lumped create and write under its write label).
func writeSyncFile(path string, data []byte, perm os.FileMode, openLabel, writeLabel, syncWhat string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm) // #nosec G304 -- path is a server-generated snapshot or restore file
	if err != nil {
		return fmt.Errorf("store: %s: %w", openLabel, err)
	}
	if _, err := f.Write(data); err != nil {
		return joinClose(err, f.Close(), writeLabel)
	}
	return syncOpened(f, syncWhat)
}

func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0) // #nosec G304 -- path is a server-generated snapshot file
	if err != nil {
		return fmt.Errorf("store: open %s for sync: %w", filepath.Base(path), err)
	}
	return syncOpened(f, filepath.Base(path))
}

func syncDir(path string) error {
	f, err := os.Open(path) // #nosec G304 -- path is a server-generated snapshot directory
	if err != nil {
		return fmt.Errorf("store: open directory for sync: %w", err)
	}
	return syncOpened(f, "directory")
}

func syncDirs(dirs ...string) error {
	for _, dir := range dirs {
		if err := syncDir(dir); err != nil {
			return err
		}
	}
	return nil
}
