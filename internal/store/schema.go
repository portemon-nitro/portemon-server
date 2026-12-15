package store

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"

	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

// currentSchemaVersion is the only schema version this binary
// implements. It is stamped into the database header as
// PRAGMA user_version by Init and verified on every open-for-use
// path: the service has not shipped, so a database stamped with
// any other version is not migrated in place — it is refused and
// must be recreated with init.
const currentSchemaVersion = 1

// schemaSQL is the complete database definition, applied whole by
// Init. There is no migration chain: the service has not shipped,
// so schema evolution edits this file directly and bumps
// currentSchemaVersion.
//
//go:embed schema.sql
var schemaSQL string

// Meta is the durable server identity stored in the database.
type Meta struct {
	ServiceID     string
	RecoveryEpoch string
	// SchemaVersion is the database's stamped schema version. On
	// success it always equals currentSchemaVersion.
	SchemaVersion int
}

// Init initializes a freshly created, empty database: it applies
// the embedded schema, inserts the generated server identity, and
// stamps the schema version, all in one transaction. It refuses a
// database that already carries a schema.
func Init(ctx context.Context, db *sql.DB) error {
	if err := ensureUninitialized(ctx, db); err != nil {
		return err
	}
	serviceID := uuid.New()
	recoveryEpoch := uuid.New()
	err := Write(ctx, db, func(tx *sql.Tx) error {
		if _, execErr := tx.ExecContext(ctx, schemaSQL); execErr != nil {
			return execErr
		}
		if _, execErr := tx.ExecContext(ctx,
			"INSERT INTO server_meta (singleton, service_id, recovery_epoch) VALUES (1, ?, ?)",
			serviceID.String(), recoveryEpoch.String()); execErr != nil {
			return execErr
		}
		_, execErr := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", currentSchemaVersion))
		return execErr
	})
	if err != nil {
		return fmt.Errorf("store: initialize: %w", err)
	}
	return nil
}

func ensureUninitialized(ctx context.Context, db *sql.DB) error {
	var count int
	err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'").Scan(&count)
	if err != nil {
		return fmt.Errorf("store: inspect schema: %w", err)
	}
	if count != 0 {
		return errors.New("store: database is already initialized")
	}
	return nil
}

// SchemaVersion returns the schema version stamped in the
// database header. Any version other than currentSchemaVersion —
// 0 for a database that predates version stamping, or a newer
// stamp from a future binary — is an error.
func SchemaVersion(ctx context.Context, db *sql.DB) (int, error) {
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, fmt.Errorf("store: read schema version: %w", err)
	}
	if version != currentSchemaVersion {
		return version, fmt.Errorf("store: unsupported schema version %d (this binary implements %d); recreate the database with init", version, currentSchemaVersion)
	}
	return version, nil
}

// ReadMeta returns the durable server identity, verifying the
// stamped schema version first.
func ReadMeta(ctx context.Context, db *sql.DB) (Meta, error) {
	return readMeta(ctx, db)
}

func readMeta(ctx context.Context, db *sql.DB) (meta Meta, err error) {
	version, err := SchemaVersion(ctx, db)
	if err != nil {
		return Meta{}, err
	}
	exists, err := tableExists(ctx, db, "server_meta")
	if err != nil {
		return Meta{}, err
	}
	if !exists {
		return Meta{}, errors.New("store: database is not initialized")
	}
	var serviceID, recoveryEpoch string
	rows, err := db.QueryContext(ctx, "SELECT service_id, recovery_epoch FROM server_meta")
	if err != nil {
		return Meta{}, fmt.Errorf("store: read server metadata: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("store: server metadata close: %w", closeErr)
		}
	}()
	count := 0
	for rows.Next() {
		count++
		if scanErr := rows.Scan(&serviceID, &recoveryEpoch); scanErr != nil {
			return Meta{}, fmt.Errorf("store: scan server metadata: %w", scanErr)
		}
	}
	if err = rows.Err(); err != nil {
		return Meta{}, fmt.Errorf("store: read server metadata rows: %w", err)
	}
	if count != 1 {
		return Meta{}, fmt.Errorf("store: server_meta must contain exactly one row, found %d", count)
	}
	for _, value := range []string{serviceID, recoveryEpoch} {
		if !isCanonicalUUID(value) {
			return Meta{}, errors.New("store: server metadata contains a non-canonical UUID")
		}
	}
	meta = Meta{ServiceID: serviceID, RecoveryEpoch: recoveryEpoch, SchemaVersion: version}
	return meta, nil
}

func tableExists(ctx context.Context, db *sql.DB, name string) (bool, error) {
	var count int
	err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?", name).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("store: inspect schema: %w", err)
	}
	return count > 0, nil
}
