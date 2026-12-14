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
	if len(migrations) != 14 {
		t.Fatalf("embedded migrations = %d, want 14", len(migrations))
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
	if got := ledgerCount(t, empty); got != 14 {
		t.Fatalf("ledger entries after empty upgrade = %d, want 14", got)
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

// TestQualifiedTradesMigrationEmptyUpgradePopulatedRefusalAndChecks
// proves the qualified-trades migration applies to an empty
// schema-11 database, refuses a populated one with rollback, and
// guards the participant and listing sidecar shapes in schema.
func TestQualifiedTradesMigrationEmptyUpgradePopulatedRefusalAndChecks(t *testing.T) {
	ctx := context.Background()
	migrations, err := currentMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) != 14 {
		t.Fatalf("embedded migrations = %d, want 14", len(migrations))
	}
	prefix11 := migrations[:11]

	ledgerCount := func(t *testing.T, db *sql.DB) int {
		t.Helper()
		var count int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	hasColumn := func(t *testing.T, db *sql.DB, table, column string) bool {
		t.Helper()
		rows, err := db.QueryContext(ctx, "PRAGMA table_info("+table+")")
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
			if name == column {
				return true
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return false
	}

	// Populated refusal at schema 11: nothing is applied.
	populated := openEmptyTestDB(t)
	if err := migrateFS(ctx, populated, prefix11); err != nil {
		t.Fatalf("migrate prefix11 on populated candidate: %v", err)
	}
	if _, err := populated.ExecContext(ctx,
		"INSERT INTO accounts (id, display_name, friend_code, recovery_hash, created_at) VALUES ('account-one', 'Fixture', '000000000001', zeroblob(32), 1)"); err != nil {
		t.Fatalf("insert account: %v", err)
	}
	if err := migrateFS(ctx, populated, migrations); err == nil {
		t.Fatal("migrate with an existing account succeeded, want refusal")
	}
	if got := ledgerCount(t, populated); got != 11 {
		t.Fatalf("ledger entries after refusal = %d, want 11", got)
	}
	if hasColumn(t, populated, "trade_participants", "mon_requirements_json") {
		t.Fatal("participant sidecar exists after refused migration")
	}
	if hasColumn(t, populated, "gts_listings", "seller_capabilities_json") {
		t.Fatal("listing sidecar exists after refused migration")
	}
	var accounts int
	if err := populated.QueryRowContext(ctx, "SELECT COUNT(*) FROM accounts").Scan(&accounts); err != nil {
		t.Fatal(err)
	}
	if accounts != 1 {
		t.Fatalf("accounts after refusal = %d, want the seeded row preserved", accounts)
	}

	// Empty upgrade: schema, indexes, and foreign keys are sound.
	empty := openEmptyTestDB(t)
	if err := migrateFS(ctx, empty, prefix11); err != nil {
		t.Fatalf("migrate prefix11 on empty candidate: %v", err)
	}
	if err := migrateFS(ctx, empty, migrations); err != nil {
		t.Fatalf("migrate empty prefix11 through qualified trades: %v", err)
	}
	if got := ledgerCount(t, empty); got != 14 {
		t.Fatalf("ledger entries after empty upgrade = %d, want 14", got)
	}
	for table, column := range map[string]string{
		"trade_participants": "mon_requirements_json",
		"gts_listings":       "offered_requirements_json",
	} {
		if !hasColumn(t, empty, table, column) {
			t.Fatalf("column %s.%s missing after upgrade", table, column)
		}
	}
	for _, column := range []string{"seller_capabilities_json", "incoming_requirements_json", "offered_species", "wanted_species"} {
		if !hasColumn(t, empty, "gts_listings", column) {
			t.Fatalf("column gts_listings.%s missing after upgrade", column)
		}
	}
	for _, index := range []string{
		"gts_listings_one_outstanding", "gts_listings_search", "gts_listings_by_owner",
		"gts_operations_one_resulting_seq", "gts_operations_by_account_seq",
	} {
		var name string
		err := empty.QueryRowContext(ctx,
			"SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?", index).Scan(&name)
		if err != nil {
			t.Fatalf("index %s missing after upgrade: %v", index, err)
		}
	}

	seed := `
		INSERT INTO accounts (id, display_name, friend_code, recovery_hash, created_at)
		VALUES ('account-one', 'Fixture', '000000000001', zeroblob(32), 1);
		INSERT INTO devices (id, account_id, name, token_hash, issued_epoch, created_at)
		VALUES ('device-one', 'account-one', 'fixture-device', zeroblob(32), 'epoch', 1);
		INSERT INTO playthroughs (account_id, playthrough_id) VALUES ('account-one', 'save-one');`
	if _, err := empty.ExecContext(ctx, seed); err != nil {
		t.Fatalf("seed identity chain: %v", err)
	}
	capsArray := func(count int, prefix string) string {
		entries := make([]string, count)
		for i := range entries {
			entries[i] = fmt.Sprintf("\"%s%03d\"", prefix, i)
		}
		return "[" + strings.Join(entries, ",") + "]"
	}
	insertParticipant := func(tradeID string, slot bool, requirements sql.NullString) error {
		if _, err := empty.ExecContext(ctx,
			"INSERT INTO trades (id, service_id, creation_epoch, session_id, contract_id, contract_json, revision, state, created_at, expires_at) VALUES (?, 'svc', 'epoch', 'sess', 'contract', X'7b7d', 0, 'negotiating', 0, 0)",
			tradeID); err != nil {
			return err
		}
		slotValue := any(nil)
		schemaValue := any(nil)
		blobValue := any(nil)
		if slot {
			slotValue = 0
			schemaValue = "gen4-mon-v2"
			blobValue = []byte{1, 2, 3}
		}
		_, err := empty.ExecContext(ctx,
			`INSERT INTO trade_participants (trade_id, seat, account_id, device_id, playthrough_id, participant_id,
				party_revision, local_save_sha256, expected_trade_seq, party_slot, mon_schema, mon_blob, mon_sha256,
				mon_requirements_json, offer_request_hash, offer_base_revision)
			 VALUES (?, 0, 'account-one', 'device-one', 'save-one', 'participant', 1, zeroblob(32), 0, ?, ?, ?, zeroblob(32), ?, zeroblob(32), 0)`,
			tradeID, slotValue, schemaValue, blobValue, requirements)
		return err
	}
	participantCases := []struct {
		name         string
		slot         bool
		requirements sql.NullString
		wantErr      bool
	}{
		{"offer without requirements", true, sql.NullString{}, true},
		{"empty requirements with offer", true, sql.NullString{String: "[]", Valid: true}, false},
		{"requirements without offer", false, sql.NullString{String: "[]", Valid: true}, true},
		{"too many requirements", true, sql.NullString{String: capsArray(33, "cap"), Valid: true}, true},
		{"malformed requirements", true, sql.NullString{String: "not-json", Valid: true}, true},
		{"one requirement with offer", true, sql.NullString{String: `["species.gen5@1"]`, Valid: true}, false},
	}
	for i, tc := range participantCases {
		err := insertParticipant(fmt.Sprintf("trade-%d", i), tc.slot, tc.requirements)
		if tc.wantErr && err == nil {
			t.Errorf("participant %s was accepted, want CHECK refusal", tc.name)
		}
		if !tc.wantErr && err != nil {
			t.Errorf("participant %s refused: %v", tc.name, err)
		}
	}

	insertListing := func(id string, state, offeredSpecies, offeredReq, sellerCaps string, incoming bool, incomingReq sql.NullString) error {
		ownerPT := "save-" + id
		if _, err := empty.ExecContext(ctx,
			"INSERT INTO playthroughs (account_id, playthrough_id) VALUES ('account-one', ?)", ownerPT); err != nil {
			return err
		}
		var fulfilled, buyerID, buyerPT, buyerOp, blob, sha, preview any
		if incoming {
			fulfilled, buyerID, buyerPT, buyerOp = 1, "account-one", ownerPT, "operation-one"
			blob, sha, preview = []byte{1, 2, 3}, make([]byte, 32), "{}"
		}
		_, err := empty.ExecContext(ctx,
			`INSERT INTO gts_listings (id, owner_account_id, owner_playthrough_id, creation_epoch, game_id, state,
				offered_blob, offered_sha256, offered_preview_json, offered_species, offered_gender, offered_level,
				wanted_species, wanted_gender, wanted_min_level, wanted_max_level,
				trainer_name, avatar_id, language, country, region, report_ref,
				offered_requirements_json, seller_capabilities_json, created_at,
				fulfilled_at, buyer_account_id, buyer_playthrough_id, buyer_operation_id,
				incoming_blob, incoming_sha256, incoming_preview_json, incoming_requirements_json)
			 VALUES (?, 'account-one', ?, 'epoch', 'heartgold', ?,
				zeroblob(4), zeroblob(32), '{}', ?, 'male', 10,
				'gen4:133', 'any', 1, 100,
				'Trainer', 'avatar-01', 'eng', 1, 2, '01234567890123456789012345678901',
				?, ?, 1,
				?, ?, ?, ?,
				?, ?, ?, ?)`,
			id, ownerPT, state, offeredSpecies, offeredReq, sellerCaps,
			fulfilled, buyerID, buyerPT, buyerOp, blob, sha, preview, incomingReq)
		return err
	}
	listingCases := []struct {
		name           string
		id             string
		state          string
		offeredSpecies string
		offeredReq     string
		sellerCaps     string
		incoming       bool
		incomingReq    sql.NullString
		wantErr        bool
	}{
		{"base listing", "listing-base", "open", "gen4:25", "[]", "[]", false, sql.NullString{}, false},
		{"species key too short", "listing-short", "open", "ab", "[]", "[]", false, sql.NullString{}, true},
		{"too many offered requirements", "listing-many-req", "open", "gen4:25", capsArray(33, "cap"), "[]", false, sql.NullString{}, true},
		{"malformed offered requirements", "listing-bad-req", "open", "gen4:25", "not-json", "[]", false, sql.NullString{}, true},
		{"too many seller capabilities", "listing-many-seller", "open", "gen4:25", "[]", capsArray(129, "cap"), false, sql.NullString{}, true},
		{"fulfilled without incoming requirements", "listing-fulfilled-missing", "fulfilled", "gen4:25", "[]", "[]", true, sql.NullString{}, true},
		{"fulfilled with incoming requirements", "listing-fulfilled", "fulfilled", "gen4:25", "[]", "[]", true, sql.NullString{String: "[]", Valid: true}, false},
	}
	for _, tc := range listingCases {
		err := insertListing(tc.id, tc.state, tc.offeredSpecies, tc.offeredReq, tc.sellerCaps, tc.incoming, tc.incomingReq)
		if tc.wantErr && err == nil {
			t.Errorf("listing %s was accepted, want CHECK refusal", tc.name)
		}
		if !tc.wantErr && err != nil {
			t.Errorf("listing %s refused: %v", tc.name, err)
		}
	}
	var fkViolations int
	if err := empty.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_foreign_key_check").Scan(&fkViolations); err != nil {
		t.Fatal(err)
	}
	if fkViolations != 0 {
		t.Fatalf("foreign key violations after upgrade and seeds = %d, want 0", fkViolations)
	}
}

// TestQualifiedTerminalMigrationEmptyUpgradePopulatedRefusalAndChecks
// proves the qualified-terminal migration applies to an empty
// schema-12 database, refuses a populated one with rollback, and
// guards the qualified keys and compatibility projection in schema.
func TestQualifiedTerminalMigrationEmptyUpgradePopulatedRefusalAndChecks(t *testing.T) {
	ctx := context.Background()
	migrations, err := currentMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) != 14 {
		t.Fatalf("embedded migrations = %d, want 14", len(migrations))
	}
	prefix12 := migrations[:12]
	ledgerCount := func(t *testing.T, db *sql.DB) int {
		t.Helper()
		var count int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	hasColumn := func(t *testing.T, db *sql.DB, table, column string) bool {
		t.Helper()
		rows, err := db.QueryContext(ctx, "PRAGMA table_info("+table+")")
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
			if name == column {
				return true
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return false
	}

	populated := openEmptyTestDB(t)
	if err := migrateFS(ctx, populated, prefix12); err != nil {
		t.Fatalf("migrate prefix12 on populated candidate: %v", err)
	}
	if _, err := populated.ExecContext(ctx,
		"INSERT INTO accounts (id, display_name, friend_code, recovery_hash, created_at) VALUES ('account-one', 'Fixture', '000000000001', zeroblob(32), 1)"); err != nil {
		t.Fatalf("insert account: %v", err)
	}
	if err := migrateFS(ctx, populated, migrations); err == nil {
		t.Fatal("migrate with an existing account succeeded, want refusal")
	}
	if got := ledgerCount(t, populated); got != 12 {
		t.Fatalf("ledger entries after refusal = %d, want 12", got)
	}
	if hasColumn(t, populated, "terminal_publications", "compatibility_json") {
		t.Fatal("compatibility column exists after refused migration")
	}
	var accounts int
	if err := populated.QueryRowContext(ctx, "SELECT COUNT(*) FROM accounts").Scan(&accounts); err != nil {
		t.Fatal(err)
	}
	if accounts != 1 {
		t.Fatalf("accounts after refusal = %d, want the seeded row preserved", accounts)
	}

	empty := openEmptyTestDB(t)
	if err := migrateFS(ctx, empty, prefix12); err != nil {
		t.Fatalf("migrate prefix12 on empty candidate: %v", err)
	}
	if err := migrateFS(ctx, empty, migrations); err != nil {
		t.Fatalf("migrate empty prefix12 through qualified terminal: %v", err)
	}
	if got := ledgerCount(t, empty); got != 14 {
		t.Fatalf("ledger entries after empty upgrade = %d, want 14", got)
	}
	for _, column := range []string{"wallpaper", "species", "backdrop", "compatibility_json"} {
		if !hasColumn(t, empty, "terminal_publications", column) {
			t.Fatalf("column terminal_publications.%s missing after upgrade", column)
		}
	}
	for _, index := range []string{
		"terminal_publications_kind_recent", "terminal_publications_kind_category",
		"terminal_publications_kind_name", "terminal_publications_kind_species",
		"terminal_publications_kind_backdrop", "terminal_publications_kind_facility",
		"terminal_publications_kind_popularity", "terminal_publications_by_owner",
		"terminal_video_species_by_species", "terminal_views_by_viewer",
	} {
		var name string
		err := empty.QueryRowContext(ctx,
			"SELECT name FROM sqlite_master WHERE type = 'index' AND name = ?", index).Scan(&name)
		if err != nil {
			t.Fatalf("index %s missing after upgrade: %v", index, err)
		}
	}
	for _, table := range []string{"terminal_rankings", "terminal_geonet"} {
		var name string
		if err := empty.QueryRowContext(ctx,
			"SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?", table).Scan(&name); err != nil {
			t.Fatalf("table %s missing after upgrade: %v", table, err)
		}
	}

	if _, err := empty.ExecContext(ctx, `
		INSERT INTO accounts (id, display_name, friend_code, recovery_hash, created_at)
		VALUES ('account-one', 'Fixture', '000000000001', zeroblob(32), 1);
		INSERT INTO devices (id, account_id, name, token_hash, issued_epoch, created_at)
		VALUES ('device-one', 'account-one', 'fixture-device', zeroblob(32), 'epoch', 1);`); err != nil {
		t.Fatalf("seed identity chain: %v", err)
	}
	insertPublication := func(id, kind string, wallpaper, species, backdrop, facility, compat any) error {
		var videoNumber, boxName any
		var category any
		if kind == "box" {
			boxName, category = "Box", 0
		}
		if kind == "video" {
			videoNumber = "000000000001"
		}
		_, err := empty.ExecContext(ctx,
			`INSERT INTO terminal_publications (id, owner_account_id, kind, game_id, profile_json, payload,
				payload_sha256, request_sha256, created_at, expires_at, video_number, box_name, category,
				wallpaper, species, backdrop, facility, country, region, compatibility_json)
			 VALUES (?, 'account-one', ?, 'heartgold', '{}', zeroblob(4), zeroblob(32), zeroblob(32),
				1, 2, ?, ?, ?, ?, ?, ?, ?, 1, 2, ?)`,
			id, kind, videoNumber, boxName, category, wallpaper, species, backdrop, facility, compat)
		return err
	}
	validCompat := `{"required_capabilities":[]}`
	if err := insertPublication("box-one", "box", "gen4:0", nil, nil, nil, validCompat); err != nil {
		t.Fatalf("insert base box publication: %v", err)
	}
	cases := []struct {
		name                                                     string
		id, kind, wallpaper, species, backdrop, facility, compat string
	}{
		{"wallpaper key too short", "box-short", "box", "ab", "", "", "", validCompat},
		{"compatibility not object", "box-array", "box", "gen4:0", "", "", "", `[]`},
		{"compatibility malformed", "box-badjson", "box", "gen4:0", "", "", "", `not-json`},
	}
	for _, tc := range cases {
		// Empty strings stand in for SQL NULL for the unused projections.
		var wallpaper, species, backdrop, facility any
		if tc.wallpaper != "" {
			wallpaper = tc.wallpaper
		}
		if tc.species != "" {
			species = tc.species
		}
		if tc.backdrop != "" {
			backdrop = tc.backdrop
		}
		if tc.facility != "" {
			facility = tc.facility
		}
		_, err := empty.ExecContext(ctx,
			`INSERT INTO terminal_publications (id, owner_account_id, kind, game_id, profile_json, payload,
				payload_sha256, request_sha256, created_at, expires_at, video_number, box_name, category,
				wallpaper, species, backdrop, facility, country, region, compatibility_json)
			 VALUES (?, 'account-one', 'box', 'heartgold', '{}', zeroblob(4), zeroblob(32), zeroblob(32),
				1, 2, NULL, 'Box', 0, ?, ?, ?, ?, 1, 2, ?)`,
			tc.id, wallpaper, species, backdrop, facility, tc.compat)
		if err == nil {
			t.Errorf("%s was accepted, want CHECK refusal", tc.name)
		}
	}
	tooLong := `{"required_capabilities":["` + strings.Repeat("a", 12290) + `"]}`
	if err := insertPublication("box-long", "box", "gen4:0", nil, nil, nil, tooLong); err == nil {
		t.Error("oversized compatibility projection was accepted, want CHECK refusal")
	}

	videoCompat := `{"required_capabilities":[],"simulation_capabilities":[],"engine":{"id":"synthetic-engine","version":"1"},"ruleset":"gen4-colosseum-single-free"}`
	if err := insertPublication("video-one", "video", nil, nil, nil, "colosseum", videoCompat); err != nil {
		t.Fatalf("insert video publication: %v", err)
	}
	if _, err := empty.ExecContext(ctx,
		"INSERT INTO terminal_video_species (publication_id, species) VALUES ('video-one', 'species.gen5@1:494')"); err != nil {
		t.Fatalf("insert qualified video species: %v", err)
	}
	if _, err := empty.ExecContext(ctx,
		"INSERT INTO terminal_video_species (publication_id, species) VALUES ('video-one', 'ab')"); err == nil {
		t.Error("short video species key was accepted, want CHECK refusal")
	}
	if _, err := empty.ExecContext(ctx,
		"INSERT INTO terminal_views (publication_id, viewer_account_id, kind, created_at) VALUES ('video-one', 'account-one', 'view', 1)"); err != nil {
		t.Fatalf("insert view: %v", err)
	}
	if _, err := empty.ExecContext(ctx, "DELETE FROM terminal_publications WHERE id = 'video-one'"); err != nil {
		t.Fatalf("delete video publication: %v", err)
	}
	for table := range map[string]string{"terminal_video_species": "publication_id", "terminal_views": "publication_id"} {
		var count int
		if err := empty.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table+" WHERE publication_id = 'video-one'").Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("%s rows after cascade delete = %d, want 0", table, count)
		}
	}
	var fkViolations int
	if err := empty.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_foreign_key_check").Scan(&fkViolations); err != nil {
		t.Fatal(err)
	}
	if fkViolations != 0 {
		t.Fatalf("foreign key violations after upgrade and seeds = %d, want 0", fkViolations)
	}
}

// TestCompetitivePoolsMigrationEmptyUpgradePopulatedRefusalAndChecks
// proves the final competitive-pool migration applies to an
// empty schema-13 database and to a fresh database, refuses a
// populated database with rollback (data and ledger intact),
// and guards the pool keys and requirement projection in schema.
func TestCompetitivePoolsMigrationEmptyUpgradePopulatedRefusalAndChecks(t *testing.T) {
	ctx := context.Background()
	migrations, err := currentMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) != 14 {
		t.Fatalf("embedded migrations = %d, want 14", len(migrations))
	}
	prefix13 := migrations[:13]
	ledgerCount := func(t *testing.T, db *sql.DB) int {
		t.Helper()
		var count int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	hasColumn := func(t *testing.T, db *sql.DB, table, column string) bool {
		t.Helper()
		rows, err := db.QueryContext(ctx, "PRAGMA table_info("+table+")")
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
			if name == column {
				return true
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return false
	}
	pkColumns := func(t *testing.T, db *sql.DB, table string) []string {
		t.Helper()
		rows, err := db.QueryContext(ctx, "PRAGMA table_info("+table+")")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		type col struct {
			pos  int
			name string
		}
		var cols []col
		for rows.Next() {
			var cid, notNull, pk int
			var name, typ string
			var defaultValue sql.NullString
			if err := rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk); err != nil {
				t.Fatal(err)
			}
			if pk > 0 {
				cols = append(cols, col{pos: pk, name: name})
			}
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		// Positions arrive in table order; sort by PK position.
		for i := 0; i < len(cols); i++ {
			for j := i + 1; j < len(cols); j++ {
				if cols[j].pos < cols[i].pos {
					cols[i], cols[j] = cols[j], cols[i]
				}
			}
		}
		names := make([]string, len(cols))
		for i, c := range cols {
			names[i] = c.name
		}
		return names
	}

	// Populated refusal at schema 13: nothing is applied and
	// the existing account survives untouched.
	populated := openEmptyTestDB(t)
	if err := migrateFS(ctx, populated, prefix13); err != nil {
		t.Fatalf("migrate prefix13 on populated candidate: %v", err)
	}
	if _, err := populated.ExecContext(ctx,
		"INSERT INTO accounts (id, display_name, friend_code, recovery_hash, created_at) VALUES ('account-one', 'Fixture', '000000000001', zeroblob(32), 1)"); err != nil {
		t.Fatalf("insert account: %v", err)
	}
	if err := migrateFS(ctx, populated, migrations); err == nil {
		t.Fatal("migrate with an existing account succeeded, want refusal")
	}
	if got := ledgerCount(t, populated); got != 13 {
		t.Fatalf("ledger entries after refusal = %d, want 13", got)
	}
	for table, column := range map[string]string{
		"tower_ranks": "competition_ruleset", "tower_teams": "required_capabilities_json",
		"terminal_rankings": "competition_ruleset",
	} {
		if hasColumn(t, populated, table, column) {
			t.Fatalf("column %s.%s exists after refused migration", table, column)
		}
	}
	var accounts int
	if err := populated.QueryRowContext(ctx, "SELECT COUNT(*) FROM accounts").Scan(&accounts); err != nil {
		t.Fatal(err)
	}
	if accounts != 1 {
		t.Fatalf("accounts after refusal = %d, want the seeded row preserved", accounts)
	}

	// Empty upgrade from schema 13, and a fresh full migration,
	// both land on the final schema with sound foreign keys.
	empty := openEmptyTestDB(t)
	if err := migrateFS(ctx, empty, prefix13); err != nil {
		t.Fatalf("migrate prefix13 on empty candidate: %v", err)
	}
	if err := migrateFS(ctx, empty, migrations); err != nil {
		t.Fatalf("migrate empty prefix13 through competitive pools: %v", err)
	}
	if got := ledgerCount(t, empty); got != 14 {
		t.Fatalf("ledger entries after empty upgrade = %d, want 14", got)
	}
	fresh := openEmptyTestDB(t)
	if err := migrateFS(ctx, fresh, migrations); err != nil {
		t.Fatalf("migrate fresh database through competitive pools: %v", err)
	}
	if got := ledgerCount(t, fresh); got != 14 {
		t.Fatalf("ledger entries on fresh database = %d, want 14", got)
	}
	for _, db := range []*sql.DB{empty, fresh} {
		for _, tableColumn := range [][2]string{
			{"tower_ranks", "competition_ruleset"},
			{"tower_challenges", "competition_ruleset"},
			{"tower_teams", "competition_ruleset"},
			{"tower_teams", "required_capabilities_json"},
			{"terminal_rankings", "competition_ruleset"},
		} {
			if !hasColumn(t, db, tableColumn[0], tableColumn[1]) {
				t.Fatalf("column %s.%s missing after upgrade", tableColumn[0], tableColumn[1])
			}
		}
		var fkViolations int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_foreign_key_check").Scan(&fkViolations); err != nil {
			t.Fatal(err)
		}
		if fkViolations != 0 {
			t.Fatalf("foreign key violations after upgrade = %d, want 0", fkViolations)
		}
	}
	if got := strings.Join(pkColumns(t, empty, "tower_ranks"), ","); got != "account_id,playthrough_id,competition_ruleset" {
		t.Fatalf("tower_ranks primary key = %s, want account_id,playthrough_id,competition_ruleset", got)
	}
	if got := strings.Join(pkColumns(t, empty, "terminal_rankings"), ","); got != "account_id,week,competition_ruleset,record_id" {
		t.Fatalf("terminal_rankings primary key = %s, want account_id,week,competition_ruleset,record_id", got)
	}
	// The single-open challenge guard still spans pools: some
	// index on the challenges table keys account, playthrough,
	// and the open state together (with no pool column).
	indexRows, err := empty.QueryContext(ctx,
		"SELECT sql FROM sqlite_master WHERE type = 'index' AND tbl_name = 'tower_challenges' AND sql IS NOT NULL")
	if err != nil {
		t.Fatal(err)
	}
	foundOneOpen := false
	for indexRows.Next() {
		var indexSQL string
		if err := indexRows.Scan(&indexSQL); err != nil {
			_ = indexRows.Close()
			t.Fatal(err)
		}
		if strings.Contains(indexSQL, "account_id") && strings.Contains(indexSQL, "playthrough_id") && strings.Contains(indexSQL, "state") && !strings.Contains(indexSQL, "competition_ruleset") {
			foundOneOpen = true
		}
	}
	if err := indexRows.Err(); err != nil {
		_ = indexRows.Close()
		t.Fatal(err)
	}
	_ = indexRows.Close()
	if !foundOneOpen {
		t.Fatal("no cross-pool one-open challenge index keyed by account, playthrough, and state")
	}

	seed := `
		INSERT INTO accounts (id, display_name, friend_code, recovery_hash, created_at)
		VALUES ('account-one', 'Fixture', '000000000001', zeroblob(32), 1);
		INSERT INTO devices (id, account_id, name, token_hash, issued_epoch, created_at)
		VALUES ('device-one', 'account-one', 'fixture-device', zeroblob(32), 'epoch', 1);
		INSERT INTO playthroughs (account_id, playthrough_id) VALUES ('account-one', 'save-one');`
	if _, err := empty.ExecContext(ctx, seed); err != nil {
		t.Fatalf("seed identity chain: %v", err)
	}
	insertRank := func(rule string) error {
		_, err := empty.ExecContext(ctx,
			"INSERT INTO tower_ranks (account_id, playthrough_id, competition_ruleset, rank, updated_at) VALUES ('account-one', 'save-one', ?, 1, 1)", rule)
		return err
	}
	if err := insertRank("gen4-retail@1"); err != nil {
		t.Fatalf("insert first pool rank: %v", err)
	}
	if err := insertRank("custom-rules@1"); err != nil {
		t.Fatalf("insert second pool rank for the same playthrough: %v", err)
	}
	if err := insertRank("gen4-retail@1"); err == nil {
		t.Fatal("duplicate pool rank was accepted, want primary-key refusal")
	}
	insertTeam := func(id, caps string) error {
		_, err := empty.ExecContext(ctx,
			`INSERT INTO tower_teams (id, owner_account_id, playthrough_id, rank, room, competition_ruleset, required_capabilities_json, profile_json, team_json, team_sha256, wins, created_at, expires_at)
			 VALUES (?, 'account-one', 'save-one', 1, 1, 'gen4-retail@1', ?, '{}', '{}', ?, 3, 1, 2)`,
			id, caps, strings.Repeat("0", 64))
		return err
	}
	if err := insertTeam("team-base", `[]`); err != nil {
		t.Fatalf("insert base team: %v", err)
	}
	if err := insertTeam("team-custom", `["species.gen5@1"]`); err == nil {
		// A second row in the same slot and pool must conflict;
		// a different pool would be required to coexist.
		t.Fatal("second team in the same pool slot was accepted, want unique refusal")
	}
	for _, bad := range []string{`not-json`, `{"capability":"species.gen5@1"}`} {
		if err := insertTeam("team-bad", bad); err == nil {
			t.Errorf("team with %s requirements was accepted, want CHECK refusal", bad)
		}
	}
	insertRanking := func(rule, favorite string) error {
		_, err := empty.ExecContext(ctx,
			`INSERT INTO terminal_rankings (account_id, week, competition_ruleset, record_id, trainer_type, birth_month, favorite_species, value, profile_json, updated_at)
			 VALUES ('account-one', 0, ?, 1, 1, 1, ?, 7, '{}', 1)`, rule, favorite)
		return err
	}
	if err := insertRanking("gen4-retail@1", "species.gen5@1:494"); err != nil {
		t.Fatalf("insert qualified ranking: %v", err)
	}
	if err := insertRanking("custom-rules@1", "species.gen9@1:494"); err != nil {
		t.Fatalf("insert ranking in a second pool: %v", err)
	}
	if err := insertRanking("gen4-retail@1", "gen4:25"); err == nil {
		t.Fatal("duplicate pool ranking was accepted, want primary-key refusal")
	}
	if err := insertRanking("other-rules@1", "ab"); err == nil {
		t.Error("short favorite species key was accepted, want CHECK refusal")
	}
	var fkViolations int
	if err := empty.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_foreign_key_check").Scan(&fkViolations); err != nil {
		t.Fatal(err)
	}
	if fkViolations != 0 {
		t.Fatalf("foreign key violations after seeds = %d, want 0", fkViolations)
	}
}

// TestCompetitivePoolsMigrationFromEmpty010Prefix proves the
// whole 011-014 cutover chain applies to an empty schema-10
// database, and that the final pool keys admit the same slot in
// two pools while the requirement projection check refuses
// malformed arrays in a fresh slot.
func TestCompetitivePoolsMigrationFromEmpty010Prefix(t *testing.T) {
	ctx := context.Background()
	migrations, err := currentMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) != 14 {
		t.Fatalf("embedded migrations = %d, want 14", len(migrations))
	}
	db := openEmptyTestDB(t)
	if err := migrateFS(ctx, db, migrations[:10]); err != nil {
		t.Fatalf("migrate prefix10 on empty candidate: %v", err)
	}
	if err := migrateFS(ctx, db, migrations); err != nil {
		t.Fatalf("migrate empty prefix10 through competitive pools: %v", err)
	}
	var ledger int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM schema_migrations").Scan(&ledger); err != nil {
		t.Fatal(err)
	}
	if ledger != 14 {
		t.Fatalf("ledger entries after empty prefix10 upgrade = %d, want 14", ledger)
	}
	var fkViolations int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM pragma_foreign_key_check").Scan(&fkViolations); err != nil {
		t.Fatal(err)
	}
	if fkViolations != 0 {
		t.Fatalf("foreign key violations after prefix10 upgrade = %d, want 0", fkViolations)
	}

	seed := `
		INSERT INTO accounts (id, display_name, friend_code, recovery_hash, created_at)
		VALUES ('account-one', 'Fixture', '000000000001', zeroblob(32), 1);
		INSERT INTO playthroughs (account_id, playthrough_id) VALUES ('account-one', 'save-one');`
	if _, err := db.ExecContext(ctx, seed); err != nil {
		t.Fatalf("seed identity chain: %v", err)
	}
	insertTeam := func(id, rule, caps string, room int) error {
		_, err := db.ExecContext(ctx,
			`INSERT INTO tower_teams (id, owner_account_id, playthrough_id, competition_ruleset, required_capabilities_json, rank, room, profile_json, team_json, team_sha256, wins, created_at, expires_at)
			 VALUES (?, 'account-one', 'save-one', ?, ?, 1, ?, '{}', '{}', ?, 3, 1, 2)`,
			id, rule, caps, room, strings.Repeat("0", 64))
		return err
	}
	if err := insertTeam("team-a", "gen4-retail@1", `[]`, 7); err != nil {
		t.Fatalf("insert first pool team: %v", err)
	}
	if err := insertTeam("team-b", "custom-rules@1", `[]`, 7); err != nil {
		t.Fatalf("insert same slot in a second pool: %v", err)
	}
	if err := insertTeam("team-c", "gen4-retail@1", `[]`, 7); err == nil {
		t.Fatal("third team in the same pool slot was accepted, want unique refusal")
	}
	for _, bad := range []string{`{}`, `["unterminated`, `123`} {
		if err := insertTeam("team-bad", "other-rules@1", bad, 9); err == nil {
			t.Errorf("team with requirements %s in a fresh slot was accepted, want CHECK refusal", bad)
		}
	}
}

// TestAttributionBackfillFromSchemaFourPrefix proves the
// account-moderation migration (005) through the real migrator:
// two accounts sharing one display name at schema 4 each gain a
// distinct server-minted report reference, resolvable to exactly
// their own account.
func TestAttributionBackfillFromSchemaFourPrefix(t *testing.T) {
	ctx := context.Background()
	migrations, err := currentMigrations()
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) < 5 {
		t.Fatalf("embedded migrations = %d, want at least 5", len(migrations))
	}
	db := openEmptyTestDB(t)
	if err := migrateFS(ctx, db, migrations[:4]); err != nil {
		t.Fatalf("migrate schema-4 prefix: %v", err)
	}
	for i, id := range []string{"account-one", "account-two"} {
		if _, err := db.ExecContext(ctx,
			"INSERT INTO accounts (id, display_name, friend_code, recovery_hash, created_at) VALUES (?, 'SameName', ?, zeroblob(32), ?)",
			id, fmt.Sprintf("%012d", i+1), i+1); err != nil {
			t.Fatalf("insert account %s: %v", id, err)
		}
	}
	if err := migrateFS(ctx, db, migrations[:5]); err != nil {
		t.Fatalf("migrate through attribution backfill: %v", err)
	}
	refs := map[string]string{}
	for _, id := range []string{"account-one", "account-two"} {
		var ref string
		if err := db.QueryRowContext(ctx,
			"SELECT report_ref FROM account_moderation WHERE account_id = ?", id).Scan(&ref); err != nil {
			t.Fatalf("read backfilled reference for %s: %v", id, err)
		}
		if len(ref) != 32 {
			t.Fatalf("backfilled reference for %s = %q, want 32 characters", id, ref)
		}
		for _, c := range ref {
			if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
				t.Fatalf("backfilled reference %q is not lowercase hex", ref)
			}
		}
		refs[ref] = id
	}
	if len(refs) != 2 {
		t.Fatalf("accounts sharing a display name share a backfilled reference: %v", refs)
	}
	for ref, id := range refs {
		var resolved string
		if err := db.QueryRowContext(ctx,
			"SELECT account_id FROM account_moderation WHERE report_ref = ?", ref).Scan(&resolved); err != nil {
			t.Fatalf("resolve backfilled reference: %v", err)
		}
		if resolved != id {
			t.Fatalf("reference %q resolves to %s, want %s", ref, resolved, id)
		}
	}
}
