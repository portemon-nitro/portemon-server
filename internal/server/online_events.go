package server

import (
	"crypto/sha256"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"time"
)

// onlineReply is an already-encoded successful ephemeral response
// held for boot-scoped replay.
type onlineReply struct {
	status int
	body   []byte
}

type receiptKey struct {
	accountID string
	deviceID  string
	method    string
	path      string
	key       string
}

type storedReceipt struct {
	hash    [32]byte
	reply   onlineReply
	expires time.Time
	account string
}

// receiptHash digests the exact request bytes, matching the
// durable write-once owner: the same key with different bytes is
// a conflict even when the JSON value is equivalent.
func receiptHash(rawBody []byte) [32]byte {
	return sha256.Sum256(rawBody)
}

// deleteReceiptLocked removes a stored receipt and unwinds its
// byte and per-account count accounting. The caller must hold
// the manager mutex. The key's FIFO queue entry is left in place
// for purgeReceiptsLocked to skip as absent.
func (m *onlineManager) deleteReceiptLocked(key receiptKey, receipt *storedReceipt) {
	delete(m.receipts, key)
	m.receiptBytes -= len(receipt.reply.body)
	if m.receiptCounts[receipt.account] > 0 {
		m.receiptCounts[receipt.account]--
	}
	if m.receiptCounts[receipt.account] == 0 {
		delete(m.receiptCounts, receipt.account)
	}
}

// purgeReceiptsLocked drops expired receipts from the front of
// the FIFO queue. All receipts share receiptTTL from insert, so
// expiry order matches insert order: pop while the head receipt
// exists and is expired, skip absent (lazily deleted) keys, and
// stop at the first non-expired receipt. The caller must hold
// the manager mutex.
func (m *onlineManager) purgeReceiptsLocked(now time.Time) {
	for len(m.receiptOrder) > 0 {
		key := m.receiptOrder[0]
		receipt, ok := m.receipts[key]
		if !ok {
			m.receiptOrder[0] = receiptKey{}
			m.receiptOrder = m.receiptOrder[1:]
			continue
		}
		if now.Before(receipt.expires) {
			break
		}
		m.receiptOrder[0] = receiptKey{}
		m.receiptOrder = m.receiptOrder[1:]
		m.deleteReceiptLocked(key, receipt)
	}
	if len(m.receiptOrder) == 0 {
		m.receiptOrder = nil
	}
}

// receiptReplayLocked returns the retained reply for key when
// its digest matches hash, or a conflict when the same key was
// used with different request bytes. An expired receipt is a
// miss and is lazily deleted, so replay never depends on purge
// having reached it. The caller must hold the manager mutex.
func (m *onlineManager) receiptReplayLocked(key receiptKey, hash [32]byte) (onlineReply, bool, *apiError) {
	receipt, ok := m.receipts[key]
	if !ok {
		return onlineReply{}, false, nil
	}
	if !m.now().Before(receipt.expires) {
		m.deleteReceiptLocked(key, receipt)
		return onlineReply{}, false, nil
	}
	if receipt.hash != hash {
		return onlineReply{}, true, conflictError("idempotency_conflict", "idempotency key was used with different request bytes")
	}
	body := make([]byte, len(receipt.reply.body))
	copy(body, receipt.reply.body)
	return onlineReply{status: receipt.reply.status, body: body}, true, nil
}

// releaseReceiptReservationLocked releases one worst-case byte
// and count reservation. The caller must hold the manager mutex.
func (m *onlineManager) releaseReceiptReservationLocked(accountID string) {
	m.receiptReserved -= maxReceiptBodyBytes
	if m.receiptReservedCount > 0 {
		m.receiptReservedCount--
	}
	if m.receiptReservedPerAcct[accountID] > 0 {
		m.receiptReservedPerAcct[accountID]--
	}
	if m.receiptReservedPerAcct[accountID] == 0 {
		delete(m.receiptReservedPerAcct, accountID)
	}
}

func (m *onlineManager) receiptLookupLocked(p principal, method, path, key string, rawBody []byte) (onlineReply, bool, *apiError) {
	m.purgeReceiptsLocked(m.now())
	return m.receiptReplayLocked(receiptKey{
		accountID: p.accountID,
		deviceID:  p.deviceID,
		method:    method,
		path:      path,
		key:       key,
	}, receiptHash(rawBody))
}

// withReceipt runs fn at most once per exact request bytes and
// replays the immutable successful reply. The caller holds the
// identity gate; the callback runs outside the manager mutex.
// Failures are never cached. Capacity is reserved before fn runs.
func (m *onlineManager) withReceipt(p principal, method, path, key string, rawBody []byte, fn func() (onlineReply, error)) (onlineReply, error) {
	if !canonicalUUID(key) {
		return onlineReply{}, invalidRequest("idempotency key must be a canonical UUID")
	}
	lookupKey := receiptKey{
		accountID: p.accountID,
		deviceID:  p.deviceID,
		method:    method,
		path:      path,
		key:       key,
	}
	m.mu.Lock()
	m.purgeReceiptsLocked(m.now())
	replay, found, conflict := m.receiptReplayLocked(lookupKey, receiptHash(rawBody))
	if conflict != nil {
		m.mu.Unlock()
		return onlineReply{}, conflict
	}
	if found {
		m.mu.Unlock()
		return replay, nil
	}
	if m.receiptCounts[p.accountID]+m.receiptReservedPerAcct[p.accountID] >= maxReceiptsPerAcct {
		m.mu.Unlock()
		return onlineReply{}, newAPIError(http.StatusTooManyRequests, "rate_limited", "receipt limit reached", true)
	}
	if len(m.receipts)+m.receiptReservedCount >= maxReceipts {
		m.mu.Unlock()
		return onlineReply{}, newAPIError(http.StatusServiceUnavailable, "online_full", "receipt capacity reached", true)
	}
	// Reserve worst-case receipt bytes before any side effect: a
	// successful mutation whose reply cannot be retained is a
	// correctness failure, so capacity exhaustion refuses here,
	// before the callback runs.
	if m.receiptBytes+m.receiptReserved+maxReceiptBodyBytes > maxReceiptBytes {
		m.mu.Unlock()
		return onlineReply{}, newAPIError(http.StatusServiceUnavailable, "online_full", "receipt capacity reached", true)
	}
	m.receiptReserved += maxReceiptBodyBytes
	m.receiptReservedCount++
	m.receiptReservedPerAcct[p.accountID]++
	m.mu.Unlock()
	// The reservation is released on every exit path — error,
	// success store, and panic alike: the deferred cleanup runs
	// unless the success store below already released it.
	reserved := true
	releaseReservation := func() {
		if !reserved {
			return
		}
		reserved = false
		m.mu.Lock()
		m.releaseReceiptReservationLocked(p.accountID)
		m.mu.Unlock()
	}
	defer releaseReservation()

	reply, err := fn()
	if err != nil {
		releaseReservation()
		return onlineReply{}, err
	}
	if len(reply.body) > maxReceiptBodyBytes {
		releaseReservation()
		return onlineReply{}, unavailableError()
	}
	// Byte and count capacity were reserved before fn ran, so
	// storing the committed reply cannot fail on a concurrent fill.
	m.mu.Lock()
	defer m.mu.Unlock()
	m.releaseReceiptReservationLocked(p.accountID)
	reserved = false
	m.purgeReceiptsLocked(m.now())
	replay, found, conflict = m.receiptReplayLocked(lookupKey, receiptHash(rawBody))
	if conflict != nil {
		return onlineReply{}, conflict
	}
	if found {
		return replay, nil
	}
	hash := receiptHash(rawBody)
	storedBody := make([]byte, len(reply.body))
	copy(storedBody, reply.body)
	m.receipts[lookupKey] = &storedReceipt{
		hash:    hash,
		reply:   onlineReply{status: reply.status, body: storedBody},
		expires: m.now().Add(receiptTTL),
		account: p.accountID,
	}
	m.receiptOrder = append(m.receiptOrder, lookupKey)
	m.receiptBytes += len(storedBody)
	m.receiptCounts[p.accountID]++
	return reply, nil
}

// rawJSON embeds an already-validated JSON object verbatim.
type rawJSON []byte

func (r rawJSON) MarshalJSON() ([]byte, error) {
	if len(r) == 0 {
		return []byte("null"), nil
	}
	return []byte(r), nil
}

type eventWire struct {
	Seq     string  `json:"seq"`
	Type    string  `json:"type"`
	Payload rawJSON `json:"payload"`
}

type eventsPageWire struct {
	Events    []eventWire `json:"events"`
	NextAfter string      `json:"next_after"`
	BootID    string      `json:"boot_id"`
}

// cursorStranded relies on events[0].seq being the oldest
// retained sequence; eviction compaction copies the retained
// window in order whenever it resets the slice.
func cursorStranded(pres *presence, after int64) bool {
	if pres.lastSeq == 0 {
		return after != 0
	}
	if len(pres.events) == 0 {
		return after < pres.lastSeq
	}
	return after < pres.events[0].seq-1
}

func (m *onlineManager) pageEventsLocked(pres *presence, after int64) eventsPageWire {
	page := eventsPageWire{Events: []eventWire{}, NextAfter: strconv.FormatInt(after, 10), BootID: m.srv.bootID}
	total := 0
	start := sort.Search(len(pres.events), func(i int) bool {
		return pres.events[i].seq > after
	})
	for _, event := range pres.events[start:] {
		size := len(event.payload) + len(event.typ) + 32
		if len(page.Events) > 0 && total+size > maxPollPageBytes {
			break
		}
		total += size
		page.Events = append(page.Events, eventWire{
			Seq:     strconv.FormatInt(event.seq, 10),
			Type:    event.typ,
			Payload: rawJSON(event.payload),
		})
		page.NextAfter = strconv.FormatInt(event.seq, 10)
	}
	return page
}

func (s *Server) pollEvents(w http.ResponseWriter, r *http.Request, presenceID string) {
	values := r.URL.Query()
	if _, present := values["after"]; !present {
		s.writeError(w, r, invalidRequest("after is required"))
		return
	}
	after, afterOK := parseDecimalString(values.Get("after"))
	if !afterOK {
		s.writeError(w, r, invalidRequest("after must be a canonical decimal string"))
		return
	}
	waitSeconds := int64(20)
	if _, present := values["wait"]; present {
		parsed, ok := parseDecimalString(values.Get("wait"))
		if !ok || parsed < 0 || parsed > 20 {
			s.writeError(w, r, invalidRequest("wait must be between 0 and 20"))
			return
		}
		waitSeconds = parsed
	}

	m := s.online

	// Phase 1: current authorization, cursor validation, and
	// waiter registration happen atomically under the gate and
	// manager mutex. No lock is held across the wait.
	unlock := s.lockIdentity()
	defer unlock()
	p, gateErr, retry := s.gateCheck(r, false)
	if gateErr != nil {
		unlock()
		w.Header().Set("Retry-After", strconv.Itoa(maxInt(retry, 0)))
		s.writeError(w, r, gateErr)
		return
	}
	m.mu.Lock()
	works := m.sweepLocked(m.now())
	tgt, miss := m.pollTargetLocked(p, presenceID, after)
	fail := func(err *apiError) {
		m.mu.Unlock()
		s.dispatchCloseWorks(append(slices.Clone(works), tgt.works...))
		unlock()
		s.writeError(w, r, err)
	}
	switch miss {
	case pollFuture:
		fail(invalidRequest("event cursor is ahead of the stream"))
		return
	case pollNotFound:
		fail(notFoundError())
		return
	case pollStranded:
		fail(newAPIError(http.StatusGone, "event_cursor_expired", "event cursor has expired", false))
		return
	}
	if _, busy := m.pollByDevice[p.deviceID]; busy {
		fail(conflictError("poll_in_progress", "another poll is already in progress for this device"))
		return
	}
	m.pollCounter++
	permit := m.pollCounter
	m.pollByDevice[p.deviceID] = permit
	if !tgt.retained && !tgt.pres.closing {
		m.touchLocked(tgt.pres, m.now())
	}
	if after > tgt.pres.deliveredThrough {
		tgt.pres.deliveredThrough = after
	}
	notify := tgt.pres.notify
	hasEvents := tgt.pres.lastSeq > after
	m.mu.Unlock()
	s.dispatchCloseWorks(works)
	unlock()

	freePermit := func() {
		m.mu.Lock()
		if m.pollByDevice[p.deviceID] == permit {
			delete(m.pollByDevice, p.deviceID)
		}
		m.mu.Unlock()
	}

	if !hasEvents && !tgt.retained && waitSeconds > 0 {
		timer := time.NewTimer(time.Duration(waitSeconds) * time.Second)
		select {
		case <-notify:
			timer.Stop()
		case <-timer.C:
		case <-r.Context().Done():
			timer.Stop()
			freePermit()
			return
		}
	}

	// Phase 2: fresh authorization under the gate before any
	// authorized data is copied out.
	unlockPhase2 := s.lockIdentity()
	defer unlockPhase2()
	token, _ := bearerToken(r, "Bearer")
	fresh, authErr := s.authenticate(r.Context(), token)
	if authErr != nil {
		freePermit()
		unlockPhase2()
		var apiErr *apiError
		if errors.As(authErr, &apiErr) {
			s.writeError(w, r, apiErr)
		} else {
			s.writeError(w, r, unavailableError())
		}
		return
	}
	m.mu.Lock()
	works = m.sweepLocked(m.now())
	tgt, miss = m.pollTargetLocked(fresh, presenceID, after)
	fail = func(err *apiError) {
		m.mu.Unlock()
		s.dispatchCloseWorks(append(slices.Clone(works), tgt.works...))
		freePermit()
		unlockPhase2()
		s.writeError(w, r, err)
	}
	switch miss {
	case pollFuture:
		fail(invalidRequest("event cursor is ahead of the stream"))
		return
	case pollNotFound:
		fail(notFoundError())
		return
	case pollStranded:
		fail(newAPIError(http.StatusGone, "event_cursor_expired", "event cursor has expired", false))
		return
	}
	page := m.pageEventsLocked(tgt.pres, after)
	if last, ok := parseDecimalString(page.NextAfter); ok && last > tgt.pres.deliveredThrough {
		tgt.pres.deliveredThrough = last
	}
	if !tgt.retained && !tgt.pres.closing {
		m.touchLocked(tgt.pres, m.now())
	}
	m.mu.Unlock()
	freePermit()
	s.dispatchCloseWorks(works)
	unlockPhase2()

	body, encErr := encodeOnline(page)
	if encErr != nil {
		s.log.Error("encode poll page failed")
		s.writeError(w, r, internalError())
		return
	}
	s.finishOnline(w, r, onlineOutcome{status: http.StatusOK, body: body})
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

type pollTarget struct {
	pres     *presence
	retained bool
	works    []closeWork
}

type pollMiss int

const (
	pollOK pollMiss = iota
	pollNotFound
	pollFuture
	pollStranded
)

// pollTargetLocked resolves an owned live or retained-closed
// presence for polling. When the cursor is stranded behind the
// retained window of a live activity, it marks that session closing
// (history lost) and reports the stranded state.
func (m *onlineManager) pollTargetLocked(p principal, presenceID string, after int64) (pollTarget, pollMiss) {
	pres, live := m.byPresence[presenceID]
	retained := false
	if !live {
		closedPres, wasClosed := m.closedPresences[presenceID]
		if !wasClosed {
			return pollTarget{}, pollNotFound
		}
		pres = closedPres
		retained = true
	}
	if pres.accountID != p.accountID || pres.deviceID != p.deviceID {
		return pollTarget{}, pollNotFound
	}
	if pres.closing {
		retained = true
	}
	if after > pres.lastSeq {
		return pollTarget{}, pollFuture
	}
	if cursorStranded(pres, after) {
		var works []closeWork
		if !retained && pres.sessionID != "" {
			if sess, ok := m.sessions[pres.sessionID]; ok && sess.state == sessionActive {
				works = append(works, m.closeSessionLocked(sess, "history_lost"))
			}
		}
		return pollTarget{pres: pres, retained: retained, works: works}, pollStranded
	}
	return pollTarget{pres: pres, retained: retained}, pollOK
}
