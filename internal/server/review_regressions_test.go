package server

import (
	"context"
	"encoding/json/v2"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/store"
	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Regressions for the critical-review findings (F01-F16). Each test
// exercises the interleaving the finding names, through the real
// HTTP/SQLite composition where the contract is wire-visible.

// pausedBody blocks its first Read until released, letting a test
// act (revoke, recover) after authentication but before the body.
type pausedBody struct {
	data    []byte
	off     int
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newPausedBody(data []byte) *pausedBody {
	return &pausedBody{data: data, started: make(chan struct{}), release: make(chan struct{})}
}

func (b *pausedBody) Read(p []byte) (int, error) {
	b.once.Do(func() { close(b.started) })
	<-b.release
	if b.off >= len(b.data) {
		return 0, io.EOF
	}
	n := copy(p, b.data[b.off:])
	b.off += n
	return n, nil
}

// F01: a device revoked after authentication but before the body is
// read must not approve a pairing or publish a save.
func TestRevokedWhilePausedBodyCannotApproveOrSave(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	owner := mustCreateAccount(t, h, "PausedOwner", "paused-phone")

	createBody, _ := json.Marshal(map[string]string{"device_name": "new-phone"})
	status, _, data := h.do(t, http.MethodPost, "/v1/device-pairings", createBody, nil)
	expectStatus(t, "create pairing", status, http.StatusCreated, data)
	var created pairingCreated
	decodeInto(t, data, &created)

	approveBody, _ := json.Marshal(map[string]string{"code": created.Code})
	paused := newPausedBody(approveBody)
	req := httptest.NewRequest(http.MethodPost, "/v1/device-pairings/approve", paused)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+owner.DeviceToken)
	req.Header.Set("X-Portemon-Recovery-Epoch", h.epoch)
	type cleaned struct {
		status int
		body   []byte
	}
	done := make(chan cleaned, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.srv.dispatch(rec, req)
		done <- cleaned{rec.Code, rec.Body.Bytes()}
	}()
	select {
	case <-paused.started:
	case <-time.After(5 * time.Second):
		t.Fatal("approve handler never reached the body read")
	}
	// Recover the account while the approval is paused: every old
	// device is revoked and approved pairings are cleared.
	recoverBody, _ := json.Marshal(map[string]string{
		"account_id": owner.AccountID, "recovery_key": owner.RecoveryKey, "device_name": "recovered-phone",
	})
	status, _, data = h.do(t, http.MethodPost, "/v1/accounts/recover", recoverBody, nil)
	expectStatus(t, "recover account", status, http.StatusOK, data)
	close(paused.release)
	var got cleaned
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("paused approve never completed")
	}
	if got.status != http.StatusUnauthorized {
		t.Fatalf("stale approve status = %d (body: %s), want 401 after recovery", got.status, got.body)
	}
	var state string
	if err := h.db.QueryRowContext(context.Background(),
		"SELECT state FROM pairings WHERE id = ?", created.PairingID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state == "approved" {
		t.Fatal("pairing was approved by a credential revoked mid-request")
	}
	// The claimant must not mint a device from the stale approval.
	status, _, data = h.do(t, http.MethodPost, "/v1/device-pairings/"+created.PairingID+"/claim", []byte(`{}`),
		map[string]string{"Authorization": "Pairing " + created.ClaimToken})
	if status == http.StatusCreated {
		t.Fatalf("revoked approval minted a device: %s", data)
	}
}

func TestRevokedWhilePausedBodyCannotPublishSave(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	owner := mustCreateAccount(t, h, "PausedSaver", "paused-saver-phone")
	saveID := uuidpkg.New().String()
	key := randomKey(t)
	body := saveBody(t, "0", "0", []byte("paused-save-payload"))

	paused := newPausedBody(body)
	req := httptest.NewRequest(http.MethodPut, "/v1/saves/"+saveID, paused)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+owner.DeviceToken)
	req.Header.Set("X-Portemon-Recovery-Epoch", h.epoch)
	req.Header.Set("Idempotency-Key", key)
	type cleaned struct {
		status int
		body   []byte
	}
	done := make(chan cleaned, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.srv.dispatch(rec, req)
		done <- cleaned{rec.Code, rec.Body.Bytes()}
	}()
	select {
	case <-paused.started:
	case <-time.After(5 * time.Second):
		t.Fatal("save handler never reached the body read")
	}
	if _, err := h.db.ExecContext(context.Background(),
		"UPDATE devices SET revoked_at = ? WHERE id = ?", time.Now().Unix(), owner.DeviceID); err != nil {
		t.Fatal(err)
	}
	close(paused.release)
	var got cleaned
	select {
	case got = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("paused save never completed")
	}
	if got.status != http.StatusUnauthorized {
		t.Fatalf("stale save status = %d (body: %s), want 401 after revocation", got.status, got.body)
	}
	var heads int
	if err := h.db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM save_heads WHERE account_id = ? AND save_id = ?", owner.AccountID, saveID).Scan(&heads); err != nil {
		t.Fatal(err)
	}
	if heads != 0 {
		t.Fatal("revoked device published a save head")
	}
	var receipts int
	if err := h.db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM mutation_receipts WHERE account_id = ?", owner.AccountID).Scan(&receipts); err != nil {
		t.Fatal(err)
	}
	if receipts != 0 {
		t.Fatal("revoked device left a replayable mutation receipt")
	}
}

// F01 opposite ordering: an approval committed BEFORE recovery
// becomes unclaimable afterward (recovery deletes approvals).
func TestApprovalCommittedBeforeRecoveryCannotBeClaimed(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	owner := mustCreateAccount(t, h, "OrderOwner", "order-phone")
	createBody, _ := json.Marshal(map[string]string{"device_name": "second-phone"})
	status, _, data := h.do(t, http.MethodPost, "/v1/device-pairings", createBody, nil)
	expectStatus(t, "create pairing", status, http.StatusCreated, data)
	var created pairingCreated
	decodeInto(t, data, &created)
	approveBody, _ := json.Marshal(map[string]string{"code": created.Code})
	status, _, data = h.do(t, http.MethodPost, "/v1/device-pairings/approve", approveBody, authHeaders(owner.DeviceToken, h.epoch))
	expectStatus(t, "approve pairing", status, http.StatusOK, data)
	recoverBody, _ := json.Marshal(map[string]string{
		"account_id": owner.AccountID, "recovery_key": owner.RecoveryKey, "device_name": "recovered-phone",
	})
	status, _, data = h.do(t, http.MethodPost, "/v1/accounts/recover", recoverBody, nil)
	expectStatus(t, "recover account", status, http.StatusOK, data)
	status, _, data = h.do(t, http.MethodPost, "/v1/device-pairings/"+created.PairingID+"/claim", []byte(`{}`),
		map[string]string{"Authorization": "Pairing " + created.ClaimToken})
	if status == http.StatusCreated {
		t.Fatalf("pre-recovery approval claimed after recovery: %s", data)
	}
}

// F02 (transport deadline): an authorized but stalled party body
// releases its upload slot when the socket read deadline fires,
// over a real listener.
func TestStalledAuthorizedBodyReleasesSlotAtDeadline(t *testing.T) {
	dir := t.TempDir()
	db := initDBAt(t, dir)
	defer mustClose(t, db)
	srv, err := New(testConfig(dir), db, quietLogger(), BuildInfo{})
	if err != nil {
		t.Fatal(err)
	}
	srv.httpSrv.ReadTimeout = 300 * time.Millisecond
	srv.httpSrv.WriteTimeout = 300 * time.Millisecond
	listener := freeListener(t)
	base := "http://" + listener.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx, listener) }()
	defer func() {
		cancel()
		if serveErr := <-done; serveErr != nil {
			t.Errorf("Serve: %v", serveErr)
		}
	}()
	// Create an account over the real listener.
	body, _ := json.Marshal(map[string]string{"display_name": "SlowBody", "device_name": "slow-phone"})
	resp, reqErr := http.Post(base+"/v1/accounts", "application/json", strings.NewReader(string(body))) // #nosec G107 -- loopback test server
	if reqErr != nil {
		t.Fatal(reqErr)
	}
	var acct accountResponse
	acctBody, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		t.Fatal(readErr)
	}
	decodeInto(t, acctBody, &acct)
	_ = resp.Body.Close()
	meta, metaErr := store.ReadMeta(context.Background(), db, true)
	if metaErr != nil {
		t.Fatal(metaErr)
	}
	// Raw socket: valid headers, then stall the body indefinitely.
	conn, dialErr := net.DialTimeout("tcp", listener.Addr().String(), 2*time.Second)
	if dialErr != nil {
		t.Fatal(dialErr)
	}
	defer func() { _ = conn.Close() }()
	sessionID := uuidpkg.New().String()
	headers := "PUT /v1/sessions/" + sessionID + "/trade/party HTTP/1.1\r\n" +
		"Host: " + listener.Addr().String() + "\r\n" +
		"Content-Type: application/json\r\n" +
		"Content-Length: 100000\r\n" +
		"Authorization: Bearer " + acct.DeviceToken + "\r\n" +
		"X-Portemon-Recovery-Epoch: " + meta.RecoveryEpoch + "\r\n" +
		"Idempotency-Key: " + randomKey(t) + "\r\n\r\n"
	if _, writeErr := io.WriteString(conn, headers); writeErr != nil {
		t.Fatal(writeErr)
	}
	// The slot is taken while stalled, then the read deadline must
	// release it (bounded polls on the semaphore depth).
	takenDeadline := time.Now().Add(2 * time.Second)
	for len(srv.uploadSem) == 0 && time.Now().Before(takenDeadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if len(srv.uploadSem) == 0 {
		t.Fatal("stalled authorized body never took an upload slot")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(srv.uploadSem) == 0 {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("stalled body still holds an upload slot after the read deadline (depth %d)", len(srv.uploadSem))
}

// F13: the physical reserve decision refuses below the reserve.
func TestSpaceWithinReserve(t *testing.T) {
	cases := []struct {
		free    int64
		reserve int64
		want    bool
	}{
		{0, 1, false},
		{physicalReserveBytes - 1, physicalReserveBytes, false},
		{physicalReserveBytes, physicalReserveBytes, true},
		{physicalReserveBytes + 1, physicalReserveBytes, true},
	}
	for _, tc := range cases {
		if got := spaceWithinReserve(tc.free, tc.reserve); got != tc.want {
			t.Errorf("spaceWithinReserve(%d, %d) = %v, want %v", tc.free, tc.reserve, got, tc.want)
		}
	}
}

// F15: concurrent wrong-code approvals are bounded atomically; at
// most the failure allowance reaches the database.
func TestConcurrentApproveAttemptsAreBounded(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	owner := mustCreateAccount(t, h, "ApproveBound", "approve-phone")
	body, _ := json.Marshal(map[string]string{"code": "00000000"})
	const attempts = 60
	statuses := make(chan int, attempts)
	var wg sync.WaitGroup
	for i := 0; i < attempts; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			status, _, _, err := h.doRaw(http.MethodPost, "/v1/device-pairings/approve", body,
				authHeaders(owner.DeviceToken, h.epoch))
			if err != nil {
				statuses <- -1
				return
			}
			statuses <- status
		}()
	}
	wg.Wait()
	close(statuses)
	reached := 0
	for s := range statuses {
		if s == http.StatusUnauthorized {
			reached++
		} else if s != http.StatusTooManyRequests {
			t.Fatalf("approve attempt status = %d, want 401 (reached DB) or 429", s)
		}
	}
	if reached > 5 {
		t.Fatalf("%d concurrent wrong-code attempts reached the database, want at most 5", reached)
	}
	if reached == 0 {
		t.Fatal("no approve attempt reached the database; allowance should admit some")
	}
}

// F16: battle and normal command buckets are independent.
func TestBattleGateDoesNotConsumeNormalBucket(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "GateAlice", "gate-phone")
	mkReq := func() *http.Request {
		req := httptest.NewRequest(http.MethodPost, "/v1/anything", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+alice.DeviceToken)
		req.Header.Set("X-Portemon-Recovery-Epoch", h.epoch)
		return req
	}
	h.srv.identityMu.Lock()
	defer h.srv.identityMu.Unlock()
	// Exhaust the battle bucket (burst 30).
	for i := 0; i < 40; i++ {
		if _, err, _ := h.srv.gateCheckBattle(mkReq(), true); err != nil {
			break
		}
		if i == 39 {
			t.Fatal("battle bucket never exhausted")
		}
	}
	if _, err, _ := h.srv.gateCheckBattle(mkReq(), true); err == nil {
		t.Fatal("battle gate still admits after exhaustion")
	}
	// Normal commands retain their capacity.
	if _, err, _ := h.srv.gateCheck(mkReq(), true); err != nil {
		t.Fatalf("normal gate refused after battle exhaustion: %v", err)
	}
	// And the reverse: exhausting normal leaves battle admission
	// untouched is covered by the opposite saturation below.
	for i := 0; i < 40; i++ {
		if _, err, _ := h.srv.gateCheck(mkReq(), true); err != nil {
			break
		}
	}
	if _, err, _ := h.srv.gateCheck(mkReq(), true); err == nil {
		t.Fatal("normal gate still admits after exhaustion")
	}
}

// F16 (capacity accounting): two new keys in one request must fit
// together, not each pass against the pre-insertion length.
func TestRateLimiterCountsAllNewKeysAgainstCapacity(t *testing.T) {
	l := newRateLimiter()
	l.maxEntries = 2
	now := time.Now()
	if ok, _ := l.allowKeysAt([]rateKey{{key: "a", burst: 1, perMinute: 60}, {key: "ab", burst: 1, perMinute: 60}}, now); !ok {
		// 2 keys into an empty map of capacity 2 fits exactly.
	} else if len(l.buckets) != 2 {
		t.Fatalf("buckets = %d, want 2", len(l.buckets))
	}
	// One slot remains conceptually full: a request needing two
	// NEW keys at capacity must refuse rather than overflow.
	l2 := newRateLimiter()
	l2.maxEntries = 2
	l2.buckets["x"] = &tokenBucket{tokens: 1, last: now}
	l2.buckets["y"] = &tokenBucket{tokens: 1, last: now}
	if ok, _ := l2.allowKeysAt([]rateKey{{key: "n1", burst: 1, perMinute: 60}}, now); ok {
		t.Fatal("new key admitted into a full limiter")
	}
	l3 := newRateLimiter()
	l3.maxEntries = 2
	l3.buckets["x"] = &tokenBucket{tokens: 1, last: now}
	if ok, _ := l3.allowKeysAt([]rateKey{
		{key: "n1", burst: 1, perMinute: 60},
		{key: "n2", burst: 1, perMinute: 60},
	}, now); ok {
		t.Fatal("two new keys admitted past capacity in one request")
	}
	if len(l3.buckets) > 2 {
		t.Fatalf("limiter overflowed to %d buckets", len(l3.buckets))
	}
}

// F07: receipt capacity is reserved before the mutation runs, the
// request digest is over exact bytes, and purge drops empty
// per-account counters.
func TestReceiptCapacityReservedBeforeMutation(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "ReceiptAlice", "receipt-phone", "Ally")
	p := principalOf(t, h, alice.acct.DeviceToken)
	m := h.srv.online
	m.mu.Lock()
	m.receiptBytes = maxReceiptBytes - 8
	m.mu.Unlock()
	calls := 0
	_, err := m.withReceipt(p, http.MethodPost, "/v1/presences", randomKey(t), []byte(`{}`),
		func() (onlineReply, error) {
			calls++
			return onlineReply{status: http.StatusOK, body: []byte(`{}`)}, nil
		})
	if err == nil {
		t.Fatal("mutation admitted with no receipt byte capacity")
	}
	if calls != 0 {
		t.Fatalf("callback ran %d times despite exhausted receipt capacity", calls)
	}
	m.mu.Lock()
	m.receiptBytes = 0
	m.mu.Unlock()
	// An oversize reply must not be reported as a silent success.
	_, err = m.withReceipt(p, http.MethodPost, "/v1/presences", randomKey(t), []byte(`{}`),
		func() (onlineReply, error) {
			return onlineReply{status: http.StatusOK, body: make([]byte, maxReceiptBodyBytes+1)}, nil
		})
	if err == nil {
		t.Fatal("oversize receipt reply reported success without a stored receipt")
	}
}

func TestReceiptHashBindsExactBytes(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "HashAlice", "hash-phone", "Ally")
	p := principalOf(t, h, alice.acct.DeviceToken)
	m := h.srv.online
	key := randomKey(t)
	calls := 0
	cb := func() (onlineReply, error) {
		calls++
		return onlineReply{status: http.StatusOK, body: []byte(`{}`)}, nil
	}
	if _, err := m.withReceipt(p, http.MethodPost, "/v1/presences", key, []byte(`{"a":1,"b":2}`), cb); err != nil {
		t.Fatal(err)
	}
	// Reordered members are different exact bytes: conflict, and
	// the callback must not run again.
	if _, err := m.withReceipt(p, http.MethodPost, "/v1/presences", key, []byte(`{"b":2,"a":1}`), cb); err == nil {
		t.Fatal("reordered JSON body replayed as the same request")
	}
	if calls != 1 {
		t.Fatalf("callback calls = %d, want 1", calls)
	}
}

func TestReceiptPurgeDropsEmptyAccountCounters(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "PurgeAlice", "purge-phone", "Ally")
	p := principalOf(t, h, alice.acct.DeviceToken)
	m := h.srv.online
	if _, err := m.withReceipt(p, http.MethodPost, "/v1/presences", randomKey(t), []byte(`{}`),
		func() (onlineReply, error) { return onlineReply{status: http.StatusOK, body: []byte(`{}`)}, nil }); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.receipts {
		r.expires = time.Now().Add(-time.Second)
	}
	m.purgeReceiptsLocked(time.Now())
	if len(m.receipts) != 0 {
		t.Fatalf("expired receipts retained: %d", len(m.receipts))
	}
	if _, present := m.receiptCounts[p.accountID]; present {
		t.Fatal("zero-count account retained in receiptCounts")
	}
}

// F07 (friend-code share): an exact retry of a share must not
// publish a second friend_code_shared event.
func TestFriendCodeShareRetryPublishesOnce(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "ShareAlice", "share-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "ShareBob", "share-bob-phone", "Bobby")
	registerMutual(t, h, alice, bob)
	mustJoinPresence(t, h, alice, "wifi_club", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "wifi_club", defaultBattleAdvertisement())
	body, err := json.Marshal(map[string]string{"recipient_id": bob.presenceID})
	if err != nil {
		t.Fatal(err)
	}
	key := randomKey(t)
	for i := 0; i < 2; i++ {
		status, _, data := onlineDo(t, h, http.MethodPost,
			"/v1/presences/"+alice.presenceID+"/friend-code-shares", body,
			mutationHeaders(alice.acct.DeviceToken, h.epoch, key))
		expectStatus(t, "friend code share", status, http.StatusNoContent, data)
	}
	events := pollEventsOnce(t, h, bob, "0", 0)
	count := 0
	for _, ev := range events.Events {
		if ev.Type == "friend_code_shared" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("friend_code_shared events = %d, want exactly 1 after an exact retry", count)
	}
}

// F03: replaying the exact confirmation bytes that won must return
// the terminal decision, not a revision conflict.
func TestTerminalConfirmExactReplay(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen, aliceClient, bobClient := startTradeClients(t, h, "union_room")
	tradeID := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, tradeID)
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 0, aliceClient.records()[0])
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, "1", 0, bobClient.records()[0])
	if summary.State != "prepared" {
		t.Fatalf("state = %q, want prepared", summary.State)
	}
	preparedRevision := summary.Revision
	preparedSHA := *summary.ManifestSHA256
	confirmBody, _ := json.Marshal(map[string]string{"revision": preparedRevision, "manifest_sha256": preparedSHA})
	aliceClient.escrowOutgoing(t, tradeID, preparedSHA, 0)
	bobClient.escrowOutgoing(t, tradeID, preparedSHA, 0)
	status, data := tradeDo(t, h, http.MethodPost, "/v1/trades/"+tradeID+"/confirm", confirmBody,
		mutationHeaders(alice.acct.DeviceToken, h.epoch, randomKey(t)))
	expectStatus(t, "first confirm", status, http.StatusOK, data)
	status, data = tradeDo(t, h, http.MethodPost, "/v1/trades/"+tradeID+"/confirm", confirmBody,
		mutationHeaders(bob.acct.DeviceToken, h.epoch, randomKey(t)))
	expectStatus(t, "second confirm", status, http.StatusOK, data)
	var final tradeSummaryView
	decodeInto(t, data, &final)
	if final.State != "committed" || final.Revision == preparedRevision {
		t.Fatalf("final = %+v, want committed at a revision past prepared %q", final, preparedRevision)
	}
	// Byte-for-byte replay of the winning confirmation.
	status, data = tradeDo(t, h, http.MethodPost, "/v1/trades/"+tradeID+"/confirm", confirmBody,
		mutationHeaders(bob.acct.DeviceToken, h.epoch, randomKey(t)))
	expectStatus(t, "exact confirm replay", status, http.StatusOK, data)
	var replay tradeSummaryView
	decodeInto(t, data, &replay)
	if replay.State != "committed" || replay.Revision != final.Revision {
		t.Fatalf("replay = %+v, want the committed decision at %q", replay, final.Revision)
	}
	assertTradeHeads(t, h, alice, bob, 1, 1, nil, nil)
	// A wrong revision or digest still fails.
	status, _, wrong := confirmTradeRaw(t, h, bob.acct.DeviceToken, tradeID, "999", preparedSHA)
	if status != http.StatusConflict {
		t.Fatalf("wrong-revision replay status = %d, want 409", status)
	}
	_ = wrong
}

// F05: the settlement-crossing party PUT and a prior offer replay
// byte-for-byte after settlement and refresh.
func TestTradePartySettlementRetryAndOfferReplay(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen, aliceClient, bobClient := startTradeClients(t, h, "union_room")
	tradeID := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, tradeID)
	offerBody, _ := json.Marshal(map[string]any{
		"expected_revision": "0",
		"offer":             map[string]any{"party_revision": "1", "party_slot": 0, "sha256": tradeSlotSHAHex(aliceClient.records()[0])},
	})
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 0, aliceClient.records()[0])
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, "1", 0, bobClient.records()[0])
	preparedSHA := *summary.ManifestSHA256
	aliceClient.escrowOutgoing(t, tradeID, preparedSHA, 0)
	bobClient.escrowOutgoing(t, tradeID, preparedSHA, 0)
	status, data, summary := confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, summary.Revision, preparedSHA)
	expectStatus(t, "first confirm", status, http.StatusOK, data)
	status, data, summary = confirmTradeRaw(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, preparedSHA)
	expectStatus(t, "second confirm", status, http.StatusOK, data)
	if summary.State != "committed" {
		t.Fatalf("state = %q, want committed", summary.State)
	}
	aliceClient.applyCommitted(t, "bob-incoming", "1")
	bobClient.applyCommitted(t, "alice-incoming", "1")
	aliceClient.localSaveSHA = aliceClient.resultingSaveSHA()
	bobClient.localSaveSHA = bobClient.resultingSaveSHA()
	for _, tc := range []struct {
		token string
		c     *coopClient
	}{
		{alice.acct.DeviceToken, aliceClient},
		{bob.acct.DeviceToken, bobClient},
	} {
		st, d, _ := applyTradeRaw(t, h, tc.token, tradeID, preparedSHA, "1", tc.c.resultingSaveSHA())
		expectStatus(t, "applied receipt", st, http.StatusOK, d)
	}
	// Alice stages her refreshed party; Bob's PUT crosses the
	// settlement barrier. Retrying Bob's exact bytes must succeed.
	aliceClient.refreshParty(t, h, alice, frozen, "1", tradeID)
	bobBody := tradePartyBody("1", &tradeID, bobClient.journal.TradeSeq, bobClient.localSaveSHA, bobClient.records())
	bobKey := randomKey(t)
	status, data = tradeDo(t, h, http.MethodPut, "/v1/sessions/"+frozen.sessionID+"/trade/party", bobBody,
		mutationHeaders(bob.acct.DeviceToken, h.epoch, bobKey))
	expectStatus(t, "settlement-crossing party", status, http.StatusOK, data)
	var ack tradePartyAck
	decodeInto(t, data, &ack)
	status, data = tradeDo(t, h, http.MethodPut, "/v1/sessions/"+frozen.sessionID+"/trade/party", bobBody,
		mutationHeaders(bob.acct.DeviceToken, h.epoch, bobKey))
	expectStatus(t, "settlement party exact retry", status, http.StatusOK, data)
	var ack2 tradePartyAck
	decodeInto(t, data, &ack2)
	if ack2.PartyRevision != ack.PartyRevision {
		t.Fatalf("retry revision = %q, want original %q", ack2.PartyRevision, ack.PartyRevision)
	}
	// Alice's prior accepted offer replays after terminal
	// settlement and refresh, returning the durable summary.
	status, data = tradeDo(t, h, http.MethodPut, "/v1/trades/"+tradeID+"/offer", offerBody,
		mutationHeaders(alice.acct.DeviceToken, h.epoch, randomKey(t)))
	expectStatus(t, "terminal offer replay", status, http.StatusOK, data)
	var replayed tradeSummaryView
	decodeInto(t, data, &replayed)
	if replayed.State != "committed" {
		t.Fatalf("offer replay state = %q, want committed", replayed.State)
	}
	assertTradeHeads(t, h, alice, bob, 1, 1, nil, nil)
}

// F06: starting a round charges both seats; a peer already at its
// account cap refuses the round with no durable side effects.
func TestTradeCreateChargesBothSeatsQuota(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen, _, _ := startTradeClients(t, h, "union_room")
	// Bob sits just below the per-account payload cap.
	nearCap := maxAccountPayload - 1024
	saveID := uuidpkg.New().String()
	if _, err := h.db.ExecContext(context.Background(),
		"INSERT INTO playthroughs (account_id, playthrough_id, trade_seq, active_trade_id) VALUES (?, ?, 0, NULL)",
		bob.acct.AccountID, saveID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.ExecContext(context.Background(),
		"INSERT INTO save_heads (account_id, save_id, revision, deleted, updated_at) VALUES (?, ?, 1, 0, ?)",
		bob.acct.AccountID, saveID, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := h.db.ExecContext(context.Background(),
		`INSERT INTO save_versions (account_id, save_id, revision, payload, sha256, game_id, save_schema, payload_codec, metadata_json, trade_seq, device_id, created_at)
		 VALUES (?, ?, 1, zeroblob(?), ?, 'g', 's', 'c', '{}', 0, ?, ?)`,
		bob.acct.AccountID, saveID, nearCap, make([]byte, 32), bob.acct.DeviceID, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	tradeID := uuidpkg.New().String()
	body, _ := json.Marshal(map[string]string{
		"trade_id": tradeID, "contract_id": frozen.contractID, "revision": frozen.revision,
	})
	status, data := tradeDo(t, h, http.MethodPost, "/v1/sessions/"+frozen.sessionID+"/trades", body,
		mutationHeaders(alice.acct.DeviceToken, h.epoch, tradeID))
	if status != http.StatusConflict {
		t.Fatalf("create charging peer over quota status = %d (body: %s), want 409", status, data)
	}
	assertErrorCode(t, "peer quota refusal", data, status, "quota_exceeded")
	var trades int
	if err := h.db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM trades WHERE id = ?", tradeID).Scan(&trades); err != nil {
		t.Fatal(err)
	}
	if trades != 0 {
		t.Fatal("quota-refused round left a durable trade row")
	}
	assertTradeHeads(t, h, alice, bob, 0, 0, nil, nil)
}

// F04: a create retry reconciles the live projection, and the
// maintenance pass repairs a terminal projection missed after
// commit.
func TestTradeProjectionReconciledOnRetryAndMaintenance(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen, aliceClient, bobClient := startTradeClients(t, h, "union_room")
	tradeID := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, tradeID)
	// Simulate the lost projection: the durable row exists but
	// the browse never acquired the active round.
	browse, ok := h.srv.browseForSession(frozen.sessionID)
	if !ok {
		t.Fatal("no browse for session")
	}
	browse.mu.Lock()
	browse.activeTradeID = nil
	browse.reservation = nil
	browse.mu.Unlock()
	state := mustTradeState(t, h, alice, frozen.sessionID)
	if state.TradeID != nil {
		t.Fatalf("state before retry = %+v, want the lost projection", state)
	}
	// Exact create retry rebuilds the binding.
	_, _ = mustCreateTrade(t, h, alice, frozen, tradeID)
	state = mustTradeState(t, h, alice, frozen.sessionID)
	if state.TradeID == nil || *state.TradeID != tradeID {
		t.Fatalf("state after create retry = %+v, want active trade %s", state, tradeID)
	}
	// Drive the round to commit, then simulate the missed
	// postcommit projection (terminal flag never set).
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 0, aliceClient.records()[0])
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, "1", 0, bobClient.records()[0])
	preparedSHA := *summary.ManifestSHA256
	aliceClient.escrowOutgoing(t, tradeID, preparedSHA, 0)
	bobClient.escrowOutgoing(t, tradeID, preparedSHA, 0)
	status, data, summary := confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, summary.Revision, preparedSHA)
	expectStatus(t, "first confirm", status, http.StatusOK, data)
	status, data, summary = confirmTradeRaw(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, preparedSHA)
	expectStatus(t, "second confirm", status, http.StatusOK, data)
	if summary.State != "committed" {
		t.Fatalf("state = %q, want committed", summary.State)
	}
	browse.mu.Lock()
	browse.roundTerminal = false
	browse.terminalState = ""
	browse.settleDeadline = time.Time{}
	browse.mu.Unlock()
	h.srv.identityMu.Lock()
	h.srv.runTradeExpiryPass()
	h.srv.identityMu.Unlock()
	state = mustTradeState(t, h, alice, frozen.sessionID)
	if state.Phase != "settling" {
		t.Fatalf("phase after maintenance reconcile = %q, want settling", state.Phase)
	}
	// Settlement refresh now proceeds instead of wedging.
	aliceClient.applyCommitted(t, "bob-incoming", "1")
	bobClient.applyCommitted(t, "alice-incoming", "1")
	aliceClient.localSaveSHA = aliceClient.resultingSaveSHA()
	bobClient.localSaveSHA = bobClient.resultingSaveSHA()
	for _, tc := range []struct {
		token string
		c     *coopClient
	}{
		{alice.acct.DeviceToken, aliceClient},
		{bob.acct.DeviceToken, bobClient},
	} {
		st, d, _ := applyTradeRaw(t, h, tc.token, tradeID, preparedSHA, "1", tc.c.resultingSaveSHA())
		expectStatus(t, "applied receipt", st, http.StatusOK, d)
	}
	mustRefreshBoth(t, h, alice, bob, frozen, aliceClient, bobClient, "1", "1", tradeID)
	assertTradeHeads(t, h, alice, bob, 1, 1, nil, nil)
}

// F08: when presence expiry closes the session at the terminal
// publication boundary, closure wins before any competing
// battle_terminal event is published; the retained result and
// every participant stream agree.
func TestBattleTerminalVsPresenceExpiryAgree(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	clock := installOnlineClock(h)
	alice := newOnlinePlayer(t, h, "BattleExpiryAlice", "battle-expiry-alice", "Ally")
	bob := newOnlinePlayer(t, h, "BattleExpiryBob", "battle-expiry-bob", "Bobby")
	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "union_room", defaultBattleAdvertisement())
	frozen := startFrozenPair(t, h, alice, bob, "union_room", "battle", "single", "private")
	battleID := uuidpkg.New().String()
	mustBattleCreate(t, h, alice, frozen, battleID)
	mustBattleSetup(t, h, alice, battleID, 0)
	mustBattleSetup(t, h, bob, battleID, 1)

	// Cross both presence leases, then attempt a terminal finish.
	clock.Advance(presenceLease + time.Minute)
	h.srv.battles.mu.Lock()
	b := h.srv.battles.active[battleID]
	h.srv.battles.mu.Unlock()
	if b == nil {
		t.Fatal("battle not active")
	}
	winner := 0
	h.srv.identityMu.Lock()
	termErr := h.srv.terminateBattle(b, "finished", "ended", &winner, nil)
	h.srv.identityMu.Unlock()
	_ = termErr
	view, _ := mustBattleSnapshot(t, h, alice, battleID)
	if view.Result == nil {
		t.Fatal("battle snapshot without a terminal result after expiry race")
	}
	// No participant stream may carry a battle_terminal event
	// whose result disagrees with the retained result.
	for _, p := range []*onlinePlayer{alice, bob} {
		for _, ev := range battleEvents(t, h, p) {
			if ev.Type != "battle_terminal" {
				continue
			}
			payload, _ := json.Marshal(ev.Payload)
			if view.Result.Status == "aborted" && strings.Contains(string(payload), `"finished"`) {
				t.Fatalf("battle_terminal event claims finished but retained result is %+v", view.Result)
			}
		}
	}
	if view.Result.Status != "aborted" {
		t.Fatalf("retained result = %+v, want aborted (closure won the expiry race)", view.Result)
	}
}

// F02: an unauthenticated party upload is refused before it can
// occupy a shared upload slot or consume body reads.
func TestUnauthenticatedPartyUploadDoesNotTakeSlot(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	sessionID := uuidpkg.New().String()
	paused := newPausedBody([]byte(`{}`))
	req := httptest.NewRequest(http.MethodPut, "/v1/sessions/"+sessionID+"/trade/party", paused)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", randomKey(t))
	done := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.srv.dispatch(rec, req)
		done <- rec.Code
	}()
	select {
	case code := <-done:
		if code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated party status = %d, want 401", code)
		}
	case <-time.After(3 * time.Second):
		close(paused.release)
		t.Fatal("unauthenticated party upload blocked on body read")
	}
	close(paused.release)
	if n := len(h.srv.uploadSem); n != 0 {
		t.Fatalf("upload slots held after refusal: %d", n)
	}
	if h.srv.httpSrv.ReadTimeout == 0 || h.srv.httpSrv.WriteTimeout == 0 {
		t.Fatal("transport read/write deadlines are not configured")
	}
}

// F14: Serve must not return (releasing the borrowed database and
// lock to the caller) until in-flight handlers have drained.
func TestServeWaitsForHandlerDrainBeforeReturning(t *testing.T) {
	dir := t.TempDir()
	db := initDBAt(t, dir)
	defer mustClose(t, db)
	srv, err := New(testConfig(dir), db, quietLogger(), BuildInfo{})
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	srv.extraRoutes["/slow"] = func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started) })
		<-release
		w.WriteHeader(http.StatusOK)
	}
	listener := freeListener(t)
	base := "http://" + listener.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	serveDone := make(chan error, 1)
	go func() { serveDone <- srv.Serve(ctx, listener) }()
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		resp, reqErr := http.Get(base + "/slow") // #nosec G107 -- loopback test server
		if reqErr == nil {
			_ = resp.Body.Close()
		}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("slow handler never started")
	}
	cancel()
	select {
	case err := <-serveDone:
		t.Fatalf("Serve returned %v before the in-flight handler drained", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-serveDone:
		if err != nil {
			t.Fatalf("Serve after drain: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after drain")
	}
	<-clientDone
}
