package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/store"
	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Acceptance-level coverage for durable account attribution and
// operator bans. Every client here is a real account over loopback
// HTTP against a real disk database, and an offline ban is applied
// to the stopped database the way the operator command applies it
// under the service lock: the ban row plus device revocation. The
// operator command itself is exercised end to end through the CLI
// lifecycle harness in the main package tests.

type moderationOwnView struct {
	AccountID   string `json:"account_id"`
	DisplayName string `json:"display_name"`
	DeviceID    string `json:"device_id"`
	FriendCode  string `json:"friend_code"`
	ReportRef   string `json:"report_ref"`
}

type moderationParticipantView struct {
	ParticipantID string        `json:"participant_id"`
	Profile       onlineProfile `json:"profile"`
	ReportRef     string        `json:"report_ref"`
}

type moderationParticipantList struct {
	Participants []moderationParticipantView `json:"participants"`
}

type moderationCompactView struct {
	ParticipantID string        `json:"participant_id"`
	Profile       onlineProfile `json:"profile"`
	ReportRef     string        `json:"report_ref"`
}

type moderationRequestItemView struct {
	RequestID string                `json:"request_id"`
	From      moderationCompactView `json:"from"`
	To        moderationCompactView `json:"to"`
}

type moderationRequestsView struct {
	Incoming []moderationRequestItemView `json:"incoming"`
	Outgoing []moderationRequestItemView `json:"outgoing"`
}

type moderationFriendEntry struct {
	FriendCode  string  `json:"friend_code"`
	Mutual      bool    `json:"mutual"`
	DisplayName *string `json:"display_name"`
	ReportRef   *string `json:"report_ref"`
}

func assertReportRefShape(t *testing.T, what, ref string) {
	t.Helper()
	if len(ref) != 32 {
		t.Errorf("%s report_ref = %q, want exactly 32 lowercase hex characters", what, ref)
		return
	}
	for _, c := range ref {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			t.Errorf("%s report_ref = %q, want exactly 32 lowercase hex characters", what, ref)
			return
		}
	}
}

func moderationOwnViewOf(t *testing.T, h *svcHandle, token string) moderationOwnView {
	t.Helper()
	status, _, data := h.do(t, http.MethodGet, "/v1/account", nil, authHeaders(token, ""))
	expectStatus(t, "read own account", status, http.StatusOK, data)
	var view moderationOwnView
	decodeInto(t, data, &view)
	return view
}

// moderationFixtureAccount is one pre-attribution account row paired
// with the plaintext device credential a client would hold.
type moderationFixtureAccount struct {
	accountID   string
	deviceID    string
	deviceToken string
	friendCode  string
	displayName string
}

// buildSchemaFourFixture writes a database at the last
// pre-attribution schema carrying two accounts that share one
// display name, then migrates it with the production migrator. The
// seeded rows stand in for accounts registered before attribution
// existed; everything after the migrate call goes through the real
// server.
func buildSchemaFourFixture(t *testing.T, dir string, displayNames [2]string) (int, string, []moderationFixtureAccount) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(dir, "portemon.db")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- test-only temp directory path
	if err != nil {
		t.Fatal(err)
	}
	if closeErr := file.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	db, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { mustClose(t, db) }()

	serviceID := uuidpkg.New().String()
	epoch := uuidpkg.New().String()
	migrationNames := []string{
		"001_core.sql",
		"002_recovery_history.sql",
		"003_accounts_saves.sql",
		"004_trades.sql",
	}
	if writeErr := store.Write(ctx, db, func(tx *sql.Tx) error {
		if _, execErr := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
			version INTEGER PRIMARY KEY,
			name TEXT NOT NULL,
			sha256 TEXT NOT NULL,
			applied_at TEXT NOT NULL
		)`); execErr != nil {
			return execErr
		}
		return nil
	}); writeErr != nil {
		t.Fatalf("create migration ledger: %v", writeErr)
	}
	for i, name := range migrationNames {
		body, readErr := os.ReadFile(filepath.Join("..", "store", "migrations", name)) // #nosec G304 -- fixed fixture path inside the repository tree
		if readErr != nil {
			t.Fatal(readErr)
		}
		sum := sha256.Sum256(body)
		version := i + 1
		if writeErr := store.Write(ctx, db, func(tx *sql.Tx) error {
			if _, execErr := tx.ExecContext(ctx, string(body)); execErr != nil {
				return execErr
			}
			if version == 1 {
				if _, execErr := tx.ExecContext(ctx,
					"INSERT INTO server_meta (singleton, service_id, recovery_epoch) VALUES (1, ?, ?)",
					serviceID, epoch); execErr != nil {
					return execErr
				}
			}
			_, execErr := tx.ExecContext(ctx,
				"INSERT INTO schema_migrations (version, name, sha256, applied_at) VALUES (?, ?, ?, ?)",
				version, name, fmt.Sprintf("%x", sum), time.Now().UTC().Format(time.RFC3339))
			return execErr
		}); writeErr != nil {
			t.Fatalf("apply fixture migration %s: %v", name, writeErr)
		}
	}

	friendCodes := [2]string{"000000000001", "000000000002"}
	fixtures := make([]moderationFixtureAccount, 0, 2)
	for i, displayName := range displayNames {
		accountID := uuidpkg.New().String()
		deviceID := uuidpkg.New().String()
		token, tokenHash, mintErr := mintSecret(tokenPrefixDevice, "portemon-device-token-v1")
		if mintErr != nil {
			t.Fatal(mintErr)
		}
		recoveryHash := sha256.Sum256([]byte("schema-four-fixture-recovery\x00" + accountID))
		createdAt := int64(1700000000 + i)
		if writeErr := store.Write(ctx, db, func(tx *sql.Tx) error {
			if _, execErr := tx.ExecContext(ctx,
				"INSERT INTO accounts (id, display_name, friend_code, recovery_hash, created_at) VALUES (?, ?, ?, ?, ?)",
				accountID, displayName, friendCodes[i], recoveryHash[:], createdAt); execErr != nil {
				return execErr
			}
			_, execErr := tx.ExecContext(ctx,
				"INSERT INTO devices (id, account_id, name, token_hash, issued_epoch, created_at, revoked_at) VALUES (?, ?, ?, ?, ?, ?, NULL)",
				deviceID, accountID, "fixture-device", tokenHash, epoch, createdAt)
			return execErr
		}); writeErr != nil {
			t.Fatalf("seed fixture account: %v", writeErr)
		}
		fixtures = append(fixtures, moderationFixtureAccount{
			accountID:   accountID,
			deviceID:    deviceID,
			deviceToken: token,
			friendCode:  friendCodes[i],
			displayName: displayName,
		})
	}

	// The production migrator applies every migration through the
	// attribution backfill and then refuses the capability-column
	// migration while accounts exist (that refusal is proven by
	// the store migration tests). This fixture's subject is the
	// backfill, so it completes that final column step directly
	// and only then hands the database to the real server.
	migrateErr := store.Migrate(ctx, db)
	if migrateErr == nil {
		t.Fatal("migrate fixture database succeeded past the populated cutover, want refusal")
	}
	if !strings.Contains(migrateErr.Error(), "011_content_capabilities.sql") {
		t.Fatalf("migrate fixture database failed at %v, want the capability-column migration", migrateErr)
	}
	body, readErr := os.ReadFile(filepath.Join("..", "store", "migrations", "011_content_capabilities.sql")) // #nosec G304 -- fixed fixture path inside the repository tree
	if readErr != nil {
		t.Fatal(readErr)
	}
	sum := sha256.Sum256(body)
	if writeErr := store.Write(ctx, db, func(tx *sql.Tx) error {
		if _, execErr := tx.ExecContext(ctx, `ALTER TABLE save_versions
			ADD COLUMN required_capabilities_json TEXT NOT NULL DEFAULT '[]'
			CHECK (length(required_capabilities_json) BETWEEN 2 AND 4096
				AND json_valid(required_capabilities_json)
				AND json_type(required_capabilities_json) = 'array'
				AND json_array_length(required_capabilities_json) <= 128)`); execErr != nil {
			return execErr
		}
		_, execErr := tx.ExecContext(ctx,
			"INSERT INTO schema_migrations (version, name, sha256, applied_at) VALUES (?, ?, ?, ?)",
			11, "011_content_capabilities.sql", fmt.Sprintf("%x", sum), time.Now().UTC().Format(time.RFC3339))
		return execErr
	}); writeErr != nil {
		t.Fatalf("complete fixture capability column: %v", writeErr)
	}
	// The trade cutover migration carries the same populated
	// refusal, so this fixture completes its schema step directly
	// as well: the file's DDL without the guard statements, with
	// the ledger row carrying the file checksum.
	body012, readErr := os.ReadFile(filepath.Join("..", "store", "migrations", "012_qualified_trades.sql")) // #nosec G304 -- fixed fixture path inside the repository tree
	if readErr != nil {
		t.Fatal(readErr)
	}
	sum012 := sha256.Sum256(body012)
	ddlLines := make([]string, 0, len(body012))
	for _, line := range strings.Split(string(body012), "\n") {
		if strings.Contains(line, "capability_cutover_guard") {
			continue
		}
		ddlLines = append(ddlLines, line)
	}
	if writeErr := store.Write(ctx, db, func(tx *sql.Tx) error {
		if _, execErr := tx.ExecContext(ctx, strings.Join(ddlLines, "\n")); execErr != nil {
			return execErr
		}
		_, execErr := tx.ExecContext(ctx,
			"INSERT INTO schema_migrations (version, name, sha256, applied_at) VALUES (?, ?, ?, ?)",
			12, "012_qualified_trades.sql", fmt.Sprintf("%x", sum012), time.Now().UTC().Format(time.RFC3339))
		return execErr
	}); writeErr != nil {
		t.Fatalf("complete fixture qualified trades column: %v", writeErr)
	}
	// The qualified-terminal cutover carries the same refusal, so
	// this fixture completes its schema step directly as well.
	body013, readErr := os.ReadFile(filepath.Join("..", "store", "migrations", "013_qualified_terminal.sql")) // #nosec G304 -- fixed fixture path inside the repository tree
	if readErr != nil {
		t.Fatal(readErr)
	}
	sum013 := sha256.Sum256(body013)
	ddl013 := make([]string, 0, len(body013))
	for _, line := range strings.Split(string(body013), "\n") {
		if strings.Contains(line, "capability_cutover_guard") {
			continue
		}
		ddl013 = append(ddl013, line)
	}
	if writeErr := store.Write(ctx, db, func(tx *sql.Tx) error {
		if _, execErr := tx.ExecContext(ctx, strings.Join(ddl013, "\n")); execErr != nil {
			return execErr
		}
		_, execErr := tx.ExecContext(ctx,
			"INSERT INTO schema_migrations (version, name, sha256, applied_at) VALUES (?, ?, ?, ?)",
			13, "013_qualified_terminal.sql", fmt.Sprintf("%x", sum013), time.Now().UTC().Format(time.RFC3339))
		return execErr
	}); writeErr != nil {
		t.Fatalf("complete fixture qualified terminal schema: %v", writeErr)
	}
	// The competitive-ruleset cutover carries the same refusal, so
	// this fixture completes its schema step directly as well.
	body014, readErr := os.ReadFile(filepath.Join("..", "store", "migrations", "014_competitive_rulesets.sql")) // #nosec G304 -- fixed fixture path inside the repository tree
	if readErr != nil {
		t.Fatal(readErr)
	}
	sum014 := sha256.Sum256(body014)
	ddl014 := make([]string, 0, len(body014))
	for _, line := range strings.Split(string(body014), "\n") {
		if strings.Contains(line, "capability_cutover_guard") {
			continue
		}
		ddl014 = append(ddl014, line)
	}
	if writeErr := store.Write(ctx, db, func(tx *sql.Tx) error {
		if _, execErr := tx.ExecContext(ctx, strings.Join(ddl014, "\n")); execErr != nil {
			return execErr
		}
		_, execErr := tx.ExecContext(ctx,
			"INSERT INTO schema_migrations (version, name, sha256, applied_at) VALUES (?, ?, ?, ?)",
			14, "014_competitive_rulesets.sql", fmt.Sprintf("%x", sum014), time.Now().UTC().Format(time.RFC3339))
		return execErr
	}); writeErr != nil {
		t.Fatalf("complete fixture competitive pools schema: %v", writeErr)
	}
	version, versionErr := store.SchemaVersion(ctx, db, false)
	if versionErr != nil {
		t.Fatalf("read fixture schema version: %v", versionErr)
	}
	return version, epoch, fixtures
}

func moderationFixturePlayer(t *testing.T, fixture moderationFixtureAccount, trainer string) *onlinePlayer {
	t.Helper()
	return &onlinePlayer{
		acct: accountResponse{
			AccountID:     fixture.accountID,
			DeviceID:      fixture.deviceID,
			DeviceToken:   fixture.deviceToken,
			RecoveryEpoch: "",
			FriendCode:    fixture.friendCode,
		},
		playthrough: uuidpkg.New().String(),
		extraSave:   uuidpkg.New().String(),
		trainer:     trainer,
	}
}

func openStoppedDB(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := store.Open(context.Background(), filepath.Join(dir, "portemon.db"))
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// setModerationBanOffline applies the ban half of the operator
// transaction to a stopped database: the durable ban row and the
// revocation of every device. Pairing cleanup is deliberately not
// simulated here; the CLI lifecycle test proves the real command
// deletes approved pairings.
func setModerationBanOffline(t *testing.T, dir, accountID, reason string) {
	t.Helper()
	ctx := context.Background()
	db := openStoppedDB(t, dir)
	defer mustClose(t, db)
	now := time.Now().Unix()
	err := store.Write(ctx, db, func(tx *sql.Tx) error {
		res, execErr := tx.ExecContext(ctx,
			"UPDATE account_moderation SET banned_at = ?, reason = ? WHERE account_id = ?",
			now, reason, accountID)
		if execErr != nil {
			return execErr
		}
		affected, countErr := res.RowsAffected()
		if countErr != nil {
			return countErr
		}
		if affected != 1 {
			return fmt.Errorf("ban update touched %d rows, want exactly one moderation row", affected)
		}
		_, execErr = tx.ExecContext(ctx,
			"UPDATE devices SET revoked_at = ? WHERE account_id = ? AND revoked_at IS NULL",
			now, accountID)
		return execErr
	})
	if err != nil {
		t.Fatalf("apply offline ban: %v", err)
	}
}

func clearModerationBanOffline(t *testing.T, dir, accountID string) {
	t.Helper()
	ctx := context.Background()
	db := openStoppedDB(t, dir)
	defer mustClose(t, db)
	err := store.Write(ctx, db, func(tx *sql.Tx) error {
		res, execErr := tx.ExecContext(ctx,
			"UPDATE account_moderation SET banned_at = NULL, reason = NULL WHERE account_id = ?",
			accountID)
		if execErr != nil {
			return execErr
		}
		affected, countErr := res.RowsAffected()
		if countErr != nil {
			return countErr
		}
		if affected != 1 {
			return fmt.Errorf("unban update touched %d rows, want exactly one moderation row", affected)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("apply offline unban: %v", err)
	}
}

func moderationDeviceCount(t *testing.T, db *sql.DB, accountID string) int {
	t.Helper()
	var count int
	if err := db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM devices WHERE account_id = ?", accountID).Scan(&count); err != nil {
		t.Fatalf("count devices: %v", err)
	}
	return count
}

func TestModerationMigrationAttributionAndProjections(t *testing.T) {
	dir := t.TempDir()
	version, _, fixtures := buildSchemaFourFixture(t, dir, [2]string{"SameName", "SameName"})
	if version != 14 {
		t.Errorf("schema version after migrating the fixture = %d, want 14 with attribution, gift receipt, exchange, terminal, tower, attempt-generation, save-capability, qualified-trade, qualified-terminal, and competitive-ruleset migrations", version)
	}
	h := startSvc(t, dir, nil)

	// The completed feature is discoverable.
	status, _, data := h.do(t, http.MethodGet, "/v1/info", nil, nil)
	expectStatus(t, "read server info", status, http.StatusOK, data)
	var info struct {
		Features []string `json:"features"`
	}
	decodeInto(t, data, &info)
	featureListed := false
	for _, feature := range info.Features {
		if feature == "moderation" {
			featureListed = true
		}
	}
	if !featureListed {
		t.Errorf("info features = %v, want the moderation feature listed", info.Features)
	}

	// Both pre-attribution accounts sharing one display name receive
	// distinct server-minted references in their own account read.
	views := make([]moderationOwnView, len(fixtures))
	for i, fixture := range fixtures {
		views[i] = moderationOwnViewOf(t, h, fixture.deviceToken)
		assertReportRefShape(t, "fixture account", views[i].ReportRef)
		if views[i].AccountID != fixture.accountID || views[i].DeviceID != fixture.deviceID ||
			views[i].DisplayName != fixture.displayName || views[i].FriendCode != fixture.friendCode {
			t.Errorf("own view for fixture %d = %+v, want the seeded identity", i, views[i])
		}
	}
	if views[0].ReportRef != "" && views[0].ReportRef == views[1].ReportRef {
		t.Errorf("accounts sharing a display name share report_ref %q, want distinct references", views[0].ReportRef)
	}

	// A client cannot select its own reference: registration rejects
	// the unknown member outright.
	chosenRef := strings.Repeat("0", 32)
	attempt, _ := json.Marshal(map[string]any{
		"display_name": "SameName", "device_name": "chosen-ref-device", "report_ref": chosenRef,
	})
	status, _, data = h.do(t, http.MethodPost, "/v1/accounts", attempt, nil)
	if status != http.StatusBadRequest {
		t.Errorf("registration carrying a client-chosen report_ref = %d, want 400 (body: %s)", status, data)
	}

	// A newly registered account with the same display name receives
	// its own distinct reference.
	third := mustCreateAccount(t, h, "SameName", "third-device")
	thirdView := moderationOwnViewOf(t, h, third.DeviceToken)
	assertReportRefShape(t, "new registration", thirdView.ReportRef)
	for i, view := range views {
		if thirdView.ReportRef != "" && thirdView.ReportRef == view.ReportRef {
			t.Errorf("new registration shares report_ref with fixture account %d", i)
		}
	}

	// Presence projections carry only the server-owned reference of
	// the projected account, alongside the unchanged trainer name,
	// and never private identifiers.
	players := []*onlinePlayer{
		moderationFixturePlayer(t, fixtures[0], "AlphaTrainer"),
		moderationFixturePlayer(t, fixtures[1], "BravoTrainer"),
	}
	mustJoinPresence(t, h, players[0], "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, players[1], "union_room", defaultBattleAdvertisement())
	status, _, data = onlineDo(t, h, http.MethodGet,
		"/v1/presences/"+players[0].presenceID+"/participants?limit=20", nil,
		readHeaders(players[0].acct.DeviceToken))
	expectStatus(t, "list room participants", status, http.StatusOK, data)
	var participants moderationParticipantList
	decodeInto(t, data, &participants)
	foundPeer := false
	for _, participant := range participants.Participants {
		if participant.ParticipantID == players[1].presenceID {
			foundPeer = true
			assertReportRefShape(t, "room participant", participant.ReportRef)
			if participant.ReportRef != views[1].ReportRef || participant.Profile.TrainerName != "BravoTrainer" {
				t.Errorf("participant projection = %+v, want the peer reference and unchanged trainer name", participant)
			}
		}
	}
	if !foundPeer {
		t.Fatalf("peer fixture account missing from room participants: %s", data)
	}
	assertAbsentFromBytes(t, "participant list", data,
		fixtures[1].accountID, fixtures[1].deviceID, players[1].playthrough, fixtures[1].friendCode)

	// A reference smuggled into a client-supplied profile is either
	// refused or ignored: the projected reference stays the
	// server-minted one.
	thirdPlayer := &onlinePlayer{
		acct:        third,
		playthrough: uuidpkg.New().String(),
		trainer:     "GammaTrainer",
	}
	injectBody, marshalErr := json.Marshal(map[string]any{
		"facility":       "union_room",
		"playthrough_id": thirdPlayer.playthrough,
		"trade_seq":      "0",
		"profile": map[string]string{
			"game_id": "heartgold", "trainer_name": "GammaTrainer", "avatar_id": "avatar-01",
			"report_ref": chosenRef,
		},
		"advertisement": defaultBattleAdvertisement(),
	})
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	injectStatus, injectData, joined := joinPresenceExact(t, h, third.DeviceToken, injectBody, randomKey(t))
	if injectStatus == http.StatusCreated {
		thirdPlayer.presenceID = joined.PresenceID
		status, _, data = onlineDo(t, h, http.MethodGet,
			"/v1/presences/"+players[0].presenceID+"/participants?limit=20", nil,
			readHeaders(players[0].acct.DeviceToken))
		expectStatus(t, "list participants after profile injection attempt", status, http.StatusOK, data)
		decodeInto(t, data, &participants)
		for _, participant := range participants.Participants {
			if participant.ParticipantID == thirdPlayer.presenceID {
				if participant.ReportRef == chosenRef {
					t.Errorf("client-chosen report_ref captured in participant projection")
				}
				assertReportRefShape(t, "injected-profile participant", participant.ReportRef)
				if participant.ReportRef != thirdView.ReportRef {
					t.Errorf("participant projection ref = %q, want server-minted %q", participant.ReportRef, thirdView.ReportRef)
				}
			}
		}
	} else if injectStatus != http.StatusBadRequest {
		t.Fatalf("join carrying a client-chosen report_ref = %d, want 201 with the server reference or 400 (body: %s)", injectStatus, injectData)
	}

	// Invitation projections carry both sides' server references and
	// no private identifiers.
	createPairGroup(t, h, players[0], players[1], "trade", "trade")
	status, _, data = onlineDo(t, h, http.MethodGet,
		"/v1/presences/"+players[1].presenceID+"/requests", nil,
		readHeaders(players[1].acct.DeviceToken))
	expectStatus(t, "list invitations", status, http.StatusOK, data)
	var requests moderationRequestsView
	decodeInto(t, data, &requests)
	foundInvite := false
	for _, request := range requests.Incoming {
		if request.From.ParticipantID == players[0].presenceID && request.To.ParticipantID == players[1].presenceID {
			foundInvite = true
			assertReportRefShape(t, "invitation sender", request.From.ReportRef)
			assertReportRefShape(t, "invitation recipient", request.To.ReportRef)
			if request.From.ReportRef != views[0].ReportRef || request.To.ReportRef != views[1].ReportRef {
				t.Errorf("invitation projection refs = %q/%q, want %q/%q",
					request.From.ReportRef, request.To.ReportRef, views[0].ReportRef, views[1].ReportRef)
			}
			if request.From.Profile.TrainerName != "AlphaTrainer" || request.To.Profile.TrainerName != "BravoTrainer" {
				t.Errorf("invitation trainer names changed: %+v", request)
			}
		}
	}
	if !foundInvite {
		t.Fatalf("invitation from fixture account 0 to account 1 missing: %s", data)
	}
	assertAbsentFromBytes(t, "invitation list", data,
		fixtures[0].accountID, fixtures[0].deviceID, players[0].playthrough,
		fixtures[1].accountID, fixtures[1].deviceID, players[1].playthrough)

	// Mutual-friend entries carry the peer reference; a one-way
	// entry retains no profile and no reference.
	for _, tc := range []struct {
		token, code string
	}{
		{fixtures[0].deviceToken, fixtures[1].friendCode},
		{fixtures[1].deviceToken, fixtures[0].friendCode},
	} {
		st, body, _ := putFriend(t, h, tc.token, tc.code)
		expectStatus(t, "register mutual friend", st, http.StatusOK, body)
	}
	carol := mustCreateAccount(t, h, "Carol", "carol-device")
	st, body, _ := putFriend(t, h, fixtures[0].deviceToken, carol.FriendCode)
	expectStatus(t, "register one-way friend", st, http.StatusOK, body)
	status, _, data = h.do(t, http.MethodGet, "/v1/friends", nil, authHeaders(fixtures[0].deviceToken, ""))
	expectStatus(t, "list friends", status, http.StatusOK, data)
	var friendList struct {
		Friends []moderationFriendEntry `json:"friends"`
	}
	decodeInto(t, data, &friendList)
	sawMutual, sawOneWay := false, false
	for _, entry := range friendList.Friends {
		switch entry.FriendCode {
		case fixtures[1].friendCode:
			sawMutual = true
			if !entry.Mutual || entry.DisplayName == nil || *entry.DisplayName != "SameName" {
				t.Errorf("mutual entry = %+v, want mutual with the shared display name", entry)
			}
			ref := ""
			if entry.ReportRef != nil {
				ref = *entry.ReportRef
			}
			assertReportRefShape(t, "mutual friend", ref)
			if ref != views[1].ReportRef {
				t.Errorf("mutual friend ref = %q, want %q", ref, views[1].ReportRef)
			}
		case carol.FriendCode:
			sawOneWay = true
			if entry.Mutual {
				t.Errorf("one-way entry = %+v, want mutual=false", entry)
			}
			if entry.ReportRef != nil && *entry.ReportRef != "" {
				t.Errorf("one-way entry carries report_ref %q, want no profile reference", *entry.ReportRef)
			}
		}
	}
	if !sawMutual || !sawOneWay {
		t.Fatalf("friend roster missing entries (mutual=%v one_way=%v): %s", sawMutual, sawOneWay, data)
	}

	// References are immutable across a restart, and the operator
	// resolution from a reference lands on exactly the seeded
	// account despite the shared display name.
	h = h.restartSvc(t)
	for i, fixture := range fixtures {
		after := moderationOwnViewOf(t, h, fixture.deviceToken)
		assertReportRefShape(t, "fixture account after restart", after.ReportRef)
		if after.ReportRef != views[i].ReportRef {
			t.Errorf("fixture account %d report_ref changed across restart: %q -> %q", i, views[i].ReportRef, after.ReportRef)
		}
	}
	ctx := context.Background()
	var moderationRows, accountRows int
	if err := h.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM account_moderation").Scan(&moderationRows); err != nil {
		t.Fatalf("count attribution rows: %v", err)
	}
	if err := h.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM accounts").Scan(&accountRows); err != nil {
		t.Fatalf("count accounts: %v", err)
	}
	if moderationRows != accountRows {
		t.Errorf("attribution rows = %d, accounts = %d, want exactly one row per account", moderationRows, accountRows)
	}
	for i, fixture := range fixtures {
		var resolvedID, resolvedName string
		var storedRef string
		if err := h.db.QueryRowContext(ctx,
			"SELECT report_ref FROM account_moderation WHERE account_id = ?", fixture.accountID).
			Scan(&storedRef); err != nil {
			t.Fatalf("read stored reference for fixture account %d: %v", i, err)
		}
		if storedRef != views[i].ReportRef {
			t.Errorf("stored reference for fixture account %d = %q, want HTTP reference %q", i, storedRef, views[i].ReportRef)
		}
		if err := h.db.QueryRowContext(ctx,
			`SELECT a.id, a.display_name FROM account_moderation m
			 JOIN accounts a ON a.id = m.account_id WHERE m.report_ref = ?`, storedRef).
			Scan(&resolvedID, &resolvedName); err != nil {
			t.Fatalf("operator resolution of fixture reference %d: %v", i, err)
		}
		if resolvedID != fixture.accountID || resolvedName != fixture.displayName {
			t.Errorf("reference resolution = %s/%q, want %s/%q despite the shared display name",
				resolvedID, resolvedName, fixture.accountID, fixture.displayName)
		}
	}
}

func TestModerationBanCannotBeBypassed(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen, aliceClient, bobClient := startTradeClients(t, h, "union_room")

	// Alice holds a cloud save and a committed direct trade with
	// Bob before the ban lands.
	mustPutSave(t, h, alice.acct, alice.playthrough, uuidpkg.New().String(),
		saveBody(t, "0", "0", []byte("alice-save-before-ban")))
	tradeID := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, tradeID)
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 0, aliceClient.records()[0])
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, "1", 0, bobClient.records()[0])
	status, data, summary := confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, summary.Revision, *summary.ManifestSHA256)
	expectStatus(t, "alice confirms trade", status, http.StatusOK, data)
	status, data, summary = confirmTradeRaw(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, *summary.ManifestSHA256)
	expectStatus(t, "bob confirms trade", status, http.StatusOK, data)
	if summary.State != "committed" {
		t.Fatalf("trade state = %q, want committed before the ban", summary.State)
	}

	// Alice holds two devices and one approved, unclaimed pairing.
	alice.pairSecondDevice(t, h, "alice-tablet")
	secondToken := alice.second.DeviceToken
	status, data, created := createPairingRaw(t, h, "alice-late-device")
	expectStatus(t, "create late pairing", status, http.StatusCreated, data)
	status, data = approvePairing(t, h, alice.acct, created.Code)
	expectStatus(t, "approve late pairing", status, http.StatusOK, data)

	aliceView := moderationOwnViewOf(t, h, alice.acct.DeviceToken)
	assertReportRefShape(t, "banned-to-be account", aliceView.ReportRef)
	devicesBefore := moderationDeviceCount(t, h.db, alice.acct.AccountID)
	if devicesBefore != 2 {
		t.Fatalf("alice devices before ban = %d, want the two issued devices", devicesBefore)
	}

	// The operator stops the service and bans the account; the
	// service then restarts onto the banned database.
	dir := h.dir
	h.stop()
	setModerationBanOffline(t, dir, alice.acct.AccountID, "synthetic operator ban")
	h = startSvc(t, dir, nil)

	// Neither bearer credential authenticates any longer, while the
	// peer account is untouched.
	for name, token := range map[string]string{"primary": alice.acct.DeviceToken, "paired": secondToken} {
		st, body, _ := h.getAccount(t, token)
		if st != http.StatusUnauthorized {
			t.Errorf("banned %s device read own account = %d, want 401 (body: %s)", name, st, body)
		}
		assertErrorCode(t, "banned "+name+" device", body, st, "invalid_credentials")
	}
	st, body, _ := h.getAccount(t, bob.acct.DeviceToken)
	expectStatus(t, "peer account after ban", st, http.StatusOK, body)

	// Recovery with the correct key mints nothing while banned.
	recoverBody, err := json.Marshal(map[string]string{
		"account_id": alice.acct.AccountID, "recovery_key": alice.acct.RecoveryKey, "device_name": "alice-banned-recovery",
	})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data = h.do(t, http.MethodPost, "/v1/accounts/recover", recoverBody, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("recovery while banned = %d, want 401 (body: %s)", status, data)
	}
	if code := errorBodyOf(t, data).Code; code != "invalid_credentials" && code != "account_not_recoverable" {
		t.Errorf("recovery while banned code = %q, want invalid_credentials or account_not_recoverable", code)
	}
	if strings.Contains(string(data), "ptd_") {
		t.Errorf("recovery while banned leaked a device token: %s", data)
	}
	if got := moderationDeviceCount(t, h.db, alice.acct.AccountID); got != devicesBefore {
		t.Errorf("devices after refused recovery = %d, want unchanged %d", got, devicesBefore)
	}

	// The approved pairing cannot be claimed, and the attempt
	// consumes nothing and mints nothing.
	status, data, _ = claimPairing(t, h, created.PairingID, created.ClaimToken)
	if status == http.StatusOK || status == http.StatusCreated {
		t.Fatalf("pairing claim while banned = %d (%s), want refusal", status, data)
	}
	if strings.Contains(string(data), "ptd_") {
		t.Errorf("pairing claim while banned leaked a device token: %s", data)
	}
	if got := moderationDeviceCount(t, h.db, alice.acct.AccountID); got != devicesBefore {
		t.Errorf("devices after refused claim = %d, want unchanged %d", got, devicesBefore)
	}
	var pairingState string
	if err := h.db.QueryRowContext(context.Background(),
		"SELECT state FROM pairings WHERE id = ?", created.PairingID).Scan(&pairingState); err != nil {
		t.Fatalf("read pairing after refused claim (want it present and unconsumed): %v", err)
	}
	if pairingState != "approved" {
		t.Errorf("pairing state after refused claim = %q, want approved (not consumed)", pairingState)
	}

	// The ban erased nothing durable: Alice's save head remains,
	// and Bob still reads the committed terminal trade outcome.
	var saveHeads int
	if err := h.db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM save_heads WHERE account_id = ?", alice.acct.AccountID).Scan(&saveHeads); err != nil {
		t.Fatalf("count save heads after ban: %v", err)
	}
	if saveHeads != 1 {
		t.Errorf("alice save heads after ban = %d, want the pre-ban save retained", saveHeads)
	}
	outcome := mustTradeOutcome(t, h, bob.acct.DeviceToken, tradeID)
	if outcome.State != "committed" {
		t.Errorf("peer trade outcome after ban = %+v, want the committed decision retained", outcome)
	}

	// Unban is a second offline operator action. Devices revoked
	// by the ban stay revoked; recovery with the original key is
	// the way back in, onto the same account and reference.
	h.stop()
	clearModerationBanOffline(t, dir, alice.acct.AccountID)
	h = startSvc(t, dir, nil)
	for name, token := range map[string]string{"primary": alice.acct.DeviceToken, "paired": secondToken} {
		st, _, _ := h.getAccount(t, token)
		if st != http.StatusUnauthorized {
			t.Errorf("pre-ban %s device after unban = %d, want 401 (revocation survives unban)", name, st)
		}
	}
	recovered := recoverTradeAccount(t, h, alice.acct.AccountID, alice.acct.RecoveryKey, "alice-after-unban")
	st, body, view := h.getAccount(t, recovered.DeviceToken)
	expectStatus(t, "recovered account after unban", st, http.StatusOK, body)
	if view.AccountID != alice.acct.AccountID {
		t.Errorf("recovered account id = %q, want the banned account %q", view.AccountID, alice.acct.AccountID)
	}
	afterView := moderationOwnViewOf(t, h, recovered.DeviceToken)
	assertReportRefShape(t, "recovered account", afterView.ReportRef)
	if afterView.ReportRef != aliceView.ReportRef {
		t.Errorf("report_ref after ban/unban/recovery = %q, want the original %q", afterView.ReportRef, aliceView.ReportRef)
	}
}

// TestModerationOperatorValidationIdempotenceAndRevocation covers
// the domain-level operator functions: malformed references and
// reasons are typed refusals that mutate nothing, a ban revokes
// devices transactionally, a repeat ban keeps the first reason,
// and an unban never resurrects revoked devices.
func TestModerationOperatorValidationIdempotenceAndRevocation(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	ctx := context.Background()
	alice := mustCreateAccount(t, h, "ModerationTarget", "target-device")
	view := moderationOwnViewOf(t, h, alice.DeviceToken)
	ref := view.ReportRef
	assertReportRefShape(t, "operator target", ref)

	found, err := LookupModerationAccount(ctx, h.db, ref)
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if found.AccountID != alice.AccountID || found.DisplayName != "ModerationTarget" ||
		found.ReportRef != ref || found.Banned || found.BannedAt != nil || found.Reason != nil {
		t.Errorf("lookup = %+v, want the unbanned seeded account", found)
	}

	unknownRef := strings.Repeat("0", 32)
	for _, tc := range []struct {
		name string
		call func() error
		want error
	}{
		{"lookup non-hex", func() error { _, e := LookupModerationAccount(ctx, h.db, "not-a-reference"); return e }, ErrModerationInvalidRef},
		{"lookup uppercase", func() error { _, e := LookupModerationAccount(ctx, h.db, strings.Repeat("A", 32)); return e }, ErrModerationInvalidRef},
		{"lookup short", func() error { _, e := LookupModerationAccount(ctx, h.db, strings.Repeat("a", 31)); return e }, ErrModerationInvalidRef},
		{"lookup unknown", func() error { _, e := LookupModerationAccount(ctx, h.db, unknownRef); return e }, ErrModerationNotFound},
		{"ban empty reason", func() error { _, e := BanModerationAccount(ctx, h.db, ref, ""); return e }, ErrModerationInvalidReason},
		{"ban 257-scalar reason", func() error { _, e := BanModerationAccount(ctx, h.db, ref, strings.Repeat("é", 257)); return e }, ErrModerationInvalidReason},
		{"ban control reason", func() error { _, e := BanModerationAccount(ctx, h.db, ref, "bad\nreason"); return e }, ErrModerationInvalidReason},
		{"ban unknown ref", func() error { _, e := BanModerationAccount(ctx, h.db, unknownRef, "no such account"); return e }, ErrModerationNotFound},
		{"unban malformed ref", func() error { _, e := UnbanModerationAccount(ctx, h.db, "nope"); return e }, ErrModerationInvalidRef},
	} {
		if err := tc.call(); !errors.Is(err, tc.want) {
			t.Errorf("%s error = %v, want %v", tc.name, err, tc.want)
		}
	}
	after, err := LookupModerationAccount(ctx, h.db, ref)
	if err != nil {
		t.Fatalf("lookup after malformed calls: %v", err)
	}
	if after.Banned || after.Reason != nil {
		t.Errorf("malformed operator calls mutated ban state: %+v", after)
	}
	if st, _, _ := h.getAccount(t, alice.DeviceToken); st != http.StatusOK {
		t.Errorf("account after malformed calls = %d, want 200 (no mutation)", st)
	}

	banned, err := BanModerationAccount(ctx, h.db, ref, "first recorded reason")
	if err != nil {
		t.Fatalf("ban: %v", err)
	}
	if !banned.Banned || banned.BannedAt == nil || banned.Reason == nil || *banned.Reason != "first recorded reason" {
		t.Errorf("ban result = %+v, want banned with the first reason", banned)
	}
	var revoked int
	if err := h.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM devices WHERE account_id = ? AND revoked_at IS NOT NULL", alice.AccountID).Scan(&revoked); err != nil {
		t.Fatal(err)
	}
	if revoked != 1 {
		t.Errorf("revoked devices after ban = %d, want the one active device revoked", revoked)
	}
	repeat, err := BanModerationAccount(ctx, h.db, ref, "a different reason")
	if err != nil {
		t.Fatalf("repeat ban: %v", err)
	}
	if repeat.Reason == nil || *repeat.Reason != "first recorded reason" {
		t.Errorf("repeat ban reason = %v, want the first reason unchanged", repeat.Reason)
	}
	if st, body, _ := h.getAccount(t, alice.DeviceToken); st != http.StatusUnauthorized {
		t.Errorf("banned account read = %d, want 401 (body: %s)", st, body)
	}

	unbanned, err := UnbanModerationAccount(ctx, h.db, ref)
	if err != nil {
		t.Fatalf("unban: %v", err)
	}
	if unbanned.Banned || unbanned.BannedAt != nil || unbanned.Reason != nil {
		t.Errorf("unban result = %+v, want ban fields cleared", unbanned)
	}
	if err := h.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM devices WHERE account_id = ? AND revoked_at IS NOT NULL", alice.AccountID).Scan(&revoked); err != nil {
		t.Fatal(err)
	}
	if revoked != 1 {
		t.Errorf("revoked devices after unban = %d, want revocation to survive unban", revoked)
	}
	if st, _, _ := h.getAccount(t, alice.DeviceToken); st != http.StatusUnauthorized {
		t.Errorf("pre-ban device after unban = %d, want 401", st)
	}
}

// TestModerationMissingRowFailsClosedAndDuplicateRefRejected proves
// the eligibility join fails closed when the moderation row is
// absent, and that the unique reference cannot be duplicated.
func TestModerationMissingRowFailsClosedAndDuplicateRefRejected(t *testing.T) {
	dir := t.TempDir()
	h := startSvc(t, dir, nil)
	ctx := context.Background()
	alice := mustCreateAccount(t, h, "MissingRowTarget", "missing-device")
	bob := mustCreateAccount(t, h, "DuplicateRefPeer", "peer-device")
	aliceRef := moderationOwnViewOf(t, h, alice.DeviceToken).ReportRef
	bobRef := moderationOwnViewOf(t, h, bob.DeviceToken).ReportRef

	// A second moderation row cannot claim another account's
	// reference; the rejection rolls back with no partial state.
	duplicateErr := store.Write(ctx, h.db, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx,
			"UPDATE account_moderation SET report_ref = ? WHERE account_id = ?",
			aliceRef, bob.AccountID)
		return execErr
	})
	if duplicateErr == nil {
		t.Fatal("duplicate report_ref update succeeded, want the unique constraint to refuse")
	}
	var storedBobRef string
	if err := h.db.QueryRowContext(ctx,
		"SELECT report_ref FROM account_moderation WHERE account_id = ?", bob.AccountID).Scan(&storedBobRef); err != nil {
		t.Fatal(err)
	}
	if storedBobRef != bobRef {
		t.Errorf("peer reference after refused duplicate = %q, want unchanged %q", storedBobRef, bobRef)
	}

	// Remove Alice's moderation row while stopped; authentication
	// and recovery both fail closed afterwards.
	h.stop()
	db := openStoppedDB(t, dir)
	deleteErr := store.Write(ctx, db, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx, "DELETE FROM account_moderation WHERE account_id = ?", alice.AccountID)
		return execErr
	})
	mustClose(t, db)
	if deleteErr != nil {
		t.Fatalf("delete moderation row: %v", deleteErr)
	}

	h = startSvc(t, dir, nil)
	st, body, _ := h.getAccount(t, alice.DeviceToken)
	if st != http.StatusUnauthorized {
		t.Fatalf("missing-row account read = %d, want 401 (body: %s)", st, body)
	}
	assertErrorCode(t, "missing-row account", body, st, "invalid_credentials")
	recoverBody, err := json.Marshal(map[string]string{
		"account_id": alice.AccountID, "recovery_key": alice.RecoveryKey, "device_name": "missing-row-recovery",
	})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data := h.do(t, http.MethodPost, "/v1/accounts/recover", recoverBody, nil)
	if status != http.StatusUnauthorized {
		t.Errorf("missing-row recovery = %d, want 401 (body: %s)", status, data)
	}
	if got := moderationDeviceCount(t, h.db, alice.AccountID); got != 1 {
		t.Errorf("devices after refused missing-row recovery = %d, want unchanged 1", got)
	}
	if st, _, _ := h.getAccount(t, bob.DeviceToken); st != http.StatusOK {
		t.Errorf("peer account after missing-row removal = %d, want 200", st)
	}
}

// TestModerationDatabaseErrorIsNotInvalidCredentials proves a
// storage failure during authentication stays distinguishable from
// bad credentials, so callers surface unavailable rather than a
// false unauthorized.
func TestModerationDatabaseErrorIsNotInvalidCredentials(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "DatabaseErrorTarget", "error-device")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := h.srv.authenticate(ctx, alice.DeviceToken)
	if err == nil {
		t.Fatal("authenticate with a canceled context succeeded, want a database error")
	}
	var apiErr *apiError
	if errors.As(err, &apiErr) {
		t.Errorf("authenticate database error = typed %q, want a raw error distinct from invalid credentials", apiErr.Code)
	}
}
