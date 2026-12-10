package store

import (
	"context"
	"crypto/sha256"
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
func Snapshot(ctx context.Context, dbPath, outputDir, serverCommit string) error {
	return snapshot(ctx, dbPath, outputDir, serverCommit)
}

func snapshot(ctx context.Context, dbPath, outputDir, serverCommit string) (err error) {
	if outputDir == "" {
		return errors.New("store: snapshot output directory is required")
	}
	if _, statErr := os.Lstat(outputDir); statErr == nil {
		return fmt.Errorf("store: snapshot output %q already exists", outputDir)
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("store: inspect snapshot output: %w", statErr)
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

	// Copy with VACUUM INTO from a read-only source connection. The
	// live database and its WAL files are never copied directly.
	stagedDB := filepath.Join(staging, "portemon.db")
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
	if err = os.Chmod(stagedDB, 0o600); err != nil {
		return fmt.Errorf("store: snapshot database permissions: %w", err)
	}
	if err = syncFile(stagedDB); err != nil {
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
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		return fmt.Errorf("store: marshal snapshot manifest: %w", err)
	}
	manifestPath := filepath.Join(staging, "manifest.json")
	if err := os.WriteFile(manifestPath, append(manifestBytes, '\n'), 0o600); err != nil {
		return fmt.Errorf("store: write snapshot manifest: %w", err)
	}
	if err := syncFile(manifestPath); err != nil {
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
	if _, statErr := os.Lstat(absOutput); statErr == nil {
		return fmt.Errorf("store: snapshot output %q already exists", outputDir)
	}
	if err := os.Rename(staging, absOutput); err != nil {
		return fmt.Errorf("store: publish snapshot: %w", err)
	}
	published = true
	if err := syncDir(parent); err != nil {
		return fmt.Errorf("store: sync snapshot parent directory: %w", err)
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
	if err := json.Unmarshal(data, &manifest); err != nil {
		return Manifest{}, fmt.Errorf("store: parse snapshot manifest: %w", err)
	}
	if manifest.Format != SnapshotFormat {
		return Manifest{}, fmt.Errorf("store: snapshot manifest format %q is not supported", manifest.Format)
	}
	for _, value := range []string{manifest.ServiceID, manifest.RecoveryEpoch} {
		parsed, err := uuid.Parse(value)
		if err != nil || parsed.String() != value || parsed.IsZero() {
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
	if len(value) != 64 {
		return false
	}
	for _, c := range value {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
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

func syncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0) // #nosec G304 -- path is a server-generated snapshot file
	if err != nil {
		return fmt.Errorf("store: open %s for sync: %w", filepath.Base(path), err)
	}
	if syncErr := f.Sync(); syncErr != nil {
		if closeErr := f.Close(); closeErr != nil {
			return fmt.Errorf("store: sync %s: %w (close: %w)", filepath.Base(path), syncErr, closeErr)
		}
		return fmt.Errorf("store: sync %s: %w", filepath.Base(path), syncErr)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("store: close %s: %w", filepath.Base(path), err)
	}
	return nil
}

func syncDir(path string) error {
	f, err := os.Open(path) // #nosec G304 -- path is a server-generated snapshot directory
	if err != nil {
		return fmt.Errorf("store: open directory for sync: %w", err)
	}
	if syncErr := f.Sync(); syncErr != nil {
		if closeErr := f.Close(); closeErr != nil {
			return fmt.Errorf("store: sync directory: %w (close: %w)", syncErr, closeErr)
		}
		return fmt.Errorf("store: sync directory: %w", syncErr)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("store: close directory: %w", err)
	}
	return nil
}
