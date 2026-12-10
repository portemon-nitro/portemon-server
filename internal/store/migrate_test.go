package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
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
