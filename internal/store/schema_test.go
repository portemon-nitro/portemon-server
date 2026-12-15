package store

import (
	"context"
	"database/sql"
	"testing"
)

// TestInitSetsSchemaVersion proves a freshly initialized database is
// stamped with the binary's schema version via PRAGMA user_version.
func TestInitSetsSchemaVersion(t *testing.T) {
	ctx := context.Background()
	_, db := initTestDB(t)
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != 1 {
		t.Errorf("user_version = %d, want 1", version)
	}
	meta, err := ReadMeta(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if meta.SchemaVersion != 1 {
		t.Errorf("Meta.SchemaVersion = %d, want 1", meta.SchemaVersion)
	}
}

// TestReadMetaRejectsUnsupportedSchemaVersion proves a database whose
// stamped schema version is older (a pre-squash database carries 0) or
// newer than this binary is refused rather than served.
func TestReadMetaRejectsUnsupportedSchemaVersion(t *testing.T) {
	for _, stamped := range []int{0, 2} {
		t.Run("", func(t *testing.T) {
			ctx := context.Background()
			_, db := initTestDB(t)
			// PRAGMA accepts no bound parameter, so the value under
			// test is interpolated from the fixed table above.
			stmt := "PRAGMA user_version = 0"
			if stamped == 2 {
				stmt = "PRAGMA user_version = 2"
			}
			if _, err := db.ExecContext(ctx, stmt); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadMeta(ctx, db); err == nil {
				t.Errorf("ReadMeta accepted user_version %d", stamped)
			}
		})
	}
}

func tableColumns(t *testing.T, db *sql.DB, table string) map[string]bool {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), "PRAGMA table_info("+table+")")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	cols := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull int
		var dflt any
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		cols[name] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return cols
}

// TestInitSchemaIsFinalShape proves the single embedded schema carries
// the final column set the migration chain used to assemble through
// ALTER/DROP/CREATE steps, and that no migration ledger survives.
func TestInitSchemaIsFinalShape(t *testing.T) {
	ctx := context.Background()
	_, db := initTestDB(t)
	wantColumns := map[string][]string{
		"playthroughs":          {"gts_attempt_generation"},
		"save_versions":         {"required_capabilities_json"},
		"trade_participants":    {"mon_requirements_json"},
		"gts_listings":          {"offered_requirements_json", "seller_capabilities_json", "incoming_requirements_json"},
		"terminal_publications": {"compatibility_json"},
		"tower_teams":           {"competition_ruleset", "required_capabilities_json"},
		"tower_challenges":      {"competition_ruleset"},
		"tower_ranks":           {"competition_ruleset"},
		"terminal_rankings":     {"competition_ruleset"},
		"account_moderation":    {"report_ref"},
		"server_meta":           {"service_id", "recovery_epoch"},
		"restore_history":       {"target_epoch"},
	}
	for table, want := range wantColumns {
		cols := tableColumns(t, db, table)
		if len(cols) == 0 {
			t.Errorf("table %s missing", table)
			continue
		}
		for _, column := range want {
			if !cols[column] {
				t.Errorf("table %s missing column %s", table, column)
			}
		}
	}
	var ledgerCount int
	if err := db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'schema_migrations'").Scan(&ledgerCount); err != nil {
		t.Fatal(err)
	}
	if ledgerCount != 0 {
		t.Error("schema_migrations ledger table exists after squash")
	}
}

// TestInitIdentitySurvivesRestart proves the generated server
// identity is durable across reopen and that a second Init on an
// initialized database is refused.
func TestInitIdentitySurvivesRestart(t *testing.T) {
	ctx := context.Background()
	path, db := initTestDB(t)
	meta, err := ReadMeta(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if closeErr := db.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	db2, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer mustClose(t, db2)
	meta2, err := ReadMeta(ctx, db2)
	if err != nil {
		t.Fatal(err)
	}
	if meta2.ServiceID != meta.ServiceID || meta2.RecoveryEpoch != meta.RecoveryEpoch {
		t.Errorf("identity changed across restart: %+v -> %+v", meta, meta2)
	}
	if err := Init(ctx, db2); err == nil {
		t.Fatal("second Init succeeded")
	}
	// Initialization is atomic with the version stamp: a failed
	// second Init must not disturb the stored identity.
	meta3, err := ReadMeta(ctx, db2)
	if err != nil {
		t.Fatal(err)
	}
	if meta3.ServiceID != meta.ServiceID || meta3.RecoveryEpoch != meta.RecoveryEpoch || meta3.SchemaVersion != 1 {
		t.Errorf("identity changed after refused re-init: %+v -> %+v", meta, meta3)
	}
}
