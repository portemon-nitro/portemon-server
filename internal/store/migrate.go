package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

//go:embed migrations/*.sql
var embeddedMigrations embed.FS

// Meta is the durable server identity stored in the database.
type Meta struct {
	ServiceID     string
	RecoveryEpoch string
	// SchemaVersion is the highest applied migration version.
	SchemaVersion int
}

// migration is one embedded SQL file.
type migration struct {
	version int
	name    string
	sha256  string
	body    string
}

// loadMigrations reads and validates an ordered migration set from fsys.
// Versions must start at 1 and be contiguous.
func loadMigrations(fsys fs.FS) ([]migration, error) {
	entries, err := fs.ReadDir(fsys, "migrations")
	if err != nil {
		return nil, fmt.Errorf("store: read migrations: %w", err)
	}
	var out []migration
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		version, err := parseMigrationVersion(entry.Name())
		if err != nil {
			return nil, err
		}
		body, err := fs.ReadFile(fsys, "migrations/"+entry.Name())
		if err != nil {
			return nil, fmt.Errorf("store: read migration %s: %w", entry.Name(), err)
		}
		sum := sha256.Sum256(body)
		out = append(out, migration{
			version: version,
			name:    entry.Name(),
			sha256:  fmt.Sprintf("%x", sum),
			body:    string(body),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	for i, m := range out {
		if m.version != i+1 {
			return nil, fmt.Errorf("store: migration versions must be contiguous from 1, found %d at position %d", m.version, i+1)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("store: no migrations found")
	}
	return out, nil
}

func parseMigrationVersion(name string) (int, error) {
	prefix, _, found := strings.Cut(name, "_")
	if !found || len(prefix) != 3 {
		return 0, fmt.Errorf("store: migration %q does not start with a three-digit version", name)
	}
	version, err := strconv.Atoi(prefix)
	if err != nil || version < 1 {
		return 0, fmt.Errorf("store: migration %q has invalid version", name)
	}
	return version, nil
}

// currentMigrations loads the embedded migrations once per process;
// callers must not mutate the returned slice.
var currentMigrations = sync.OnceValues(func() ([]migration, error) {
	return loadMigrations(embeddedMigrations)
})

// Init initializes a freshly created, empty database: it applies the
// first migration and inserts the generated server identity in the same
// transaction, then applies any remaining migrations. It refuses a
// database that already carries a schema.
func Init(ctx context.Context, db *sql.DB) error {
	migrations, err := currentMigrations()
	if err != nil {
		return err
	}
	if err = ensureUninitialized(ctx, db); err != nil {
		return err
	}
	serviceID := uuid.New()
	recoveryEpoch := uuid.New()
	first := migrations[0]
	err = Write(ctx, db, func(tx *sql.Tx) error {
		if _, execErr := tx.ExecContext(ctx, ledgerDDL); execErr != nil {
			return execErr
		}
		if _, execErr := tx.ExecContext(ctx, first.body); execErr != nil {
			return execErr
		}
		if _, execErr := tx.ExecContext(ctx,
			"INSERT INTO server_meta (singleton, service_id, recovery_epoch) VALUES (1, ?, ?)",
			serviceID.String(), recoveryEpoch.String()); execErr != nil {
			return execErr
		}
		if _, execErr := insertLedger(ctx, tx, first); execErr != nil {
			return execErr
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("store: initialize: %w", err)
	}
	return Migrate(ctx, db)
}

const ledgerDDL = `CREATE TABLE IF NOT EXISTS schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	sha256 TEXT NOT NULL,
	applied_at TEXT NOT NULL
)`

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

// Migrate applies pending embedded migrations in order. Each migration
// and its ledger record commit together. Applied history is verified
// first: gaps, renames, checksum changes, and schemas newer than the
// binary are fatal.
func Migrate(ctx context.Context, db *sql.DB) error {
	migrations, err := currentMigrations()
	if err != nil {
		return err
	}
	return migrateFS(ctx, db, migrations)
}

func migrateFS(ctx context.Context, db *sql.DB, migrations []migration) error {
	if err := ensureLedger(ctx, db); err != nil {
		return err
	}
	applied, err := appliedVersions(ctx, db)
	if err != nil {
		return err
	}
	if err := verifyApplied(applied, migrations); err != nil {
		return err
	}
	for _, m := range migrations {
		if _, ok := applied[m.version]; ok {
			continue
		}
		if applyErr := applyMigration(ctx, db, m); applyErr != nil {
			return applyErr
		}
	}
	return nil
}

func ensureLedger(ctx context.Context, db *sql.DB) error {
	return Write(ctx, db, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, ledgerDDL)
		return err
	})
}

func applyMigration(ctx context.Context, db *sql.DB, m migration) error {
	err := Write(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, m.body); err != nil {
			return err
		}
		_, err := insertLedger(ctx, tx, m)
		return err
	})
	if err != nil {
		return fmt.Errorf("store: apply migration %s: %w", m.name, err)
	}
	return nil
}

func insertLedger(ctx context.Context, tx *sql.Tx, m migration) (sql.Result, error) {
	return tx.ExecContext(ctx,
		"INSERT INTO schema_migrations (version, name, sha256, applied_at) VALUES (?, ?, ?, ?)",
		m.version, m.name, m.sha256, time.Now().UTC().Format(time.RFC3339))
}

// appliedVersions reads the migration ledger. A missing ledger means no
// migration has been applied.
func appliedVersions(ctx context.Context, db *sql.DB) (applied map[int]migration, err error) {
	var exists bool
	exists, err = tableExists(ctx, db, "schema_migrations")
	if err != nil || !exists {
		return map[int]migration{}, err
	}
	rows, err := db.QueryContext(ctx, "SELECT version, name, sha256 FROM schema_migrations ORDER BY version")
	if err != nil {
		return nil, fmt.Errorf("store: read migration ledger: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("store: migration ledger close: %w", closeErr)
		}
	}()
	applied = map[int]migration{}
	for rows.Next() {
		var m migration
		if scanErr := rows.Scan(&m.version, &m.name, &m.sha256); scanErr != nil {
			return nil, fmt.Errorf("store: scan migration ledger: %w", scanErr)
		}
		applied[m.version] = m
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read migration ledger rows: %w", err)
	}
	return applied, nil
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

func verifyApplied(applied map[int]migration, migrations []migration) error {
	if len(applied) > len(migrations) {
		return fmt.Errorf("store: schema version %d is newer than this binary supports (%d)", len(applied), len(migrations))
	}
	if len(applied) == 0 {
		return nil
	}
	return verifyMigrationPrefix(applied, migrations, len(applied))
}

// verifyMigrationPrefix requires exactly the ledger entries 1..declared,
// each matching the embedded migration of the same version, with no
// gap or extra entry. declared must not exceed the embedded set.
func verifyMigrationPrefix(applied map[int]migration, migrations []migration, declared int) error {
	if declared < 1 {
		return errors.New("store: declared schema version is invalid")
	}
	if declared > len(migrations) {
		return fmt.Errorf("store: schema version %d is newer than this binary supports (%d)", declared, len(migrations))
	}
	if len(applied) != declared {
		return fmt.Errorf("store: migration ledger has %d entries, want exactly %d through the declared version", len(applied), declared)
	}
	for version := 1; version <= declared; version++ {
		row, ok := applied[version]
		if !ok {
			return fmt.Errorf("store: migration ledger has a gap at version %d", version)
		}
		want := migrations[version-1]
		if row.name != want.name {
			return fmt.Errorf("store: migration %d was applied as %q, binary has %q", version, row.name, want.name)
		}
		if row.sha256 != want.sha256 {
			return fmt.Errorf("store: migration %s checksum mismatch (database history was altered)", want.name)
		}
	}
	return nil
}

// SchemaVersion returns the highest applied migration version, verifying
// applied history against the embedded migrations. requireCurrent also
// demands that no migration is pending.
func SchemaVersion(ctx context.Context, db *sql.DB, requireCurrent bool) (int, error) {
	migrations, err := currentMigrations()
	if err != nil {
		return 0, err
	}
	applied, err := appliedVersions(ctx, db)
	if err != nil {
		return 0, err
	}
	if err := verifyApplied(applied, migrations); err != nil {
		return 0, err
	}
	if requireCurrent && len(applied) != len(migrations) {
		return len(applied), fmt.Errorf("store: schema version %d is behind this binary (%d); run migrate", len(applied), len(migrations))
	}
	return len(applied), nil
}

// ReadMeta returns the durable server identity and verifies the schema.
// When requireCurrent is set, pending migrations are an error.
func ReadMeta(ctx context.Context, db *sql.DB, requireCurrent bool) (Meta, error) {
	return readMeta(ctx, db, requireCurrent)
}

func readMeta(ctx context.Context, db *sql.DB, requireCurrent bool) (meta Meta, err error) {
	version, err := SchemaVersion(ctx, db, requireCurrent)
	if err != nil {
		return Meta{}, err
	}
	if version == 0 {
		return Meta{}, errors.New("store: database is not initialized")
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
