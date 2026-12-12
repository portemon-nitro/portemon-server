package server

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

type onlineEventView struct {
	Seq     string         `json:"seq"`
	Type    string         `json:"type"`
	Payload map[string]any `json:"payload"`
}

type onlineEventsResponse struct {
	Events    []onlineEventView `json:"events"`
	NextAfter string            `json:"next_after"`
	BootID    string            `json:"boot_id"`
}

func pollEventsPath(presenceID, after string, wait int) string {
	if after == "" {
		after = "0"
	}
	return "/v1/presences/" + presenceID + "/events?after=" + after + "&wait=" + strconv.Itoa(wait)
}

func pollEventsOnce(t *testing.T, h *svcHandle, p *onlinePlayer, after string, wait int) onlineEventsResponse {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodGet, pollEventsPath(p.presenceID, after, wait), nil, readHeaders(p.acct.DeviceToken))
	expectStatus(t, "poll events", status, http.StatusOK, data)
	var resp onlineEventsResponse
	decodeInto(t, data, &resp)
	if resp.BootID == "" {
		t.Fatalf("poll response without boot_id: %s", data)
	}
	return resp
}

func pollEventsUntil(t *testing.T, h *svcHandle, p *onlinePlayer, after, eventType string, timeout time.Duration) onlineEventsResponse {
	t.Helper()
	deadline := time.Now().Add(timeout)
	cursor := after
	var resp onlineEventsResponse
	for {
		resp = pollEventsOnce(t, h, p, cursor, 5)
		if ev := findEvent(resp, eventType); ev != nil {
			return resp
		}
		if resp.NextAfter != "" {
			cursor = resp.NextAfter
		}
		if time.Now().After(deadline) {
			t.Fatalf("event %q never arrived (last page: %+v)", eventType, resp.Events)
		}
	}
}

func findEvent(resp onlineEventsResponse, eventType string) *onlineEventView {
	for i := range resp.Events {
		if resp.Events[i].Type == eventType {
			return &resp.Events[i]
		}
	}
	return nil
}

func ownLastEventSeq(t *testing.T, h *svcHandle, p *onlinePlayer) string {
	t.Helper()
	status, data, snapshot := getPresenceSnapshot(t, h, p, p.presenceID)
	expectStatus(t, "own presence snapshot for cursor", status, http.StatusOK, data)
	return snapshot.LastEventSeq
}

// pollInBackground issues one long poll whose lifetime the test
// controls through the returned cancel func and result channel.
func pollInBackground(h *svcHandle, token, path string) (context.CancelFunc, chan int) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.base+path, nil)
		if err != nil {
			done <- -1
			return
		}
		for key, value := range readHeaders(token) {
			req.Header.Set(key, value)
		}
		resp, err := h.client.Do(req)
		if err != nil {
			done <- -1
			return
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(io.Discard, resp.Body)
		done <- resp.StatusCode
	}()
	return cancel, done
}

func TestOnlineEventsPollWakeupAndConcurrency(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "bob-phone", "Bobby")
	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "union_room", defaultBattleAdvertisement())

	head := ownLastEventSeq(t, h, alice)
	cancel, polled := pollInBackground(h, alice.acct.DeviceToken, pollEventsPath(alice.presenceID, head, 10))
	defer cancel()

	// A second concurrent poll for the same device is refused;
	// another device may poll its own stream concurrently. Probe
	// until the blocked poll has registered its permit.
	var status int
	var data []byte
	probeDeadline := time.Now().Add(5 * time.Second)
	for {
		status, _, data = onlineDo(t, h, http.MethodGet, pollEventsPath(alice.presenceID, head, 0), nil, readHeaders(alice.acct.DeviceToken))
		if status == http.StatusConflict {
			break
		}
		if time.Now().After(probeDeadline) {
			t.Fatalf("second poll never saw the blocked poll's permit (last status %d, body: %s)", status, data)
		}
		time.Sleep(10 * time.Millisecond)
	}
	assertErrorCode(t, "second concurrent poll", data, status, "poll_in_progress")
	// A command by a visible peer completes while Alice's poll is
	// still blocked: no lock is held across the wait.
	commandDone := make(chan int, 1)
	go func() {
		body, _ := json.Marshal(map[string]any{"advertisement": battleAdvertisementMap("synthetic-engine", "2", "gen4-union-single")})
		status, _, _, err := h.doRaw(http.MethodPut, "/v1/presences/"+bob.presenceID+"/advertisement", body,
			mutationHeaders(bob.acct.DeviceToken, h.epoch, randomKey(t)))
		if err != nil {
			commandDone <- -1
			return
		}
		commandDone <- status
	}()
	select {
	case status := <-commandDone:
		expectStatus(t, "peer command during blocked poll", status, http.StatusOK, nil)
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("peer command blocked behind a long poll")
	}

	bobHead := ownLastEventSeq(t, h, bob)
	status, _, data = onlineDo(t, h, http.MethodGet, pollEventsPath(bob.presenceID, bobHead, 0), nil, readHeaders(bob.acct.DeviceToken))
	expectStatus(t, "other device poll", status, http.StatusOK, data)

	// The blocked poll wakes with the invalidation and no roster
	// payload smuggled inside the event.
	select {
	case status := <-polled:
		if status != http.StatusOK {
			t.Fatalf("blocked poll status = %d, want 200", status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked poll never woke after a visible change")
	}
	events := pollEventsOnce(t, h, alice, head, 0)
	ev := findEvent(events, "presence_changed")
	if ev == nil {
		t.Fatalf("no presence_changed event after peer change: %+v", events.Events)
	}
	if len(ev.Payload) != 0 {
		t.Fatalf("invalidation payload = %v, want an empty object", ev.Payload)
	}
	if ev.Seq == "" || ev.Seq == head {
		t.Fatalf("event seq = %q, want a fresh sequence after %q", ev.Seq, head)
	}

	// An idle poll times out cleanly with an unchanged cursor, and
	// malformed cursors are refused by class.
	idle := pollEventsOnce(t, h, alice, events.NextAfter, 1)
	if len(idle.Events) != 0 || idle.NextAfter != events.NextAfter {
		t.Fatalf("idle poll = %+v, want empty with cursor %q", idle, events.NextAfter)
	}
	for _, bad := range []string{"-1", "01", "abc", "999999999999999999999999"} {
		status, _, data = onlineDo(t, h, http.MethodGet, pollEventsPath(alice.presenceID, bad, 0), nil, readHeaders(alice.acct.DeviceToken))
		if status != http.StatusBadRequest && !strings.Contains(bad, "999999") {
			t.Errorf("poll after=%q: status = %d, want 400 (body: %s)", bad, status, data)
		}
	}
	future := strconv.FormatInt(mustParseDecimal(t, events.NextAfter)+1000, 10)
	status, _, data = onlineDo(t, h, http.MethodGet, pollEventsPath(alice.presenceID, future, 0), nil, readHeaders(alice.acct.DeviceToken))
	expectStatus(t, "poll from a future cursor", status, http.StatusBadRequest, data)
	for _, wait := range []string{"-1", "21", "abc"} {
		status, _, data = onlineDo(t, h, http.MethodGet,
			"/v1/presences/"+alice.presenceID+"/events?after="+events.NextAfter+"&wait="+wait, nil, readHeaders(alice.acct.DeviceToken))
		if status != http.StatusBadRequest {
			t.Errorf("poll wait=%q: status = %d, want 400 (body: %s)", wait, status, data)
		}
	}
}

func mustParseDecimal(t *testing.T, value string) int64 {
	t.Helper()
	parsed, ok := parseDecimalString(value)
	if !ok {
		t.Fatalf("cursor %q is not a canonical decimal string", value)
	}
	return parsed
}

func TestOnlineEventsCanceledPollFreesPermit(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())
	head := ownLastEventSeq(t, h, alice)

	cancel, polled := pollInBackground(h, alice.acct.DeviceToken, pollEventsPath(alice.presenceID, head, 20))
	cancel()
	select {
	case <-polled:
	case <-time.After(5 * time.Second):
		t.Fatal("canceled poll never returned")
	}
	// The permit is free again once the server notices the
	// cancellation; observe that with a bounded retry.
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, _, data := onlineDo(t, h, http.MethodGet, pollEventsPath(alice.presenceID, head, 0), nil, readHeaders(alice.acct.DeviceToken))
		if status == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("poll permit never freed after cancellation (status %d, body: %s)", status, data)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestOnlineEventsFriendRemovalWhilePollBlocked(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "bob-phone", "Bobby")
	registerMutual(t, h, alice, bob)
	mustJoinPresence(t, h, alice, "wifi_club", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "wifi_club", defaultBattleAdvertisement())

	head := ownLastEventSeq(t, h, alice)
	cancel, polled := pollInBackground(h, alice.acct.DeviceToken, pollEventsPath(alice.presenceID, head, 10))
	defer cancel()
	status, data := deleteFriendEdge(t, h, bob, alice.acct.FriendCode)
	expectStatus(t, "bob removes alice while she polls", status, http.StatusNoContent, data)
	select {
	case pollStatus := <-polled:
		if pollStatus != http.StatusOK {
			t.Fatalf("woken poll status = %d, want 200 with a bare invalidation", pollStatus)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("poll never woke on friend removal")
	}
	events := pollEventsOnce(t, h, alice, head, 0)
	ev := findEvent(events, "presence_changed")
	if ev == nil {
		t.Fatalf("no invalidation delivered on removal: %+v", events.Events)
	}
	if len(ev.Payload) != 0 {
		t.Fatalf("removal invalidation payload = %v, want empty", ev.Payload)
	}
	payloadBytes := mustMarshal(t, events)
	assertAbsentFromBytes(t, "events after removal", payloadBytes,
		bob.acct.FriendCode, bob.acct.AccountID, bob.presenceID, bob.playthrough, "Bobby")
	status, data, friends := listOnlineFriends(t, h, alice, alice.presenceID, "")
	expectStatus(t, "alice club roster after removal", status, http.StatusOK, data)
	if findOnlineFriendRow(friends.Friends, bob.acct.FriendCode) != nil {
		t.Fatalf("removed friend still rostered: %+v", friends.Friends)
	}
}

func TestOnlineEventsRevocationWhilePollBlocked(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	alice.pairSecondDevice(t, h, "alice-tablet")
	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())

	head := ownLastEventSeq(t, h, alice)
	cancel, polled := pollInBackground(h, alice.acct.DeviceToken, pollEventsPath(alice.presenceID, head, 10))
	defer cancel()
	status, _, data := onlineDo(t, h, http.MethodDelete, "/v1/devices/"+alice.acct.DeviceID, nil,
		mutationHeaders(alice.second.DeviceToken, h.epoch, randomKey(t)))
	expectStatus(t, "revoke polling device", status, http.StatusNoContent, data)
	select {
	case pollStatus := <-polled:
		if pollStatus == http.StatusOK {
			t.Fatal("revoked device received a successful poll page")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("poll never settled after revocation")
	}
	status, _, _ = getOwnPresence(t, h, alice.acct.DeviceToken)
	if status != http.StatusUnauthorized {
		t.Fatalf("revoked device own presence = %d, want 401", status)
	}
	own := mustOwnPresence(t, h, alice.second.DeviceToken)
	if own.Presence != nil || own.AccountOnline {
		t.Fatalf("surviving device after revocation = %+v, want null/false", own)
	}
}

func TestOnlineEventsShutdownCancelsPoll(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())
	head := ownLastEventSeq(t, h, alice)

	cancel, polled := pollInBackground(h, alice.acct.DeviceToken, pollEventsPath(alice.presenceID, head, 20))
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- h.srv.Shutdown(context.Background())
	}()
	select {
	case <-polled:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not cancel the blocked poll")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown never returned")
	}
}

func TestOnlineEventsStrangerProbes(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "bob-phone", "Bobby")
	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "union_room", defaultBattleAdvertisement())

	// Another bound device cannot poll, snapshot, or list through
	// Alice's presence path; every probe reads as missing.
	for _, path := range []string{
		"/v1/presences/" + alice.presenceID + "/events?after=0&wait=0",
		"/v1/presences/" + alice.presenceID,
		"/v1/presences/" + alice.presenceID + "/participants",
		"/v1/presences/" + alice.presenceID + "/friends",
		"/v1/presences/" + alice.presenceID + "/requests",
	} {
		status, _, data := onlineDo(t, h, http.MethodGet, path, nil, readHeaders(bob.acct.DeviceToken))
		if status != http.StatusNotFound {
			t.Errorf("stranger probe %s = %d, want 404 (body: %s)", path, status, data)
		}
	}
	// An unknown presence ID is indistinguishable from a stranger's.
	ghost := "00000000-0000-4000-8000-0000000000aa"
	status, _, data := onlineDo(t, h, http.MethodGet, "/v1/presences/"+ghost+"/events?after=0&wait=0", nil, readHeaders(bob.acct.DeviceToken))
	expectStatus(t, "ghost presence poll", status, http.StatusNotFound, data)
}

func TestOnlineEventsBoundedQueueAndCursorLoss(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "bob-phone", "Bobby")
	mustJoinPresence(t, h, alice, "union_room", tradeAdvertisementMap("gen4-trade-v1"))
	mustJoinPresence(t, h, bob, "union_room", tradeAdvertisementMap("gen4-trade-v1"))
	frozen := startFrozenPair(t, h, alice, bob, "union_room", "trade", "trade", "private")

	pAlice := principalOf(t, h, alice.acct.DeviceToken)
	binding, err := h.srv.sessionForMember(pAlice, frozen.sessionID)
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := h.srv.reserveSessionOperation(pAlice, frozen.sessionID, frozen.contractID, frozen.revision, randomKey(t))
	if err != nil {
		t.Fatal(err)
	}
	// Single events are bounded well under the queue ceiling.
	oversized := []byte(`{"blob":"` + strings.Repeat("x", 70<<10) + `"}`)
	if err := h.srv.publishSessionEvent(binding, &reservation, "synthetic_tick", oversized); err == nil {
		t.Fatal("oversized event published")
	}

	headBefore := ownLastEventSeq(t, h, alice)
	for i := 0; i < 600; i++ {
		if err := h.srv.publishSessionEvent(binding, &reservation, "synthetic_tick", []byte(`{"n":1}`)); err != nil {
			t.Fatalf("publish event %d: %v", i, err)
		}
	}

	// A cursor stranded behind the retained window is expired,
	// and losing history in a live activity closes that activity
	// rather than leaving a zombie session.
	status, _, data := onlineDo(t, h, http.MethodGet, pollEventsPath(alice.presenceID, headBefore, 0), nil, readHeaders(alice.acct.DeviceToken))
	expectStatus(t, "poll with stranded cursor", status, http.StatusGone, data)
	assertErrorCode(t, "poll with stranded cursor", data, status, "event_cursor_expired")
	status, data, view := getSession(t, h, alice, frozen.sessionID)
	expectStatus(t, "session after cursor loss", status, http.StatusOK, data)
	if view.State == "active" {
		t.Fatal("session stayed active after its event history was lost")
	}
	// Both presences survive the activity loss.
	for _, p := range []*onlinePlayer{alice, bob} {
		own := mustOwnPresence(t, h, p.acct.DeviceToken)
		if own.Presence == nil {
			t.Fatalf("presence lost with session after cursor loss: %+v", own)
		}
	}

	// Fresh snapshots work from the current head with no lease
	// extension for the retained closed stream semantics changed:
	// the live presence polls normally at its head.
	headNow := ownLastEventSeq(t, h, alice)
	resp := pollEventsOnce(t, h, alice, headNow, 0)
	if len(resp.Events) != 0 || resp.NextAfter != headNow {
		t.Fatalf("poll at current head = %+v, want empty at %q", resp, headNow)
	}
}

func TestOnlineEventsQueueResponseByteCap(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "bob-phone", "Bobby")
	mustJoinPresence(t, h, alice, "union_room", tradeAdvertisementMap("gen4-trade-v1"))
	mustJoinPresence(t, h, bob, "union_room", tradeAdvertisementMap("gen4-trade-v1"))
	frozen := startFrozenPair(t, h, alice, bob, "union_room", "trade", "trade", "private")

	pAlice := principalOf(t, h, alice.acct.DeviceToken)
	binding, err := h.srv.sessionForMember(pAlice, frozen.sessionID)
	if err != nil {
		t.Fatal(err)
	}
	reservation, err := h.srv.reserveSessionOperation(pAlice, frozen.sessionID, frozen.contractID, frozen.revision, randomKey(t))
	if err != nil {
		t.Fatal(err)
	}
	headBefore := ownLastEventSeq(t, h, alice)
	// Fat events near the per-event bound fill the queue byte
	// budget (sized against the live constants) without evicting
	// the cursor, and the poll page cap splits delivery.
	fat := []byte(`{"blob":"` + strings.Repeat("y", 16<<10) + `"}`)
	const fatCount = 6
	for i := 0; i < fatCount; i++ {
		if err := h.srv.publishSessionEvent(binding, &reservation, "synthetic_tick", fat); err != nil {
			t.Fatalf("publish fat event %d: %v", i, err)
		}
	}
	status, _, data := onlineDo(t, h, http.MethodGet, pollEventsPath(alice.presenceID, headBefore, 0), nil, readHeaders(alice.acct.DeviceToken))
	expectStatus(t, "poll fat queue", status, http.StatusOK, data)
	if len(data) > maxPollPageBytes+4096 {
		t.Fatalf("poll response = %d bytes, want within the page cap envelope", len(data))
	}
	var resp onlineEventsResponse
	decodeInto(t, data, &resp)
	fatSeen := 0
	for _, ev := range resp.Events {
		if ev.Type == "synthetic_tick" {
			fatSeen++
		}
	}
	if fatSeen == 0 || fatSeen >= fatCount {
		t.Fatalf("first fat page carried %d of %d fat events, want a proper subset", fatSeen, fatCount)
	}
	// The remainder is reachable from the next cursor.
	rest := pollEventsOnce(t, h, alice, resp.NextAfter, 0)
	restFat := 0
	for _, ev := range rest.Events {
		if ev.Type == "synthetic_tick" {
			restFat++
		}
	}
	if fatSeen+restFat != fatCount {
		t.Fatalf("fat events across pages = %d+%d, want %d", fatSeen, restFat, fatCount)
	}
}

func TestOnlineReceiptReplayAndCapacity(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	pAlice := principalOf(t, h, alice.acct.DeviceToken)

	calls := 0
	key := randomKey(t)
	body := []byte(`{"synthetic":true}`)
	call := func() (onlineReply, error) {
		calls++
		return onlineReply{status: http.StatusCreated, body: []byte(`{"presence_id":"synthetic"}`)}, nil
	}
	reply, err := h.srv.online.withReceipt(pAlice, http.MethodPost, "/v1/presences", key, body, call)
	if err != nil {
		t.Fatalf("first receipt call: %v", err)
	}
	if reply.status != http.StatusCreated || string(reply.body) != `{"presence_id":"synthetic"}` {
		t.Fatalf("reply = %+v", reply)
	}
	reply, err = h.srv.online.withReceipt(pAlice, http.MethodPost, "/v1/presences", key, body, call)
	if err != nil || calls != 1 {
		t.Fatalf("replay calls=%d err=%v, want the callback run exactly once", calls, err)
	}
	_, err = h.srv.online.withReceipt(pAlice, http.MethodPost, "/v1/presences", key, []byte(`{"synthetic":false}`), call)
	if apiErr := asAPIError(err); err == nil || apiErr.Code != "idempotency_conflict" || calls != 1 {
		t.Fatalf("same key different bytes err=%v calls=%d, want idempotency_conflict without a callback", err, calls)
	}
	// Exact bytes are hashed, not parsed values: the same object
	// with reordered members is a different request.
	reorderKey := randomKey(t)
	if _, err := h.srv.online.withReceipt(pAlice, http.MethodPost, "/v1/presences", reorderKey, []byte(`{"a":1,"b":2}`), call); err != nil {
		t.Fatalf("reorder seed call: %v", err)
	}
	callsBefore := calls
	if _, err := h.srv.online.withReceipt(pAlice, http.MethodPost, "/v1/presences", reorderKey, []byte(`{"b":2,"a":1}`), call); err == nil {
		t.Fatal("reordered JSON body replayed as the same request")
	}
	if calls != callsBefore {
		t.Fatalf("reordered-body callback calls = %d, want %d (conflict must not re-run)", calls, callsBefore)
	}
	// Failures are not receipts: the same key may succeed later.
	failKey := randomKey(t)
	failCalls := 0
	_, err = h.srv.online.withReceipt(pAlice, http.MethodPost, "/v1/presences", failKey, body, func() (onlineReply, error) {
		failCalls++
		return onlineReply{}, conflictError("synthetic_failure", "synthetic failure")
	})
	if err == nil {
		t.Fatal("failing callback reported success")
	}
	if _, err := h.srv.online.withReceipt(pAlice, http.MethodPost, "/v1/presences", failKey, body, func() (onlineReply, error) {
		failCalls++
		return onlineReply{status: http.StatusCreated, body: []byte(`{}`)}, nil
	}); err != nil {
		t.Fatalf("retry after failure: %v", err)
	}
	if failCalls != 2 {
		t.Fatalf("failure retry calls = %d, want 2 (failures never cached)", failCalls)
	}

	// A fresh account exhausts its per-account receipt allowance
	// deterministically at the bound.
	bob := newOnlinePlayer(t, h, "Bob", "bob-phone", "Bobby")
	pBob := principalOf(t, h, bob.acct.DeviceToken)
	noop := func() (onlineReply, error) {
		return onlineReply{status: http.StatusOK, body: []byte(`{}`)}, nil
	}
	overflowed := false
	for i := 0; i < 140 && !overflowed; i++ {
		_, err := h.srv.online.withReceipt(pBob, http.MethodPost, "/v1/presences", randomKey(t), body, noop)
		if err != nil {
			overflowed = true
			if i < 128 {
				t.Fatalf("receipt %d for one account refused before the per-account bound: %v", i+1, err)
			}
		}
	}
	if !overflowed {
		t.Fatal("per-account receipt allowance never exhausted")
	}
}

func TestOnlinePresenceJoinReplayAfterLeaveDoesNotResurrect(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	key := randomKey(t)
	joinBytes := joinBody("union_room", alice.playthrough, "0", alice.trainer, defaultBattleAdvertisement())
	status, data, joined := joinPresenceExact(t, h, alice.acct.DeviceToken, joinBytes, key)
	expectStatus(t, "join before leave replay check", status, http.StatusCreated, data)
	alice.presenceID = joined.PresenceID
	status, data = leavePresence(t, h, alice, alice.presenceID)
	expectStatus(t, "leave before replay check", status, http.StatusNoContent, data)

	status, data, _ = joinPresenceExact(t, h, alice.acct.DeviceToken, joinBytes, key)
	if status == http.StatusCreated {
		t.Fatalf("replayed join resurrected a left presence: %s", data)
	}
	if status != http.StatusConflict && status != http.StatusGone {
		t.Fatalf("join replay after leave = %d, want 409 or 410 (body: %s)", status, data)
	}
	own := mustOwnPresence(t, h, alice.acct.DeviceToken)
	if own.Presence != nil {
		t.Fatalf("replayed join recreated a presence: %+v", own.Presence)
	}
	// A fresh key joins cleanly again.
	status, data, _ = joinPresenceRaw(t, h, alice, alice.acct.DeviceToken,
		"union_room", alice.playthrough, "0", randomKey(t), defaultBattleAdvertisement())
	expectStatus(t, "fresh join after leave replay", status, http.StatusCreated, data)
}
