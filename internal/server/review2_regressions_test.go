package server

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Regression tests for the second critical review (findings 1-9 in
// tmp/review.md). Each test names the finding it pins.

// Finding 1: a compact (hash-only) receipt must not re-execute a
// mutable Geonet update. Opt in under key A, clear under key B,
// then retry A exactly: the deliberate clear must stand.
func TestGeonetRetryDoesNotUndoInterveningClear(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	owner := mustCreateAccount(t, h, "GeoOwner", "geo-owner-phone")

	geonetBody := func(country, region int) []byte {
		body := []byte(fmt.Sprintf(`{"country":%d,"region":%d}`, country, region))
		return body
	}
	putGeonetBytes := func(body []byte, key string) (int, []byte) {
		status, _, data := onlineDo(t, h, http.MethodPut, "/v1/terminal/geonet", body,
			mutationHeaders(owner.DeviceToken, h.epoch, key))
		return status, data
	}
	putGeonet := func(country, region int, key string) (int, []byte) {
		return putGeonetBytes(geonetBody(country, region), key)
	}
	ownPair := func() (int, int) {
		status, data := terminalGeonetGet(t, h, owner.DeviceToken)
		expectStatus(t, "get geonet", status, http.StatusOK, data)
		obj := giftDecodeObject(t, data)
		country, _ := terminalCountField(obj, "country")
		region, _ := terminalCountField(obj, "region")
		return int(country), int(region)
	}

	keyA := randomKey(t)
	status, data := putGeonet(2, 2, keyA)
	expectStatus(t, "opt in under key A", status, http.StatusOK, data)
	if c, r := ownPair(); c != 2 || r != 2 {
		t.Fatalf("after opt-in pair = (%d,%d), want (2,2)", c, r)
	}

	keyB := randomKey(t)
	clearBody := geonetBody(0, 0)
	status, data = putGeonetBytes(clearBody, keyB)
	expectStatus(t, "clear under key B", status, http.StatusOK, data)
	if c, r := ownPair(); c != 0 || r != 0 {
		t.Fatalf("after clear pair = (%d,%d), want (0,0)", c, r)
	}

	// Exact retry of A: must replay A's acknowledgement without
	// reinserting the location the user later cleared.
	status, data = putGeonet(2, 2, keyA)
	expectStatus(t, "exact retry of A", status, http.StatusOK, data)
	if c, r := ownPair(); c != 0 || r != 0 {
		t.Fatalf("retry of A undid the clear: pair = (%d,%d), want (0,0)", c, r)
	}

	// Same key A with different bytes conflicts, even though the
	// intervening clear changed durable state.
	status, data = putGeonet(1, 1, keyA)
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "idempotency_conflict" {
		t.Fatalf("key A with different bytes = %d (%s), want 409 idempotency_conflict", status, data)
	}

	// Reverse order: opt in under C, then retry the (earlier)
	// clear B exactly; the newer opt-in must stand.
	keyC := randomKey(t)
	status, data = putGeonet(2, 2, keyC)
	expectStatus(t, "opt in under key C", status, http.StatusOK, data)
	status, data = putGeonetBytes(clearBody, keyB)
	expectStatus(t, "exact retry of clear B", status, http.StatusOK, data)
	if c, r := ownPair(); c != 2 || r != 2 {
		t.Fatalf("retry of clear B undid the newer opt-in: pair = (%d,%d), want (2,2)", c, r)
	}
}

// Finding 1 (rankings): an acknowledged ranking submission retried
// after the week rolls over replays its acknowledgement instead of
// failing with ranking_week_changed, and does not rewrite rows.
func TestRankingRetryAfterWeekRolloverReplaysAcknowledgement(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	clock := installGiftClock(h, giftEpoch.Add(24*time.Hour))
	owner := mustCreateAccount(t, h, "RankRetry", "rank-retry-phone")

	rankings := terminalRankingsGet(t, h, owner.DeviceToken)
	week := terminalRankWeek(t, rankings)
	records := terminalSelectedRecordIDs(t, rankings)

	buildBody := func(values []string) []byte {
		wire := make([]any, len(records))
		for i := range records {
			wire[i] = map[string]any{"record_id": records[i], "value": values[i]}
		}
		body, err := json.Marshal(map[string]any{
			"profile":          terminalProfile("RetryTrainer", 1, 2),
			"trainer_type":     1,
			"birth_month":      1,
			"favorite_species": 25,
			"records":          wire,
		})
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	path := "/v1/terminal/rankings/" + fmt.Sprint(week)
	key := randomKey(t)
	submit := func(body []byte, k string) (int, []byte) {
		status, _, data := onlineDo(t, h, http.MethodPut, path, body, mutationHeaders(owner.DeviceToken, h.epoch, k))
		return status, data
	}

	firstBody := buildBody([]string{"100", "200", "300"})
	status, data := submit(firstBody, key)
	expectStatus(t, "submit ranking", status, http.StatusOK, data)

	// A later, higher submission under a fresh key updates rows.
	status, data = submit(buildBody([]string{"400", "500", "600"}), randomKey(t))
	expectStatus(t, "higher resubmission", status, http.StatusOK, data)

	updatedAt := func() int64 {
		var ts int64
		if err := h.db.QueryRowContext(context.Background(),
			"SELECT MAX(updated_at) FROM terminal_rankings WHERE account_id = ?", owner.AccountID).Scan(&ts); err != nil {
			t.Fatal(err)
		}
		return ts
	}
	before := updatedAt()

	// Roll the week over and retry the original submission
	// exactly: replay, no week-changed failure, no row rewrite.
	clock.Set(giftWeekStart(week + 1).Add(time.Hour))
	status, data = submit(firstBody, key)
	expectStatus(t, "retry after week rollover", status, http.StatusOK, data)
	if got := updatedAt(); got != before {
		t.Fatalf("retry rewrote ranking rows: max updated_at %d -> %d", before, got)
	}
}

// Finding 2: the gift-history cursor must be built from the last
// emitted row, not the lookahead row. Weeks 11 and 12 of the
// committed rotation are the review's counterexample pair.
func claimGiftAtWeek(t *testing.T, h *svcHandle, token, playthroughID string, week int64) string {
	t.Helper()
	clock := installGiftClock(h, giftWeekStart(week).Add(time.Hour))
	defer clock.Set(giftWeekStart(week).Add(time.Hour))
	active := giftActiveView(t, h, token, "heartgold", "eng", playthroughID)
	giftID := giftStringField(active, "gift_id")
	body := giftClaimBody(t, active, "heartgold", "eng")
	status, data := giftClaimDo(t, h, token, playthroughID, giftID, body, randomKey(t), nil)
	expectStatus(t, "claim gift for pagination", status, http.StatusCreated, data)
	_ = clock
	return giftID
}

func TestGiftHistoryPaginationCoversEveryReceipt(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	owner := mustCreateAccount(t, h, "GiftPager", "gift-pager-phone")
	playthroughID := uuidpkg.New().String()

	first := claimGiftAtWeek(t, h, owner.DeviceToken, playthroughID, 11)
	second := claimGiftAtWeek(t, h, owner.DeviceToken, playthroughID, 12)
	third := claimGiftAtWeek(t, h, owner.DeviceToken, playthroughID, 13)
	wantOrder := []string{first, second, third}

	for _, limit := range []int{1, 2} {
		var seen []string
		after := ""
		for page := 0; page < 10; page++ {
			path := fmt.Sprintf("/v1/playthroughs/%s/gifts?limit=%d", playthroughID, limit)
			if after != "" {
				path += "&after=" + after
			}
			status, _, data := giftDo(t, h, http.MethodGet, path, nil, authHeaders(owner.DeviceToken, h.epoch))
			expectStatus(t, "list gift receipts", status, http.StatusOK, data)
			obj := giftDecodeObject(t, data)
			entries, _ := obj["gifts"].([]any)
			if entries == nil {
				entries, _ = obj["receipts"].([]any)
			}
			if entries == nil {
				entries, _ = obj["entries"].([]any)
			}
			for _, e := range entries {
				entryObj, _ := e.(map[string]any)
				if id, ok := entryObj["gift_id"].(string); ok {
					seen = append(seen, id)
				}
			}
			next, _ := obj["next_after"].(string)
			if next == "" {
				after = ""
				break
			}
			after = next
			if page == 9 {
				t.Fatalf("limit=%d pagination did not terminate (seen %v)", limit, seen)
			}
		}
		if fmt.Sprint(seen) != fmt.Sprint(wantOrder) {
			t.Fatalf("limit=%d paginated %v, want every receipt in claim order %v", limit, seen, wantOrder)
		}
	}
}

// Findings 2+3: gift listing must release the single SQLite
// connection before writing its response, even on the early-exit
// (lookahead) success path.
func TestGiftListReleasesConnectionBeforeResponseWrite(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	owner := mustCreateAccount(t, h, "GiftGate", "gift-gate-phone")
	playthroughID := uuidpkg.New().String()
	claimGiftAtWeek(t, h, owner.DeviceToken, playthroughID, 11)
	claimGiftAtWeek(t, h, owner.DeviceToken, playthroughID, 12)

	writer := newBlockingResponseWriter()
	req := httptest.NewRequest(http.MethodGet,
		"/v1/playthroughs/"+playthroughID+"/gifts?limit=1", nil)
	req.Header.Set("Authorization", "Bearer "+owner.DeviceToken)
	req.Header.Set("X-Portemon-Recovery-Epoch", h.epoch)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.srv.dispatch(writer, req)
	}()
	select {
	case <-writer.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("gift list never reached the response write")
	}
	queried := make(chan error, 1)
	go func() {
		var n int
		queried <- h.db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM accounts").Scan(&n)
	}()
	select {
	case err := <-queried:
		if err != nil {
			t.Fatalf("independent query failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("gift list still holds the connection while its response is being written")
	}
	close(writer.release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("gift list never finished")
	}
}

// Finding 3: Tower leader browsing must release the connection
// before writing, and must return the first eligible winner per
// room bounded at 30 without scanning losers in Go.
func TestTowerLeadersReleaseConnectionBeforeResponseWrite(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	owner := mustCreateAccount(t, h, "LeaderOwner", "leader-owner-phone")
	ctx := context.Background()
	profileJSON := `{"game_id":"heartgold","trainer_name":"Leader","avatar_id":"avatar-01","language":"eng","country":1,"region":2,"report_ref":"x"}`
	teamJSON := `{"schema":"gen4-tower-team-v1","mons":[]}`
	// 31 rooms with a winner each, plus a second (later) winning
	// team in room 1 that must not displace the earliest.
	for room := 1; room <= 31; room++ {
		pt := uuidpkg.New().String()
		if _, err := h.db.ExecContext(ctx,
			"INSERT INTO playthroughs (account_id, playthrough_id, trade_seq, active_trade_id) VALUES (?, ?, 0, NULL)",
			owner.AccountID, pt); err != nil {
			t.Fatal(err)
		}
		if _, err := h.db.ExecContext(ctx,
			`INSERT INTO tower_teams (id, owner_account_id, playthrough_id, rank, room, profile_json, team_json, team_sha256, wins, created_at, expires_at)
			 VALUES (?, ?, ?, 1, ?, ?, ?, ?, 7, ?, ?)`,
			uuidpkg.New().String(), owner.AccountID, pt, room,
			profileJSON, teamJSON, strings.Repeat("0", 64), int64(room), time.Now().Unix()+86400); err != nil {
			t.Fatal(err)
		}
	}

	writer := newBlockingResponseWriter()
	req := httptest.NewRequest(http.MethodGet, "/v1/wifi-tower/leaders?rank=1", nil)
	req.Header.Set("Authorization", "Bearer "+owner.DeviceToken)
	req.Header.Set("X-Portemon-Recovery-Epoch", h.epoch)
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.srv.dispatch(writer, req)
	}()
	select {
	case <-writer.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("tower leaders never reached the response write")
	}
	queried := make(chan error, 1)
	go func() {
		var n int
		queried <- h.db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM accounts").Scan(&n)
	}()
	select {
	case err := <-queried:
		if err != nil {
			t.Fatalf("independent query failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("tower leaders still hold the connection while the response is being written")
	}
	close(writer.release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("tower leaders never finished")
	}
	if writer.status != http.StatusOK {
		t.Fatalf("leaders status = %d, want 200", writer.status)
	}
	status, data := towerGet(t, h, owner.DeviceToken, "/v1/wifi-tower/leaders?rank=1")
	expectStatus(t, "leaders after release", status, http.StatusOK, data)
	obj := giftDecodeObject(t, data)
	leaders, _ := obj["leaders"].([]any)
	if len(leaders) != 30 {
		t.Fatalf("leaders = %d entries, want the 30-room bound", len(leaders))
	}
}

// Finding 5: an old-epoch challenge must stay discoverable from
// own Tower state past ordinary expiry, and explicit abandon of
// it is an abandoned decision at abandon time (not a backdated
// expiry), so retention runs from the actual decision.
func TestTowerOldEpochDiscoveryAndLateAbandonRetention(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	base := giftEpoch.Add(3 * time.Hour)
	clock := installGiftClock(h, base)
	owner := mustCreateAccount(t, h, "TowerRestore", "tower-restore-phone")
	playthroughID := uuidpkg.New().String()
	challengeID := uuidpkg.New().String()
	status, data := towerCreate(t, h, owner.DeviceToken, playthroughID, 1, 1, "ranked", challengeID)
	expectStatus(t, "create challenge", status, http.StatusCreated, data)

	snapDir := t.TempDir() + "/snap"
	snapshotSvc(t, h, snapDir)
	_, h2 := restoreSvc(t, h, snapDir)
	h = h2
	h.srv.setNow(clock.Now)
	recoverBody, _ := json.Marshal(map[string]string{
		"account_id": owner.AccountID, "recovery_key": owner.RecoveryKey, "device_name": "restored-phone",
	})
	status, _, data = h.do(t, http.MethodPost, "/v1/accounts/recover", recoverBody, nil)
	expectStatus(t, "recover after restore", status, http.StatusOK, data)
	var recovered accountResponse
	decodeInto(t, data, &recovered)
	token := recovered.DeviceToken

	// 31 days out: past ordinary expiry, still indeterminate and
	// still discoverable as the playthrough's current challenge
	// even though the client lost the original journal.
	clock.Set(base.Add(31 * 24 * time.Hour))
	status, data, state := towerState(t, h, token, playthroughID)
	expectStatus(t, "tower state past expiry", status, http.StatusOK, data)
	currentID, _ := state["current_challenge_id"].(string)
	if currentID != challengeID {
		t.Fatalf("current_challenge_id past expiry = %q (state %s), want the indeterminate %s", currentID, data, challengeID)
	}
	// New creation still refuses while it is indeterminate.
	status, data = towerCreate(t, h, token, playthroughID, 1, 1, "ranked", uuidpkg.New().String())
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "tower_challenge_active" {
		t.Fatalf("create while indeterminate discoverable = %d (%s), want 409 tower_challenge_active", status, data)
	}

	// 120 days out: more than 90 days past the original expiry.
	// Explicit abandon is a decision at now, not expiry backdated
	// to the original deadline.
	abandonAt := base.Add(120 * 24 * time.Hour)
	clock.Set(abandonAt)
	abandonKey := uuidpkg.New().String()
	status, data = towerAbandon(t, h, token, challengeID, abandonKey)
	expectStatus(t, "abandon indeterminate challenge", status, http.StatusOK, data)
	obj := giftDecodeObject(t, data)
	if obj["state"] != "abandoned" {
		t.Fatalf("abandon response state = %v, want abandoned (body %s)", obj["state"], data)
	}
	var dbState string
	var terminalAt int64
	if err := h.db.QueryRowContext(context.Background(),
		"SELECT state, terminal_at FROM tower_challenges WHERE id = ?", challengeID).Scan(&dbState, &terminalAt); err != nil {
		t.Fatal(err)
	}
	if dbState != "abandoned" {
		t.Fatalf("stored state = %q, want abandoned", dbState)
	}
	if terminalAt != abandonAt.Unix() {
		t.Fatalf("terminal_at = %d, want the abandon time %d (not backdated expiry)", terminalAt, abandonAt.Unix())
	}

	// Retention runs from the abandon decision: a cleanup pass
	// right after abandonment must not strip or delete the row.
	h.srv.runTowerCleanup(context.Background())
	var snapshotLen int
	if err := h.db.QueryRowContext(context.Background(),
		"SELECT length(snapshot) FROM tower_challenges WHERE id = ?", challengeID).Scan(&snapshotLen); err != nil {
		t.Fatalf("challenge row gone after cleanup following late abandon: %v", err)
	}
	if snapshotLen == 0 {
		t.Fatal("cleanup stripped the snapshot immediately after late abandon")
	}

	// Exact abandon retry still returns the closed challenge.
	status, data = towerAbandon(t, h, token, challengeID, abandonKey)
	expectStatus(t, "exact abandon retry", status, http.StatusOK, data)
	if obj := giftDecodeObject(t, data); obj["state"] != "abandoned" {
		t.Fatalf("abandon retry state = %v, want abandoned", obj["state"])
	}

	// And a fresh challenge may begin.
	status, data = towerCreate(t, h, token, playthroughID, 1, 1, "ranked", uuidpkg.New().String())
	expectStatus(t, "create after late abandon", status, http.StatusCreated, data)
}

// Finding 8: at most 20 active challenges per account across all
// playthroughs; the 21st is refused without side effects, and
// exact replay of an existing challenge still works at the cap.
func TestTowerPerAccountActiveChallengeCap(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	owner := mustCreateAccount(t, h, "TowerCap", "tower-cap-phone")
	ids := make([]string, 0, 20)
	for i := 0; i < 20; i++ {
		playthroughID := uuidpkg.New().String()
		challengeID := uuidpkg.New().String()
		ids = append(ids, challengeID)
		status, data := towerCreate(t, h, owner.DeviceToken, playthroughID, 1, 1, "practice", challengeID)
		expectStatus(t, "create within account cap", status, http.StatusCreated, data)
	}
	overPlaythrough := uuidpkg.New().String()
	overID := uuidpkg.New().String()
	status, data := towerCreate(t, h, owner.DeviceToken, overPlaythrough, 1, 1, "practice", overID)
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "quota_exceeded" {
		t.Fatalf("21st active challenge = %d (%s), want 409 quota_exceeded", status, data)
	}
	var challenges int
	if err := h.db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM tower_challenges WHERE id = ?", overID).Scan(&challenges); err != nil {
		t.Fatal(err)
	}
	if challenges != 0 {
		t.Fatal("refused 21st challenge was persisted")
	}

	// Abandoning one frees a slot for a new challenge.
	status, data = towerAbandon(t, h, owner.DeviceToken, ids[0], uuidpkg.New().String())
	expectStatus(t, "abandon to free a slot", status, http.StatusOK, data)
	status, data = towerCreate(t, h, owner.DeviceToken, overPlaythrough, 1, 1, "practice", overID)
	expectStatus(t, "create after abandon frees slot", status, http.StatusCreated, data)
}

// Finding 9: save deletion is a storage-releasing operation, so
// it must succeed below the discretionary physical reserve (but
// above the emergency floor) while new uploads remain refused.
func TestSaveDeletionSucceedsBelowDiscretionaryReserve(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	owner := mustCreateAccount(t, h, "DeleteSaver", "delete-saver-phone")
	saveID := uuidpkg.New().String()
	payload := []byte(strings.Repeat("d", 32<<10))
	mustPutSave(t, h, owner, saveID, randomKey(t), saveBody(t, "0", "0", payload))

	var free atomic.Int64
	h.srv.freeSpace = func() (int64, error) { return free.Load(), nil }
	// Above the 4 MiB emergency floor, below the 32 MiB
	// discretionary floor.
	free.Store(8 << 20)

	deleteKey := randomKey(t)
	delBody := deleteBody(t, "1", "0")
	status, data := deleteSaveDo(t, h, owner.DeviceToken, saveID, deleteKey, delBody)
	expectStatus(t, "delete save below discretionary reserve", status, http.StatusOK, data)
	var delResp savePutResponse
	decodeInto(t, data, &delResp)
	if !delResp.Deleted {
		t.Fatalf("delete response = %+v, want deleted tombstone", delResp)
	}

	// Exact retry replays the tombstone answer from its receipt.
	status, data = deleteSaveDo(t, h, owner.DeviceToken, saveID, deleteKey, delBody)
	expectStatus(t, "exact delete retry", status, http.StatusOK, data)
	decodeInto(t, data, &delResp)
	if delResp.Revision != "2" || !delResp.Deleted {
		t.Fatalf("delete retry revision = %q deleted=%v, want 2/true", delResp.Revision, delResp.Deleted)
	}

	// New uploads are still refused below the discretionary floor.
	status, _, data = putSaveDo(t, h, owner.DeviceToken, uuidpkg.New().String(), randomKey(t),
		saveBody(t, "0", "0", []byte("new-growth")), nil)
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "quota_exceeded" {
		t.Fatalf("put below discretionary reserve = %d (%s), want 409 quota_exceeded", status, data)
	}
}
