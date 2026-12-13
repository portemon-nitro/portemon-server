package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func openEmptyTestDB(t *testing.T) *sql.DB {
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
	return db
}

func testMigrations(t *testing.T, files map[string]string) []migration {
	t.Helper()
	fsys := fstest.MapFS{}
	for name, body := range files {
		fsys["migrations/"+name] = &fstest.MapFile{Data: []byte(body)}
	}
	migrations, err := loadMigrations(fsys)
	if err != nil {
		t.Fatal(err)
	}
	return migrations
}

const (
	migOne     = "CREATE TABLE notes (body TEXT NOT NULL);\nINSERT INTO notes VALUES ('one');\n"
	migTwoBad  = "INSERT INTO notes VALUES ('two');\nINSERT INTO missing_table VALUES (1);\n"
	migTwoGood = "INSERT INTO notes VALUES ('two');\n"
)

func noteBodies(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), "SELECT body FROM notes ORDER BY body")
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
		var body string
		if err := rows.Scan(&body); err != nil {
			t.Fatal(err)
		}
		out = append(out, body)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestFailedMigrationRollsBack(t *testing.T) {
	ctx := context.Background()
	db := openEmptyTestDB(t)
	bad := testMigrations(t, map[string]string{
		"001_notes.sql": migOne,
		"002_two.sql":   migTwoBad,
	})
	if err := migrateFS(ctx, db, bad); err == nil {
		t.Fatal("migrate with failing second migration succeeded")
	}
	// First migration committed; the failed one left no row and no
	// ledger entry.
	bodies := noteBodies(t, db)
	if len(bodies) != 1 || bodies[0] != "one" {
		t.Fatalf("notes = %v, want [one]", bodies)
	}
	var ledgerCount int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&ledgerCount); err != nil {
		t.Fatal(err)
	}
	if ledgerCount != 1 {
		t.Fatalf("ledger count = %d, want 1", ledgerCount)
	}

	// Retry with a corrected (never applied) second migration commits.
	good := testMigrations(t, map[string]string{
		"001_notes.sql": migOne,
		"002_two.sql":   migTwoGood,
	})
	if err := migrateFS(ctx, db, good); err != nil {
		t.Fatalf("retry migrate: %v", err)
	}
	bodies = noteBodies(t, db)
	if len(bodies) != 2 {
		t.Fatalf("notes = %v, want 2 rows", bodies)
	}

	// Altering an applied migration is fatal.
	altered := testMigrations(t, map[string]string{
		"001_notes.sql": migOne + "-- altered\n",
		"002_two.sql":   migTwoGood,
	})
	if err := migrateFS(ctx, db, altered); err == nil {
		t.Fatal("migrate accepted an altered applied migration")
	}
}

func TestMigrationGapsAndAheadSchemaRejected(t *testing.T) {
	ctx := context.Background()
	db := openEmptyTestDB(t)

	fsys := fstest.MapFS{
		"migrations/001_notes.sql": {Data: []byte(migOne)},
		"migrations/003_two.sql":   {Data: []byte(migTwoGood)},
	}
	if _, err := loadMigrations(fsys); err == nil {
		t.Fatal("loadMigrations accepted a version gap")
	}

	good := testMigrations(t, map[string]string{
		"001_notes.sql": migOne,
		"002_two.sql":   migTwoGood,
	})
	if err := migrateFS(ctx, db, good); err != nil {
		t.Fatal(err)
	}
	// A binary that only knows migration 1 sees a newer schema.
	onlyOne := testMigrations(t, map[string]string{"001_notes.sql": migOne})
	if err := migrateFS(ctx, db, onlyOne); err == nil {
		t.Fatal("migrate accepted a schema newer than the binary")
	}
}

func TestInitIdentitySurvivesRestart(t *testing.T) {
	ctx := context.Background()
	path, db := initTestDB(t)
	meta, err := ReadMeta(ctx, db, true)
	if err != nil {
		t.Fatal(err)
	}
	migrations, err := currentMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if meta.SchemaVersion != len(migrations) {
		t.Errorf("SchemaVersion = %d, want %d", meta.SchemaVersion, len(migrations))
	}
	if closeErr := db.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	db2, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer mustClose(t, db2)
	meta2, err := ReadMeta(ctx, db2, true)
	if err != nil {
		t.Fatal(err)
	}
	if meta2.ServiceID != meta.ServiceID || meta2.RecoveryEpoch != meta.RecoveryEpoch {
		t.Errorf("identity changed across restart: %+v -> %+v", meta, meta2)
	}
	// A second Init on an initialized database is refused.
	if err := Init(ctx, db2); err == nil {
		t.Fatal("second Init succeeded")
	}
}

// TestContentCapabilitiesMigrationEmptyUpgradeAndPopulatedRefusal
// proves the save-revision capability column migration applies to
// an empty prefix database, refuses a database that already holds
// accounts (rolling back, leaving schema and ledger at the prior
// version), and guards the stored array shape.
func TestContentCapabilitiesMigrationEmptyUpgradeAndPopulatedRefusal(t *testing.T) {
	ctx := context.Background()
	migrations, err := currentMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) != 11 {
		t.Fatalf("embedded migrations = %d, want 11", len(migrations))
	}
	prefix := migrations[:10]

	ledgerCount := func(t *testing.T, db *sql.DB) int {
		t.Helper()
		var count int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	hasCapabilitiesColumn := func(t *testing.T, db *sql.DB) bool {
		t.Helper()
		rows, err := db.QueryContext(ctx, "PRAGMA table_info(save_versions)")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var cid int
			var name, typ string
			var notNull, pk int
			var defaultValue sql.NullString
			if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
				t.Fatal(err)
			}
			if name == "required_capabilities_json" {
				return true
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return false
	}

	// Populated refusal: an account at the prior schema version
	// blocks the migration and nothing is applied.
	populated := openEmptyTestDB(t)
	if err := migrateFS(ctx, populated, prefix); err != nil {
		t.Fatalf("migrate prefix on populated candidate: %v", err)
	}
	if _, err := populated.ExecContext(ctx,
		"INSERT INTO accounts (id, display_name, friend_code, recovery_hash, created_at) VALUES ('account-one', 'Fixture', '000000000001', zeroblob(32), 1)"); err != nil {
		t.Fatalf("insert account: %v", err)
	}
	if err := migrateFS(ctx, populated, migrations); err == nil {
		t.Fatal("migrate with an existing account succeeded, want refusal")
	}
	if got := ledgerCount(t, populated); got != 10 {
		t.Fatalf("ledger entries after refusal = %d, want 10", got)
	}
	if hasCapabilitiesColumn(t, populated) {
		t.Fatal("capability column exists after refused migration")
	}
	var accounts int
	if err := populated.QueryRowContext(ctx, "SELECT COUNT(*) FROM accounts").Scan(&accounts); err != nil {
		t.Fatal(err)
	}
	if accounts != 1 {
		t.Fatalf("accounts after refusal = %d, want the seeded row preserved", accounts)
	}

	// Empty upgrade: the same migration applies cleanly with no
	// accounts, and the column guard enforces the array shape.
	empty := openEmptyTestDB(t)
	if err := migrateFS(ctx, empty, prefix); err != nil {
		t.Fatalf("migrate prefix on empty candidate: %v", err)
	}
	if err := migrateFS(ctx, empty, migrations); err != nil {
		t.Fatalf("migrate empty prefix through capability column: %v", err)
	}
	if got := ledgerCount(t, empty); got != 11 {
		t.Fatalf("ledger entries after empty upgrade = %d, want 11", got)
	}
	if !hasCapabilitiesColumn(t, empty) {
		t.Fatal("capability column missing after empty upgrade")
	}

	seed := `
		INSERT INTO accounts (id, display_name, friend_code, recovery_hash, created_at)
		VALUES ('account-one', 'Fixture', '000000000001', zeroblob(32), 1);
		INSERT INTO devices (id, account_id, name, token_hash, issued_epoch, created_at)
		VALUES ('device-one', 'account-one', 'fixture-device', zeroblob(32), 'epoch', 1);
		INSERT INTO playthroughs (account_id, playthrough_id) VALUES ('account-one', 'save-one');
		INSERT INTO save_heads (account_id, save_id, revision, deleted, updated_at)
		VALUES ('account-one', 'save-one', 1, 0, 1);`
	if _, err := empty.ExecContext(ctx, seed); err != nil {
		t.Fatalf("seed save chain: %v", err)
	}
	insertVersion := func(revision int, caps string) error {
		_, err := empty.ExecContext(ctx,
			`INSERT INTO save_versions (account_id, save_id, revision, payload, sha256, game_id, save_schema, payload_codec, metadata_json, trade_seq, device_id, created_at, required_capabilities_json)
			 VALUES ('account-one', 'save-one', ?, zeroblob(4), zeroblob(32), 'game', 'schema', 'codec', '{}', 0, 'device-one', 1, ?)`,
			revision, caps)
		return err
	}
	if err := insertVersion(1, `[]`); err != nil {
		t.Fatalf("insert base capability set: %v", err)
	}
	if err := insertVersion(2, `["species.gen5@1"]`); err != nil {
		t.Fatalf("insert nonempty capability set: %v", err)
	}
	var stored string
	if err := empty.QueryRowContext(ctx,
		"SELECT required_capabilities_json FROM save_versions WHERE revision = 2").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != `["species.gen5@1"]` {
		t.Fatalf("stored capability set = %q", stored)
	}

	overEntries := make([]string, 129)
	for i := range overEntries {
		overEntries[i] = fmt.Sprintf("cap%03d", i)
	}
	for name, caps := range map[string]string{
		"not json":         `not-json`,
		"object not array": `{"capability":"species.gen5@1"}`,
		"trailing comma":   `["species.gen5@1",]`,
		"too many entries": `["` + strings.Join(overEntries, `","`) + `"]`,
		"too long":         `["` + strings.Repeat("a", 4097) + `"]`,
	} {
		if err := insertVersion(3, caps); err == nil {
			t.Errorf("stored %s (%q) was accepted, want CHECK refusal", name, caps)
		}
	}
}

func TestCheckRejectsMissingAndCorrupt(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	missing := filepath.Join(dir, "missing.db")
	if err := Check(ctx, missing); err == nil {
		t.Fatal("Check succeeded on missing database")
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("Check created missing database (stat err = %v)", err)
	}

	empty := filepath.Join(dir, "empty.db")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Check(ctx, empty); err == nil {
		t.Fatal("Check succeeded on zero-byte database")
	}

	corrupt := filepath.Join(dir, "corrupt.db")
	if err := os.WriteFile(corrupt, []byte("not a sqlite database at all, garbage garbage garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Check(ctx, corrupt); err == nil {
		t.Fatal("Check succeeded on corrupt database")
	}

	path, _ := initTestDB(t)
	if err := Check(ctx, path); err != nil {
		t.Fatalf("Check on initialized database: %v", err)
	}
}
