package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/store"
	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

type friendEntry struct {
	FriendCode  string  `json:"friend_code"`
	Mutual      bool    `json:"mutual"`
	DisplayName *string `json:"display_name"`
}

type friendListResponse struct {
	Friends []friendEntry `json:"friends"`
}

func putFriend(t *testing.T, h *svcHandle, token, code string) (int, []byte, friendEntry) {
	t.Helper()
	status, _, data := h.do(t, http.MethodPut, "/v1/friends/"+code, []byte(`{}`), authHeaders(token, h.epoch))
	var entry friendEntry
	if status == http.StatusOK {
		decodeInto(t, data, &entry)
	}
	return status, data, entry
}

func getFriends(t *testing.T, h *svcHandle, token string) friendListResponse {
	t.Helper()
	status, _, data := h.do(t, http.MethodGet, "/v1/friends", nil, authHeaders(token, ""))
	expectStatus(t, "list friends", status, http.StatusOK, data)
	var resp friendListResponse
	decodeInto(t, data, &resp)
	return resp
}

func findFriend(t *testing.T, list friendListResponse, code string) friendEntry {
	t.Helper()
	for _, entry := range list.Friends {
		if entry.FriendCode == code {
			return entry
		}
	}
	t.Fatalf("friend code %s not in roster %+v", code, list.Friends)
	return friendEntry{}
}

func assertUnilateral(t *testing.T, entry friendEntry, code string) {
	t.Helper()
	if entry.FriendCode != code || entry.Mutual || entry.DisplayName != nil {
		t.Fatalf("unilateral entry = %+v, want code %s mutual=false display_name=null", entry, code)
	}
}

func assertMutual(t *testing.T, entry friendEntry, code, displayName string) {
	t.Helper()
	if entry.FriendCode != code || !entry.Mutual || entry.DisplayName == nil || *entry.DisplayName != displayName {
		t.Fatalf("mutual entry = %+v, want code %s mutual=true display_name=%q", entry, code, displayName)
	}
}

func TestFriendGraphAcrossDevicesAndSaves(t *testing.T) {
	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	h := startSvc(t, t.TempDir(), logger)

	alice := mustCreateAccount(t, h, "Alice", "alice-phone")
	bob := mustCreateAccount(t, h, "Bob", "bob-phone")
	carol := mustCreateAccount(t, h, "Carol", "carol-phone")

	if list := getFriends(t, h, alice.DeviceToken); len(list.Friends) != 0 {
		t.Fatalf("new account roster = %+v, want empty", list.Friends)
	}

	// One directed registration, spelled lowercase: it normalizes,
	// grants no name, and is invisible from the other side.
	status, data, entry := putFriend(t, h, alice.DeviceToken, strings.ToLower(bob.FriendCode))
	expectStatus(t, "alice registers bob", status, http.StatusOK, data)
	assertUnilateral(t, entry, bob.FriendCode)
	list := getFriends(t, h, alice.DeviceToken)
	if len(list.Friends) != 1 {
		t.Fatalf("alice roster = %+v, want one entry", list.Friends)
	}
	assertUnilateral(t, list.Friends[0], bob.FriendCode)
	if list := getFriends(t, h, bob.DeviceToken); len(list.Friends) != 0 {
		t.Fatalf("bob sees an incoming edge: %+v, want empty roster", list.Friends)
	}

	// Carol registering Alice changes nothing for Alice or Bob.
	status, data, entry = putFriend(t, h, carol.DeviceToken, alice.FriendCode)
	expectStatus(t, "carol registers alice", status, http.StatusOK, data)
	assertUnilateral(t, entry, alice.FriendCode)
	if list := getFriends(t, h, alice.DeviceToken); len(list.Friends) != 1 {
		t.Fatalf("alice roster after carol registration = %+v, want still only bob", list.Friends)
	}

	// Reciprocation makes the pair mutual and names appear.
	status, data, entry = putFriend(t, h, bob.DeviceToken, alice.FriendCode)
	expectStatus(t, "bob registers alice", status, http.StatusOK, data)
	assertMutual(t, entry, alice.FriendCode, "Alice")
	assertMutual(t, findFriend(t, getFriends(t, h, alice.DeviceToken), bob.FriendCode), bob.FriendCode, "Bob")
	assertMutual(t, findFriend(t, getFriends(t, h, bob.DeviceToken), alice.FriendCode), alice.FriendCode, "Alice")

	// A paired second device sees the identical account-wide graph.
	aliceSecond := mustPairDevice(t, h, alice, "alice-tablet")
	secondList := getFriends(t, h, aliceSecond.DeviceToken)
	assertMutual(t, findFriend(t, secondList, bob.FriendCode), bob.FriendCode, "Bob")
	_, _, view := h.getAccount(t, aliceSecond.DeviceToken)
	if view.FriendCode != alice.FriendCode {
		t.Fatalf("paired device friend_code = %q, want %q", view.FriendCode, alice.FriendCode)
	}

	// Registering playthroughs and syncing saves does not fork or
	// move the account graph.
	for i := 0; i < 2; i++ {
		mustPutSave(t, h, alice, uuidpkg.New().String(), uuidpkg.New().String(), saveBody(t, "0", "0", []byte("graph-save")))
	}
	assertMutual(t, findFriend(t, getFriends(t, h, alice.DeviceToken), bob.FriendCode), bob.FriendCode, "Bob")

	// The shareable code is a locator, never a credential.
	status, _, data = h.do(t, http.MethodGet, "/v1/friends", nil, authHeaders(alice.FriendCode, ""))
	if status != http.StatusUnauthorized {
		t.Fatalf("friend code as bearer = %d, want 401 (body: %s)", status, data)
	}

	// Self, unknown, and malformed codes are distinct refusals.
	status, data, _ = putFriend(t, h, alice.DeviceToken, alice.FriendCode)
	expectStatus(t, "self registration", status, http.StatusConflict, data)
	if code := errorBodyOf(t, data).Code; code != "self_friend" {
		t.Errorf("self registration code = %q, want self_friend", code)
	}
	unknown := "0123456789AB"
	if unknown == alice.FriendCode || unknown == bob.FriendCode || unknown == carol.FriendCode {
		unknown = "0123456789AC"
	}
	status, data, _ = putFriend(t, h, alice.DeviceToken, unknown)
	expectStatus(t, "unknown code registration", status, http.StatusNotFound, data)
	if code := errorBodyOf(t, data).Code; code != "friend_unknown" {
		t.Errorf("unknown code code = %q, want friend_unknown", code)
	}
	for _, malformed := range []string{"ABC", "0123456789AI", "0123456789A!"} {
		st, body, _ := putFriend(t, h, carol.DeviceToken, malformed)
		if st != http.StatusBadRequest {
			t.Errorf("malformed code %q = %d, want 400 (body: %s)", malformed, st, body)
		}
	}

	// Removal is one-directional and immediately demotes mutuality;
	// deleting a code that was never registered is a quiet no-op.
	status, _, data = h.do(t, http.MethodDelete, "/v1/friends/"+unknown, nil, authHeaders(alice.DeviceToken, h.epoch))
	expectStatus(t, "delete never-registered code", status, http.StatusNoContent, data)
	status, _, data = h.do(t, http.MethodDelete, "/v1/friends/"+alice.FriendCode, nil, authHeaders(bob.DeviceToken, h.epoch))
	expectStatus(t, "bob removes alice", status, http.StatusNoContent, data)
	assertUnilateral(t, findFriend(t, getFriends(t, h, alice.DeviceToken), bob.FriendCode), bob.FriendCode)
	if list := getFriends(t, h, bob.DeviceToken); len(list.Friends) != 0 {
		t.Fatalf("bob roster after removal = %+v, want empty", list.Friends)
	}

	// Re-registering restores mutuality because Alice's direction
	// still exists.
	status, data, entry = putFriend(t, h, bob.DeviceToken, alice.FriendCode)
	expectStatus(t, "bob re-registers alice", status, http.StatusOK, data)
	assertMutual(t, entry, alice.FriendCode, "Alice")
	assertMutual(t, findFriend(t, getFriends(t, h, alice.DeviceToken), bob.FriendCode), bob.FriendCode, "Bob")

	// Recovery and ordinary restart preserve the code and the edges.
	recoverBody, err := json.Marshal(map[string]string{
		"account_id": alice.AccountID, "recovery_key": alice.RecoveryKey, "device_name": "alice-renewed",
	})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data = h.do(t, http.MethodPost, "/v1/accounts/recover", recoverBody, nil)
	expectStatus(t, "recover alice", status, http.StatusOK, data)
	var recovered accountResponse
	decodeInto(t, data, &recovered)
	if recovered.FriendCode != alice.FriendCode {
		t.Fatalf("recovered friend_code = %q, want %q", recovered.FriendCode, alice.FriendCode)
	}
	assertMutual(t, findFriend(t, getFriends(t, h, recovered.DeviceToken), bob.FriendCode), bob.FriendCode, "Bob")

	h2 := h.restartSvc(t)
	assertMutual(t, findFriend(t, getFriends(t, h2, recovered.DeviceToken), bob.FriendCode), bob.FriendCode, "Bob")
	// Carol's one-way registration survived downtime too, still
	// invisible to Alice.
	assertUnilateral(t, findFriend(t, getFriends(t, h2, carol.DeviceToken), alice.FriendCode), alice.FriendCode)
	if list := getFriends(t, h2, recovered.DeviceToken); len(list.Friends) != 1 {
		t.Fatalf("alice roster after restart = %+v, want only bob", list.Friends)
	}

	logText := logBuf.String()
	for _, code := range []string{alice.FriendCode, bob.FriendCode, carol.FriendCode} {
		if strings.Contains(logText, code) {
			t.Error("friend code appeared in server logs")
		}
	}
}

func TestFriendConcurrentDuplicateRegistration(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "Alice", "alice-phone")
	bob := mustCreateAccount(t, h, "Bob", "bob-phone")

	const racers = 6
	results := make(chan int, racers)
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, _, _, err := h.doRaw(http.MethodPut, "/v1/friends/"+bob.FriendCode, []byte(`{}`), authHeaders(alice.DeviceToken, h.epoch))
			if err != nil {
				results <- -1
				return
			}
			results <- status
		}()
	}
	wg.Wait()
	close(results)
	for status := range results {
		if status != http.StatusOK {
			t.Errorf("concurrent duplicate registration = %d, want idempotent 200", status)
		}
	}
	list := getFriends(t, h, alice.DeviceToken)
	if len(list.Friends) != 1 {
		t.Fatalf("roster after race = %+v, want exactly one bob entry", list.Friends)
	}
	assertUnilateral(t, list.Friends[0], bob.FriendCode)
}

// TestFriendRegistrationCap seeds the directed-edge table to one
// below the registration cap. Pure HTTP cannot reach the cap inside
// one test minute because registration attempts are limited to ten
// per minute; the final two registrations go through the real
// endpoint and its transactional count.
func TestFriendRegistrationCap(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "Alice", "alice-phone")

	const cap = 128
	targets := make([]string, 0, cap)
	codes := make([]string, 0, cap)
	for i := 0; i < cap; i++ {
		code := fmt.Sprintf("1%011d", i)
		if code == alice.FriendCode {
			t.Fatalf("seeded code %s collides with the live account code", code)
		}
		codes = append(codes, code)
		targets = append(targets, uuidpkg.New().String())
	}
	now := time.Now().Unix()
	err := store.Write(context.Background(), h.db, func(tx *sql.Tx) error {
		for i, id := range targets {
			sum := sha256.Sum256([]byte("seed-recovery-" + codes[i]))
			if _, execErr := tx.ExecContext(context.Background(),
				"INSERT INTO accounts (id, display_name, friend_code, recovery_hash, created_at) VALUES (?, ?, ?, ?, ?)",
				id, fmt.Sprintf("Seed%03d", i), codes[i], sum[:], now); execErr != nil {
				return execErr
			}
		}
		for i := 0; i < cap-1; i++ {
			if _, execErr := tx.ExecContext(context.Background(),
				"INSERT INTO friend_registrations (account_id, friend_account_id, created_at) VALUES (?, ?, ?)",
				alice.AccountID, targets[i], now); execErr != nil {
				return execErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	status, data, entry := putFriend(t, h, alice.DeviceToken, codes[cap-1])
	expectStatus(t, "128th registration", status, http.StatusOK, data)
	assertUnilateral(t, entry, codes[cap-1])

	// A 129th distinct registration is refused by the cap. Use a
	// fresh seeded code beyond the seeded set.
	overflowCode := fmt.Sprintf("1%011d", cap)
	if overflowCode == alice.FriendCode {
		t.Fatal("overflow code collides with the live account code")
	}
	sum := sha256.Sum256([]byte("seed-recovery-overflow"))
	err = store.Write(context.Background(), h.db, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(context.Background(),
			"INSERT INTO accounts (id, display_name, friend_code, recovery_hash, created_at) VALUES (?, ?, ?, ?, ?)",
			uuidpkg.New().String(), "SeedOverflow", overflowCode, sum[:], now)
		return execErr
	})
	if err != nil {
		t.Fatal(err)
	}
	status, data, _ = putFriend(t, h, alice.DeviceToken, overflowCode)
	expectStatus(t, "129th registration", status, http.StatusConflict, data)
	if code := errorBodyOf(t, data).Code; code != "friend_limit" {
		t.Errorf("129th registration code = %q, want friend_limit", code)
	}
}

func TestFriendGraphRestoredToSnapshot(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "Alice", "alice-phone")
	bob := mustCreateAccount(t, h, "Bob", "bob-phone")

	status, data, _ := putFriend(t, h, alice.DeviceToken, bob.FriendCode)
	expectStatus(t, "alice registers bob", status, http.StatusOK, data)
	status, data, _ = putFriend(t, h, bob.DeviceToken, alice.FriendCode)
	expectStatus(t, "bob registers alice", status, http.StatusOK, data)
	assertMutual(t, findFriend(t, getFriends(t, h, alice.DeviceToken), bob.FriendCode), bob.FriendCode, "Bob")

	snapDir := filepath.Join(t.TempDir(), "snap")
	snapshotSvc(t, h, snapDir)

	// Post-snapshot removal must not survive the restore.
	status, _, data = h.do(t, http.MethodDelete, "/v1/friends/"+alice.FriendCode, nil, authHeaders(bob.DeviceToken, h.epoch))
	expectStatus(t, "bob removes alice after snapshot", status, http.StatusNoContent, data)

	result, h2 := restoreSvc(t, h, snapDir)
	_ = result
	recoverAs := func(account accountResponse) accountResponse {
		t.Helper()
		body, err := json.Marshal(map[string]string{
			"account_id": account.AccountID, "recovery_key": account.RecoveryKey, "device_name": "renewed",
		})
		if err != nil {
			t.Fatal(err)
		}
		st, _, respData := h2.do(t, http.MethodPost, "/v1/accounts/recover", body, nil)
		expectStatus(t, "recover after restore", st, http.StatusOK, respData)
		var recovered accountResponse
		decodeInto(t, respData, &recovered)
		if recovered.FriendCode != account.FriendCode {
			t.Fatalf("friend_code changed across restore: %q want %q", recovered.FriendCode, account.FriendCode)
		}
		return recovered
	}
	alice2 := recoverAs(alice)
	bob2 := recoverAs(bob)
	assertMutual(t, findFriend(t, getFriends(t, h2, alice2.DeviceToken), bob.FriendCode), bob.FriendCode, "Bob")
	assertMutual(t, findFriend(t, getFriends(t, h2, bob2.DeviceToken), alice.FriendCode), alice.FriendCode, "Alice")
}

// TestMutualFriendsProvider pins the detached private projection
// later features consume: both-direction rows only, sorted by code,
// safe to mutate without affecting stored or re-read state.
func TestMutualFriendsProvider(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "Alice", "alice-phone")
	bob := mustCreateAccount(t, h, "Bob", "bob-phone")
	carol := mustCreateAccount(t, h, "Carol", "carol-phone")

	status, data, _ := putFriend(t, h, alice.DeviceToken, bob.FriendCode)
	expectStatus(t, "alice registers bob", status, http.StatusOK, data)
	status, data, _ = putFriend(t, h, alice.DeviceToken, carol.FriendCode)
	expectStatus(t, "alice registers carol", status, http.StatusOK, data)

	ctx := context.Background()
	rows, err := h.srv.mutualFriends(ctx, alice.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("unilateral registrations projected as mutual: %+v", rows)
	}

	status, data, _ = putFriend(t, h, bob.DeviceToken, alice.FriendCode)
	expectStatus(t, "bob registers alice", status, http.StatusOK, data)
	status, data, _ = putFriend(t, h, carol.DeviceToken, alice.FriendCode)
	expectStatus(t, "carol registers alice", status, http.StatusOK, data)

	rows, err = h.srv.mutualFriends(ctx, alice.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 {
		t.Fatalf("mutual rows = %+v, want bob and carol", rows)
	}
	if rows[0].friendCode >= rows[1].friendCode {
		t.Fatalf("mutual rows not sorted by friend code: %+v", rows)
	}
	byAccount := map[string]friendIdentity{}
	for _, row := range rows {
		byAccount[row.accountID] = row
	}
	if got := byAccount[bob.AccountID]; got.friendCode != bob.FriendCode || got.displayName != "Bob" {
		t.Errorf("bob mutual row = %+v", got)
	}
	if got := byAccount[carol.AccountID]; got.friendCode != carol.FriendCode || got.displayName != "Carol" {
		t.Errorf("carol mutual row = %+v", got)
	}

	// Detached rows: mutating a returned row changes nothing.
	rows[0].displayName = "MUTATED"
	rows[0].friendCode = "000000000000"
	again, err := h.srv.mutualFriends(ctx, alice.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range again {
		if row.displayName == "MUTATED" || row.friendCode == "000000000000" {
			t.Fatalf("provider rows are not detached: %+v", again)
		}
	}

	code, err := h.srv.ownFriendCode(ctx, alice.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	if code != alice.FriendCode {
		t.Fatalf("ownFriendCode = %q, want %q", code, alice.FriendCode)
	}
	if _, err := h.srv.ownFriendCode(ctx, uuidpkg.New().String()); err == nil {
		t.Error("ownFriendCode for an absent account succeeded")
	}
	bobRows, err := h.srv.mutualFriends(ctx, bob.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	if len(bobRows) != 1 || bobRows[0].accountID != alice.AccountID || bobRows[0].displayName != "Alice" {
		t.Fatalf("bob mutual rows = %+v", bobRows)
	}
}

// TestEnsureOnlinePlaythroughProvider pins unsynced playthrough
// registration: identity without payload, trade-head agreement, and
// side-effect-free refusal for tombstoned, pending, stale, and
// over-cap identities.
func TestEnsureOnlinePlaythroughProvider(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "Alice", "alice-phone")
	ctx := context.Background()
	principal, err := h.srv.authenticate(ctx, alice.DeviceToken)
	if err != nil {
		t.Fatal(err)
	}

	playthroughID := uuidpkg.New().String()
	if err := h.srv.ensureOnlinePlaythrough(ctx, principal, playthroughID, 0); err != nil {
		t.Fatalf("register unsynced playthrough: %v", err)
	}
	status, _, data := h.do(t, http.MethodGet, "/v1/playthroughs/"+playthroughID+"/online-state", nil, authHeaders(alice.DeviceToken, ""))
	expectStatus(t, "online state of unsynced playthrough", status, http.StatusOK, data)
	var online onlineStateView
	decodeInto(t, data, &online)
	if online.PlaythroughID != playthroughID || online.TradeSeq != "0" || online.ActiveTradeID != nil || online.RecoveryEpoch != h.epoch {
		t.Fatalf("online state = %+v", online)
	}
	status, _, _ = getSave(t, h, alice.DeviceToken, playthroughID, "")
	if status != http.StatusNotFound {
		t.Fatalf("unsynced playthrough has cloud bytes: GET save = %d, want 404", status)
	}
	if err := h.srv.ensureOnlinePlaythrough(ctx, principal, playthroughID, 0); err != nil {
		t.Fatalf("re-register existing playthrough: %v", err)
	}

	// A stale or absent identity at a nonzero expected head is a
	// trade-history conflict, and failure creates no row.
	err = h.srv.ensureOnlinePlaythrough(ctx, principal, playthroughID, 5)
	assertProviderConflict(t, err, "trade_history_conflict")
	absentID := uuidpkg.New().String()
	err = h.srv.ensureOnlinePlaythrough(ctx, principal, absentID, 5)
	assertProviderConflict(t, err, "trade_history_conflict")
	status, _, _ = h.do(t, http.MethodGet, "/v1/playthroughs/"+absentID+"/online-state", nil, authHeaders(alice.DeviceToken, ""))
	if status != http.StatusNotFound {
		t.Fatalf("failed registration created a row: online-state = %d, want 404", status)
	}

	// A pending trade blocks registration of that playthrough.
	activeID := uuidpkg.New().String()
	setTradeHead(t, h, alice.AccountID, playthroughID, 0, &activeID)
	err = h.srv.ensureOnlinePlaythrough(ctx, principal, playthroughID, 0)
	assertProviderConflict(t, err, "trade_pending")
	setTradeHead(t, h, alice.AccountID, playthroughID, 0, nil)

	// A tombstoned identity can never come back online.
	tombstoneID := uuidpkg.New().String()
	mustPutSave(t, h, alice, tombstoneID, uuidpkg.New().String(), saveBody(t, "0", "0", []byte("doomed")))
	status, data = deleteSaveDo(t, h, alice.DeviceToken, tombstoneID, uuidpkg.New().String(), deleteBody(t, "1", "0"))
	expectStatus(t, "delete save for tombstone case", status, http.StatusOK, data)
	err = h.srv.ensureOnlinePlaythrough(ctx, principal, tombstoneID, 0)
	assertProviderConflict(t, err, "save_deleted")

	// Non-canonical identities are refused outright.
	if err := h.srv.ensureOnlinePlaythrough(ctx, principal, strings.ToUpper(playthroughID), 0); err == nil {
		t.Error("ensureOnlinePlaythrough accepted a non-canonical UUID")
	}

	// The identity cap counts every playthrough the account owns,
	// synced or not. SQL fills the table to one below the cap
	// because 1024 provider registrations would each commit a
	// transaction; the last two go through the provider itself.
	var count int
	if err := h.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM playthroughs WHERE account_id = ?", alice.AccountID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	err = store.Write(ctx, h.db, func(tx *sql.Tx) error {
		for i := count; i < 1023; i++ {
			if _, execErr := tx.ExecContext(ctx,
				"INSERT INTO playthroughs (account_id, playthrough_id, trade_seq, active_trade_id) VALUES (?, ?, 0, NULL)",
				alice.AccountID, uuidpkg.New().String()); execErr != nil {
				return execErr
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.srv.ensureOnlinePlaythrough(ctx, principal, uuidpkg.New().String(), 0); err != nil {
		t.Fatalf("1024th playthrough registration: %v", err)
	}
	err = h.srv.ensureOnlinePlaythrough(ctx, principal, uuidpkg.New().String(), 0)
	if err == nil {
		t.Fatal("1025th playthrough registration succeeded past the identity cap")
	}
	if apiErr := asAPIError(err); apiErr.Status != http.StatusConflict && apiErr.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("identity cap refusal = %d (%q), want a quota conflict", apiErr.Status, apiErr.Code)
	}
}

func assertProviderConflict(t *testing.T, err error, wantCode string) {
	t.Helper()
	if err == nil {
		t.Fatalf("provider call succeeded, want 409 %s", wantCode)
	}
	apiErr := asAPIError(err)
	if apiErr.Status != http.StatusConflict || apiErr.Code != wantCode {
		t.Fatalf("provider refusal = %d %q, want 409 %s", apiErr.Status, apiErr.Code, wantCode)
	}
}
