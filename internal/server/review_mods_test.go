package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Regression coverage for the mods-branch review findings M01,
// M03, M04, M05, and M06.

func modsDomainCounts(t *testing.T, h *svcHandle, accountID string) (int64, int64) {
	t.Helper()
	ctx := context.Background()
	tx, err := h.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	account, global, err := domainItemCountsTx(ctx, tx, accountID)
	if err != nil {
		t.Fatal(err)
	}
	return account, global
}

// M01: a ranked challenge prefunds its publishing result. With
// only two item slots the first ranked challenge (rank +
// challenge + reserved team) is refused atomically; with three
// it is admitted and a publishing completion at capacity does
// not grow the aggregate.
func TestTowerRankedChallengePrefundsPublishingResult(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	cfg.StorageBudgetItems = 2
	h := startSvcCfg(t, dir, nil, cfg)
	installGiftClock(h, giftEpoch.Add(5*time.Hour))
	alice := mustCreateAccount(t, h, "PrefundAlice", "prefund-alice-phone")
	pt := uuidpkg.New().String()
	challengeID := uuidpkg.New().String()
	status, data := towerCreate(t, h, alice.DeviceToken, pt, 1, 1, "ranked", challengeID)
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "quota_exceeded" {
		t.Fatalf("ranked create with two slots = %d (%s), want 409 quota_exceeded", status, data)
	}
	var challenges int
	if err := h.db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM tower_challenges").Scan(&challenges); err != nil {
		t.Fatal(err)
	}
	if challenges != 0 {
		t.Fatalf("refused ranked create left %d challenge rows, want none", challenges)
	}
	h.stop()

	dir3 := t.TempDir()
	cfg3 := testConfig(dir3)
	cfg3.StorageBudgetItems = 3
	h3 := startSvcCfg(t, dir3, nil, cfg3)
	defer h3.stop()
	installGiftClock(h3, giftEpoch.Add(5*time.Hour))
	bob := mustCreateAccount(t, h3, "PrefundBob", "prefund-bob-phone")
	pt3 := uuidpkg.New().String()
	challenge3 := uuidpkg.New().String()
	status, data = towerCreate(t, h3, bob.DeviceToken, pt3, 1, 1, "ranked", challenge3)
	expectStatus(t, "ranked create with three slots", status, http.StatusCreated, data)
	if account, _ := modsDomainCounts(t, h3, bob.AccountID); account != 3 {
		t.Fatalf("charged items after ranked create = %d, want 3 (rank + challenge + reserved team)", account)
	}
	digest := towerDigest(towerChallengeObj(giftDecodeObject(t, data)))
	status, data = towerSubmitResult(t, h3, bob.DeviceToken, challenge3,
		towerResultBody(t, digest, 7, true, "BobTrainer", [3]int{25, 133, 150}), uuidpkg.New().String())
	expectStatus(t, "publishing result at capacity", status, http.StatusOK, data)
	if account, _ := modsDomainCounts(t, h3, bob.AccountID); account != 3 {
		t.Fatalf("charged items after publishing result = %d, want 3 (rank + challenge + team; reservation consumed)", account)
	}
}

// M01: a GTS deposit prefunds listing + deposit operation +
// completion. Two slots refuse the deposit; three admit it and
// a withdrawal at capacity consumes the reservation.
func TestGTSDepositPrefundsCompletion(t *testing.T) {
	offered := gtsTestMon{label: "prefund-offered", species: 25, level: 10, gender: "male"}
	wanted := gtsWanted(133, "any", 5, 50)

	dir := t.TempDir()
	cfg := testConfig(dir)
	cfg.StorageBudgetItems = 2
	h := startSvcCfg(t, dir, nil, cfg)
	seller := mustCreateAccount(t, h, "PrefundSeller", "prefund-seller-phone")
	pt := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, seller.DeviceToken, pt)
	listingID := uuidpkg.New().String()
	opID := uuidpkg.New().String()
	body := gtsDepositBody(t, h, pt, listingID, opID, "0", "PrefundSeller", offered, wanted)
	status, data := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", body, opID)
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "quota_exceeded" {
		t.Fatalf("deposit with two slots = %d (%s), want 409 quota_exceeded", status, data)
	}
	h.stop()

	dir3 := t.TempDir()
	cfg3 := testConfig(dir3)
	cfg3.StorageBudgetItems = 3
	h3 := startSvcCfg(t, dir3, nil, cfg3)
	defer h3.stop()
	seller3 := mustCreateAccount(t, h3, "PrefundSeller3", "prefund-seller3-phone")
	pt3 := uuidpkg.New().String()
	listing3 := uuidpkg.New().String()
	gtsMustDeposit(t, h3, seller3.DeviceToken, pt3, listing3, uuidpkg.New().String(), "0", "PrefundSeller3", offered, wanted)
	if account, _ := modsDomainCounts(t, h3, seller3.AccountID); account != 3 {
		t.Fatalf("charged items after deposit = %d, want 3 (listing + deposit + reserved completion)", account)
	}
	withdrawOp := uuidpkg.New().String()
	status, data = gtsDoOp(t, h3, seller3.DeviceToken, "/v1/gts/listings/"+listing3+"/withdraw",
		gtsSimpleBody(t, h3, pt3, withdrawOp, "1"), withdrawOp)
	expectStatus(t, "withdraw at capacity", status, http.StatusCreated, data)
	if account, _ := modsDomainCounts(t, h3, seller3.AccountID); account != 3 {
		t.Fatalf("charged items after withdrawal = %d, want 3 (listing + deposit + withdrawal; reservation consumed)", account)
	}
}

// M04: Tower state reports coherent rank/challenge pairs. Pool
// B discovers pool A's outstanding challenge; after a
// publishing seven-win result both pools report their settled
// ranks with no current challenge. No mixed pair appears.
func TestTowerStateCoherentRankAndChallenge(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	defer h.stop()
	installGiftClock(h, giftEpoch.Add(5*time.Hour))
	alice := mustCreateAccount(t, h, "CoherentAlice", "coherent-alice-phone")
	pt := uuidpkg.New().String()
	challengeID := uuidpkg.New().String()
	status, data := towerCreate(t, h, alice.DeviceToken, pt, 1, 1, "ranked", challengeID)
	expectStatus(t, "create ranked challenge", status, http.StatusCreated, data)

	assertState := func(rule string, wantRank int64, wantChallenge string) {
		t.Helper()
		st, d, state := towerStateQualified(t, h, alice.DeviceToken, pt, rule)
		expectStatus(t, "read tower state", st, http.StatusOK, d)
		if got := towerRankOf(t, "state rank", state); got != wantRank {
			t.Fatalf("state(%s) rank = %d, want %d (body: %s)", rule, got, wantRank, d)
		}
		if got := towerCurrentChallenge(state); got != wantChallenge {
			t.Fatalf("state(%s) current challenge = %q, want %q (body: %s)", rule, got, wantChallenge, d)
		}
		if wantChallenge != "" {
			ruleRaw, ok := state["current_challenge_ruleset"].(string)
			if !ok || ruleRaw != towerDefaultRule {
				t.Fatalf("state(%s) current challenge ruleset = %v, want %q", rule, state["current_challenge_ruleset"], towerDefaultRule)
			}
		}
	}
	assertState(towerDefaultRule, 1, challengeID)
	// Pool B has its own (absent, default-1) rank but discovers
	// the cross-pool outstanding challenge.
	assertState("custom-rules@1", 1, challengeID)

	digest := towerDigest(towerChallengeObj(giftDecodeObject(t, data)))
	status, data = towerSubmitResult(t, h, alice.DeviceToken, challengeID,
		towerResultBody(t, digest, 7, true, "AliceTrainer", [3]int{25, 133, 150}), uuidpkg.New().String())
	expectStatus(t, "publishing seven-win result", status, http.StatusOK, data)
	assertState(towerDefaultRule, 2, "")
	assertState("custom-rules@1", 1, "")

	// Absent playthrough remains 404.
	st, _, state := towerStateQualified(t, h, alice.DeviceToken, uuidpkg.New().String(), towerDefaultRule)
	if st != http.StatusNotFound || state != nil {
		t.Fatalf("absent playthrough state = %d (%v), want 404", st, state)
	}
}

// M03: more than twenty distinct qualified species aggregate in
// SQL to exactly the bounded top 20 with binary key tie-breaks;
// the gen4:0 sentinel never stands in species groups, and
// other-pool rows never leak in.
func TestTerminalRankingsSpeciesTopTwentyInSQL(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	defer h.stop()
	installGiftClock(h, giftEpoch.Add(24*time.Hour))
	viewer := mustCreateAccount(t, h, "TopViewer", "top-viewer-phone")
	status, data, rankings := terminalRankingsGetRule(t, h, viewer.DeviceToken, "gen4-retail@1")
	expectStatus(t, "read rankings", status, http.StatusOK, data)
	week := terminalRankWeek(t, rankings)
	records := terminalSelectedRecordIDs(t, rankings)
	recordID := records[0]

	// Thirty account creations from one loopback peer exceed the
	// per-IP issuance burst (5, refill 5/min); refill the buckets
	// instead of sleeping out production refill rates. See
	// fastForwardLimiter. The limiter itself stays covered by the
	// account tests that assert limiting.
	seedAccount := func(display, device string) accountResponse {
		h.fastForwardLimiter()
		return mustCreateAccount(t, h, display, device)
	}

	insert := func(acct accountResponse, trainerType, month int, species string, value int64, rule string) {
		t.Helper()
		if _, err := h.db.ExecContext(context.Background(),
			`INSERT INTO terminal_rankings (account_id, week, competition_ruleset, record_id, trainer_type, birth_month, favorite_species, value, profile_json, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, '{}', 0)`,
			acct.AccountID, week, rule, recordID, trainerType, month, species, value); err != nil {
			t.Fatal(err)
		}
	}
	// 25 distinct namespaces with descending totals 100..76,
	// plus a tied pair at 50 exercising binary key order.
	for i := 0; i < 25; i++ {
		acct := seedAccount(fmt.Sprintf("Top%02d", i), fmt.Sprintf("top-phone-%02d", i))
		insert(acct, i%16, i%12+1, fmt.Sprintf("species.ns%02d@1:%d", i, 100+i), int64(100-i), "gen4-retail@1")
	}
	tieA := seedAccount("TieA", "tie-a-phone")
	insert(tieA, 1, 1, "aaa@1:7", 50, "gen4-retail@1")
	tieB := seedAccount("TieB", "tie-b-phone")
	insert(tieB, 1, 1, "bbb@1:7", 50, "gen4-retail@1")
	sentinel := seedAccount("Sentinel", "sentinel-phone")
	insert(sentinel, 2, 2, "gen4:0", 9999, "gen4-retail@1")
	otherPool := seedAccount("OtherPool", "other-pool-phone")
	insert(otherPool, 3, 3, "species.other@1:1", 9999, "custom-rules@1")
	// A second record row for tieA proves per-record scoping:
	// record 2's species total must not merge into record 1.
	if _, err := h.db.ExecContext(context.Background(),
		`INSERT INTO terminal_rankings (account_id, week, competition_ruleset, record_id, trainer_type, birth_month, favorite_species, value, profile_json, updated_at)
		 VALUES (?, ?, 'gen4-retail@1', ?, 1, 1, 'aaa@1:7', 12345, '{}', 0)`,
		tieA.AccountID, week, records[1]); err != nil {
		t.Fatal(err)
	}

	status, data, rankings = terminalRankingsGetRule(t, h, viewer.DeviceToken, "gen4-retail@1")
	expectStatus(t, "read rankings after inserts", status, http.StatusOK, data)
	current := terminalSection(rankings, "standings")
	if current == nil {
		t.Fatalf("rankings carry no standings section: %s", data)
	}
	keys, scores := terminalFavSpecies(t, current, 0)
	if len(keys) != terminalSpeciesTopCount {
		t.Fatalf("species standings = %d entries, want the bounded top %d: %v", len(keys), terminalSpeciesTopCount, keys)
	}
	for i := 0; i < terminalSpeciesTopCount; i++ {
		wantKey := fmt.Sprintf("species.ns%02d@1:%d", i, 100+i)
		if keys[i] != wantKey || scores[i] != int64(100-i) {
			t.Fatalf("species[%d] = %s/%d, want %s/%d (all: %v)", i, keys[i], scores[i], wantKey, 100-i, keys)
		}
	}
	for _, key := range keys {
		if key == "gen4:0" || key == "species.other@1:1" || key == "aaa@1:7" || key == "bbb@1:7" {
			t.Fatalf("species standings carry out-of-scope key %q: %v", key, keys)
		}
	}
	// Trainer-type marginal for type 1 on record 0: ns01 (99)
	// + ns17 (83) + the tied pair (50+50) = 282.
	terminalAssertGroupScores(t, "trainer type 1 marginal", current, "trainer_type", 1, records, []int64{282, 12345, 0}, false)
}

// M05 (unit boundaries): semantically invalid stored capability
// sets and stored terminal projections fail as plain internal
// errors, never as client request errors.
func TestStoredCapabilityValidationIsNotClientError(t *testing.T) {
	for _, stored := range []string{`["a","a"]`, `["b","a"]`, `["gen4"]`, `["bad cap"]`} {
		_, err := decodeStoredCapabilitySet(stored, maxRecordCapabilities)
		if err == nil {
			t.Fatalf("stored set %s decoded cleanly, want refusal", stored)
		}
		var apiErr *apiError
		if errors.As(err, &apiErr) {
			t.Fatalf("stored set %s error unwraps to client error %q, want internal", stored, apiErr.Code)
		}
	}
	if _, err := decodeStoredCapabilitySet(`["a"]`, maxRecordCapabilities); err != nil {
		t.Fatalf("valid stored set refused: %v", err)
	}

	pub := terminalPublicationRow{
		id:                uuidpkg.New().String(),
		kind:              terminalKindDressUp,
		profileJSON:       `{"game_id":"heartgold","trainer_name":"T","avatar_id":"avatar-01","language":"eng","country":1,"region":2,"report_ref":"x"}`,
		species:           sql.NullString{String: "species.gen5@1:494", Valid: true},
		compatibilityJSON: `{"required_capabilities":[]}`,
		createdAt:         1,
	}
	if _, err := terminalHeaderFromRow(pub, nil); err == nil {
		t.Fatal("header with a non-base species missing its required capability succeeded, want fail-closed")
	} else {
		var apiErr *apiError
		if errors.As(err, &apiErr) {
			t.Fatalf("stored terminal projection error unwraps to client error %q, want internal", apiErr.Code)
		}
	}
	pub.compatibilityJSON = `{"required_capabilities":["species.gen5@1"]}`
	header, err := terminalHeaderFromRow(pub, nil)
	if err != nil {
		t.Fatalf("header with covered species refused: %v", err)
	}
	if len(header.Species) != 1 || header.Species[0].Namespace != "species.gen5@1" {
		t.Fatalf("header species = %v, want the covered qualified species", header.Species)
	}
}

// M05 (HTTP): a corrupted stored seller capability array makes
// exchange fail internally with no settlement mutation; a
// corrupted tower team sidecar makes the leader read fail
// internally instead of succeeding misleadingly.
func TestStoredCorruptionFailsInternally(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	defer h.stop()
	installGiftClock(h, giftEpoch.Add(5*time.Hour))
	offered := gtsTestMon{label: "corrupt-offered", species: 25, level: 10, gender: "male"}
	bought := gtsTestMon{label: "corrupt-bought", species: 133, level: 20, gender: "female"}
	wanted := gtsWanted(133, "any", 5, 50)

	seller := mustCreateAccount(t, h, "CorruptSeller", "corrupt-seller-phone")
	sellerPT := uuidpkg.New().String()
	listingID := uuidpkg.New().String()
	gtsMustDeposit(t, h, seller.DeviceToken, sellerPT, listingID, uuidpkg.New().String(), "0", "CorruptSeller", offered, wanted)
	if _, err := h.db.ExecContext(context.Background(),
		"UPDATE gts_listings SET seller_capabilities_json = ? WHERE id = ?", `["a","a"]`, listingID); err != nil {
		t.Fatal(err)
	}
	buyer := mustCreateAccount(t, h, "CorruptBuyer", "corrupt-buyer-phone")
	buyerPT := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, buyer.DeviceToken, buyerPT)
	opID := uuidpkg.New().String()
	status, data := gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/listings/"+listingID+"/exchange",
		gtsExchangeBody(t, h, buyerPT, opID, "0", bought, offered), opID)
	if status == http.StatusBadRequest || status == http.StatusConflict {
		t.Fatalf("exchange against corrupt stored capabilities = %d (%s), want an internal failure", status, data)
	}
	expectStatus(t, "exchange against corrupt stored capabilities", status, http.StatusServiceUnavailable, data)
	var state string
	if err := h.db.QueryRowContext(context.Background(), "SELECT state FROM gts_listings WHERE id = ?", listingID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "open" {
		t.Fatalf("listing state after corrupt exchange = %q, want open (no settlement)", state)
	}
	var ops int
	if err := h.db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM gts_operations WHERE id = ?", opID).Scan(&ops); err != nil {
		t.Fatal(err)
	}
	if ops != 0 {
		t.Fatal("corrupt exchange committed an operation row")
	}

	// Tower leader read against a team whose stored sidecar
	// disagrees with its canonical team bytes.
	leader := mustCreateAccount(t, h, "CorruptLeader", "corrupt-leader-phone")
	pt := uuidpkg.New().String()
	towerPublish(t, h, leader, pt, "LeaderTrainer", 1, 1, 7, [3]int{25, 133, 150})
	if _, err := h.db.ExecContext(context.Background(),
		"UPDATE tower_teams SET required_capabilities_json = ? WHERE owner_account_id = ?", `["a"]`, leader.AccountID); err != nil {
		t.Fatal(err)
	}
	status, data = towerGet(t, h, leader.DeviceToken, "/v1/wifi-tower/leaders?rank=1&competition_ruleset=gen4-retail@1&capabilities=a")
	if status == http.StatusOK {
		t.Fatalf("leaders against corrupt sidecar succeeded: %s", data)
	}
	expectStatus(t, "leaders against corrupt sidecar", status, http.StatusServiceUnavailable, data)
}

// M06: legitimate capability identifiers containing private
// field-name substrings are public values, not leaks. A
// manifest advertising and requiring them encodes and digests
// normally, and its JSON structure carries no private member.
func TestTradeManifestAllowsCapabilityLabelsWithPrivateSubstrings(t *testing.T) {
	contract := sessionContract{
		ID: "contract-1", Revision: "1", Facility: "union_room", Kind: "trade", Format: "trade",
		Ruleset:      "private",
		Capabilities: map[string]string{"example.account_id@1": "supported", "local_save_sha256": "supported"},
		Participants: []contractParticipant{
			{Seat: 0, ParticipantID: "p0", Battlers: []int{}},
			{Seat: 1, ParticipantID: "p1", Battlers: []int{}},
		},
	}
	body, digest, err := encodeTradeManifest("svc", "epoch",
		"11111111-1111-4111-8111-111111111111", 2, "2030-01-01T00:00:00Z", contract,
		[]manifestOfferInput{
			{Seat: 0, PartyRevision: 1, PartySlot: 0, MonSchema: tradeMonSchema, MonBlob: []byte("alpha"), RequiredCapabilities: []string{"example.account_id@1"}},
			{Seat: 1, PartyRevision: 1, PartySlot: 1, MonSchema: tradeMonSchema, MonBlob: []byte("beta"), RequiredCapabilities: []string{"local_save_sha256"}},
		})
	if err != nil {
		t.Fatalf("manifest with substring-bearing capability labels refused: %v", err)
	}
	if sha256.Sum256(body) != digest {
		t.Fatal("manifest digest does not bind its bytes")
	}
	if !strings.Contains(string(body), "example.account_id@1") {
		t.Fatalf("manifest dropped the public capability label: %s", body)
	}
	// Structural privacy: schema-owned objects carry exactly
	// their typed members and no private identity member.
	var manifest map[string]stdjson.RawMessage
	if err := stdjson.Unmarshal(body, &manifest); err != nil {
		t.Fatal(err)
	}
	for key := range manifest {
		switch key {
		case "format", "service_id", "recovery_epoch", "trade_id", "revision", "expires_at", "contract", "offers":
		default:
			t.Fatalf("manifest carries unexpected member %q", key)
		}
	}
	var offers []map[string]stdjson.RawMessage
	if err := stdjson.Unmarshal(manifest["offers"], &offers); err != nil {
		t.Fatal(err)
	}
	if len(offers) != 2 {
		t.Fatalf("manifest offers = %d, want 2", len(offers))
	}
	for _, offer := range offers {
		for key := range offer {
			switch key {
			case "seat", "party_revision", "party_slot", "mon_schema", "mon_base64", "sha256", "required_capabilities":
			default:
				t.Fatalf("manifest offer carries unexpected member %q", key)
			}
		}
	}
}
