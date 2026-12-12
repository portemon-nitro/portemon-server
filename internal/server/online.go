package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Limits for the boot-scoped online state. Presence, groups, and
// sessions live only in memory; durable account, friend, save, and
// trade state stays in SQLite under its existing owners.
const (
	maxLivePresences    = 128
	maxGroups           = 64
	maxSessions         = 64
	maxPendingRequests  = 256
	maxClosedPresences  = 128
	maxClosedSessions   = 64
	maxReceipts         = 4096
	maxReceiptBytes     = 8 << 20
	maxReceiptsPerAcct  = 128
	maxReceiptBodyBytes = 64 << 10

	presenceLease      = 120 * time.Second
	closedRetention    = 120 * time.Second
	receiptTTL         = 10 * time.Minute
	invitationLifetime = 60 * time.Second
	groupLifetime      = 10 * time.Minute
	sessionIdleTimeout = 10 * time.Minute

	maxQueuedEvents  = 256
	maxQueuedBytes   = 128 << 10
	maxEventBytes    = 64 << 10
	maxPollPageBytes = 64 << 10
	maxPendingPerDst = 8
	maxPendingPerGrp = 8
)

// presenceProfile is the public trainer presentation attached to a
// live presence. It carries no ownership identifier.
type presenceProfile struct {
	GameID      string `json:"game_id"`
	TrainerName string `json:"trainer_name"`
	AvatarID    string `json:"avatar_id"`
}

// sessionContract is the frozen, publicly visible session manifest:
// the same bytes a candidate carries before start.
type sessionContract struct {
	ID           string                `json:"id"`
	Revision     string                `json:"revision"`
	Facility     string                `json:"facility"`
	Kind         string                `json:"kind"`
	Format       string                `json:"format"`
	Engine       *engineRef            `json:"engine"`
	Ruleset      string                `json:"ruleset"`
	Capabilities map[string]string     `json:"capabilities"`
	Participants []contractParticipant `json:"participants"`
}

// sessionState is the internal lifecycle state of a frozen
// session. It is never marshaled directly; sessionViewLocked
// converts it to the wire string.
type sessionState string

const (
	sessionActive  sessionState = "active"
	sessionClosing sessionState = "closing"
	sessionClosed  sessionState = "closed"
)

// kindIsBattleLike reports whether kind is battle or frontier.
// contract.Kind stays a plain string: it is part of the wire
// contract.
func kindIsBattleLike(kind string) bool {
	return kind == "battle" || kind == "frontier"
}

type contractParticipant struct {
	Seat          int    `json:"seat"`
	ParticipantID string `json:"participant_id"`
	Side          *int   `json:"side"`
	Battlers      []int  `json:"battlers"`
}

// seatBinding is the private exact device/account/playthrough
// binding for one frozen seat. It never crosses the wire.
type seatBinding struct {
	Seat          int
	AccountID     string
	DeviceID      string
	PlaythroughID string
	PresenceID    string
}

// sessionBinding is the detached private view of one frozen session
// for one caller.
type sessionBinding struct {
	Contract   sessionContract
	Members    []seatBinding
	CallerSeat int
}

// sessionReservation reserves the single in-flight operation of a
// session for one operation owner.
type sessionReservation struct {
	ReservationID string
	SessionID     string
	ContractID    string
	Revision      string
	OperationID   string
	Binding       sessionBinding
}

// closeWork is the detached cleanup record produced when a session
// starts closing. The concrete operation owner, if any, proves the
// close safe before finalizeSessionClose runs.
type closeWork struct {
	SessionID   string
	Kind        string
	Reason      string
	Reservation *sessionReservation
}

type storedEvent struct {
	seq     int64
	typ     string
	payload []byte
}

type presence struct {
	id            string
	accountID     string
	deviceID      string
	playthroughID string
	facility      string
	profile       presenceProfile
	reportRef     string
	advertisement advertisement

	plazaID   string
	plazaSlot int

	groupID   string
	sessionID string

	closing     bool
	closeReason string
	closed      bool
	closedAt    time.Time

	leaseDeadline time.Time

	events []storedEvent
	// eventsHead is the offset of events[0] in its backing array,
	// advanced by eviction reslicing and reset when append
	// reallocates or the retained window is compacted.
	eventsHead       int
	bytes            int
	lastSeq          int64
	deliveredThrough int64
	notify           chan struct{}
}

type plaza struct {
	id       string
	created  int64
	slots    [16]string
	occupied int
}

type onlineManager struct {
	srv *Server

	mu           sync.Mutex
	nextPlazaSeq int64

	byPresence map[string]*presence
	// byFacility indexes live presences by facility, which is
	// immutable for a presence; it mirrors byPresence exactly.
	byFacility      map[string]map[string]*presence
	byAccount       map[string]string
	closedPresences map[string]*presence
	plazas          map[string]*plaza
	plazaOrder      []*plaza

	groups   map[string]*group
	requests map[string]*invitation
	sessions map[string]*session

	consumedGroups map[string]consumedGroup

	receipts               map[receiptKey]*storedReceipt
	receiptBytes           int
	receiptReserved        int
	receiptReservedCount   int
	receiptReservedPerAcct map[string]int
	receiptCounts          map[string]int

	pollByDevice map[string]uint64
	pollCounter  uint64
}

func newOnlineManager(srv *Server) *onlineManager {
	return &onlineManager{
		srv:                    srv,
		byPresence:             map[string]*presence{},
		byFacility:             map[string]map[string]*presence{},
		byAccount:              map[string]string{},
		closedPresences:        map[string]*presence{},
		plazas:                 map[string]*plaza{},
		groups:                 map[string]*group{},
		requests:               map[string]*invitation{},
		sessions:               map[string]*session{},
		consumedGroups:         map[string]consumedGroup{},
		receipts:               map[receiptKey]*storedReceipt{},
		receiptReservedPerAcct: map[string]int{},
		receiptCounts:          map[string]int{},
		pollByDevice:           map[string]uint64{},
	}
}

func (m *onlineManager) now() time.Time {
	return m.srv.now()
}

func cloneContract(contract sessionContract) sessionContract {
	out := contract
	out.Engine = cloneEngineRef(contract.Engine)
	if contract.Capabilities == nil {
		out.Capabilities = map[string]string{}
	} else {
		out.Capabilities = make(map[string]string, len(contract.Capabilities))
		for key, value := range contract.Capabilities {
			out.Capabilities[key] = value
		}
	}
	out.Participants = make([]contractParticipant, len(contract.Participants))
	for i, participant := range contract.Participants {
		copied := participant
		if participant.Side != nil {
			side := *participant.Side
			copied.Side = &side
		}
		copied.Battlers = slices.Clone(participant.Battlers)
		if copied.Battlers == nil {
			copied.Battlers = []int{}
		}
		out.Participants[i] = copied
	}
	return out
}

func cloneBinding(binding sessionBinding) sessionBinding {
	return sessionBinding{
		Contract:   cloneContract(binding.Contract),
		Members:    slices.Clone(binding.Members),
		CallerSeat: binding.CallerSeat,
	}
}

func cloneReservation(reservation *sessionReservation) *sessionReservation {
	if reservation == nil {
		return nil
	}
	copied := *reservation
	copied.Binding = cloneBinding(reservation.Binding)
	return &copied
}

func cloneCloseWork(work closeWork) closeWork {
	work.Reservation = cloneReservation(work.Reservation)
	return work
}

func intPtr(value int) *int { return &value }

func strPtr(value string) *string { return &value }

// --- shared handler plumbing ---

type onlineOutcome struct {
	status     int
	body       []byte
	err        error
	retryAfter int
}

func (s *Server) finishOnline(w http.ResponseWriter, r *http.Request, out onlineOutcome) {
	if out.err != nil {
		var apiErr *apiError
		if errors.As(out.err, &apiErr) {
			if out.retryAfter > 0 {
				w.Header().Set("Retry-After", strconv.Itoa(out.retryAfter))
			}
			s.writeError(w, r, out.err)
			return
		}
		s.log.Error("online request failed",
			slog.String("request_id", requestIDFrom(r)),
			slog.String("error", out.err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	status := out.status
	if status == 0 {
		status = http.StatusOK
	}
	if len(out.body) > 0 {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", strconv.Itoa(len(out.body)))
	}
	w.WriteHeader(status)
	if len(out.body) > 0 {
		if _, err := w.Write(out.body); err != nil {
			s.log.Error("write online reply failed",
				slog.String("request_id", requestIDFrom(r)),
				slog.String("error", err.Error()))
		}
	}
}

// runOnlineRead is the read-only handler shape: it holds the
// identity gate for gateCheck(false) and fn, then releases the
// gate before finishOnline writes the response. fn must return
// with the manager mutex unlocked; any close-work dispatch stays
// inside fn so it keeps its original timing relative to encoding.
func (s *Server) runOnlineRead(w http.ResponseWriter, r *http.Request, fn func(p principal) (onlineReply, error)) {
	unlock := s.lockIdentity()
	defer unlock()
	p, gateErr, retry := s.gateCheck(r, false)
	if gateErr != nil {
		unlock()
		s.finishOnline(w, r, onlineOutcome{err: gateErr, retryAfter: retry})
		return
	}
	reply, err := fn(p)
	out := onlineOutcome{status: reply.status, body: reply.body}
	if err != nil {
		out = onlineOutcome{err: err}
	}
	unlock()
	s.finishOnline(w, r, out)
}

// runOnlineWrite is the receipt-backed handler shape: it holds the
// identity gate for gateCheck(true), the idempotency key check, and
// fn via withReceipt, then releases the gate before finishOnline
// writes the response. fn must return with the manager mutex
// unlocked; any close-work dispatch stays inside fn so it keeps its
// original timing relative to encoding and to receipt storage.
func (s *Server) runOnlineWrite(w http.ResponseWriter, r *http.Request, method string, rawBody []byte, fn func(p principal) (onlineReply, error)) {
	s.runOnlineWriteCollected(w, r, method, rawBody, func(p principal, _ *[]closeWork) (onlineReply, error) {
		return fn(p)
	})
}

// runOnlineWriteCollected is runOnlineWrite for handlers that
// collect sweep close work from their callback (including across a
// requireMutualFriend unlock/copy-out/relock window inside fn) and
// dispatch it after withReceipt returns, exactly as their previous
// callbackWorks code did. fn appends to the collector and must
// return with the manager mutex unlocked. Collected work is
// dispatched before the gate is released and before finishOnline,
// on both success and error; a receipt replay that never runs fn
// collects nothing.
func (s *Server) runOnlineWriteCollected(w http.ResponseWriter, r *http.Request, method string, rawBody []byte, fn func(p principal, works *[]closeWork) (onlineReply, error)) {
	unlock := s.lockIdentity()
	defer unlock()
	p, gateErr, retry := s.gateCheck(r, true)
	if gateErr != nil {
		unlock()
		s.finishOnline(w, r, onlineOutcome{err: gateErr, retryAfter: retry})
		return
	}
	key, keyErr := onlineKey(r)
	if keyErr != nil {
		unlock()
		s.finishOnline(w, r, onlineOutcome{err: keyErr})
		return
	}
	var works []closeWork
	reply, receiptErr := s.online.withReceipt(p, method, r.URL.Path, key, rawBody, func() (onlineReply, error) {
		return fn(p, &works)
	})
	s.dispatchCloseWorks(works)
	out := onlineOutcome{status: reply.status, body: reply.body}
	if receiptErr != nil {
		out = onlineOutcome{err: receiptErr}
	}
	unlock()
	s.finishOnline(w, r, out)
}

func (s *Server) normalAllowedErr(p principal) (bool, int) {
	return s.limiter.allowKeys([]rateKey{
		{key: "command:device:" + p.deviceID, burst: 30, perMinute: 120},
	})
}

// battleAllowedErr bounds battle relay commands in their own
// same-rate bucket so a long battle cannot starve ordinary
// commands (and vice versa); a 429 still mutates nothing.
func (s *Server) battleAllowedErr(p principal) (bool, int) {
	return s.limiter.allowKeys([]rateKey{
		{key: "battle:device:" + p.deviceID, burst: 30, perMinute: 120},
	})
}

// gateCheck authenticates under the caller's identity gate, applies
// the epoch precondition for writes, and consumes one normal command
// token. The caller must hold identityMu and release it before
// writing the response.
func (s *Server) gateCheck(r *http.Request, needEpoch bool) (principal, *apiError, int) {
	return s.gateCheckClass(r, needEpoch, false)
}

// gateCheckBattle is gateCheck with the battle command bucket.
func (s *Server) gateCheckBattle(r *http.Request, needEpoch bool) (principal, *apiError, int) {
	return s.gateCheckClass(r, needEpoch, true)
}

func (s *Server) gateCheckClass(r *http.Request, needEpoch, battle bool) (principal, *apiError, int) {
	token, ok := bearerToken(r, "Bearer")
	if !ok {
		return principal{}, invalidCredentialsError(), 0
	}
	p, err := s.authenticate(r.Context(), token)
	if err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) {
			return principal{}, apiErr, 0
		}
		return principal{}, unavailableError(), 0
	}
	if needEpoch && r.Header.Get("X-Portemon-Recovery-Epoch") != s.meta.RecoveryEpoch {
		epochErr := conflictError("recovery_epoch_changed", "recovery epoch has changed")
		epochErr.Details["recovery_epoch"] = s.meta.RecoveryEpoch
		return principal{}, epochErr, 0
	}
	// Exactly one bucket is consumed: battle commands never touch
	// the ordinary command allowance, and vice versa.
	var allowed bool
	var retry int
	if battle {
		allowed, retry = s.battleAllowedErr(p)
	} else {
		allowed, retry = s.normalAllowedErr(p)
	}
	if !allowed {
		return principal{}, rateLimitedError(), retry
	}
	return p, nil, 0
}

func onlineKey(r *http.Request) (string, *apiError) {
	key := r.Header.Get("Idempotency-Key")
	if !canonicalUUID(key) {
		return "", invalidRequest("Idempotency-Key must be a canonical UUID")
	}
	return key, nil
}

func encodeOnline(v any) ([]byte, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return append(body, '\n'), nil
}

func validEventPayload(payload []byte) bool {
	if len(payload) == 0 || len(payload) > maxEventBytes-1024 {
		return false
	}
	if !utf8.Valid(payload) {
		return false
	}
	trimmed := bytes.TrimSpace(payload)
	return len(trimmed) > 0 && trimmed[0] == '{'
}

// --- manager internals (mu held by caller) ---

func (m *onlineManager) notifyLocked(p *presence) {
	if p.notify == nil {
		p.notify = make(chan struct{})
		return
	}
	close(p.notify)
	p.notify = make(chan struct{})
}

func (m *onlineManager) appendEventLocked(p *presence, typ string, payload []byte) {
	copied := make([]byte, len(payload))
	copy(copied, payload)
	m.appendSharedEventLocked(p, typ, copied)
}

// appendSharedEventLocked stores the payload slice header without
// copying. The caller must guarantee the payload is never mutated
// after the call, so one backing array can be shared by every
// member a session-scoped publish fans out to. Callers that hand
// over a reusable or presence-owned buffer keep using
// appendEventLocked, which copies.
func (m *onlineManager) appendSharedEventLocked(p *presence, typ string, payload []byte) {
	p.lastSeq++
	event := storedEvent{seq: p.lastSeq, typ: typ, payload: payload}
	// An append at full capacity reallocates and copies the live
	// window to offset zero of the new backing array.
	willReallocate := len(p.events) == cap(p.events)
	p.events = append(p.events, event)
	if willReallocate {
		p.eventsHead = 0
	}
	p.bytes += len(payload) + len(typ) + 32
	for len(p.events) > maxQueuedEvents || p.bytes > maxQueuedBytes {
		oldest := p.events[0]
		p.bytes -= len(oldest.payload) + len(oldest.typ) + 32
		// Clear the evicted slot so its payload is not retained
		// by the backing array after reslicing.
		p.events[0] = storedEvent{}
		p.events = p.events[1:]
		p.eventsHead++
		if len(p.events) == 0 {
			break
		}
	}
	// Once the eviction head passes half of the backing capacity
	// (eventsHead plus the capacity still reachable from
	// events[0]), compact the retained window to a fresh backing
	// array once. Copying preserves order, so events[0].seq stays
	// the oldest retained sequence cursorStranded relies on.
	if len(p.events) > 0 && p.eventsHead > 0 {
		if backingCap := p.eventsHead + cap(p.events); p.eventsHead*2 > backingCap {
			compacted := make([]storedEvent, len(p.events))
			copy(compacted, p.events)
			p.events = compacted
			p.eventsHead = 0
		}
	}
	m.notifyLocked(p)
}

func (m *onlineManager) appendInvalidationLocked(p *presence) {
	if p.closed {
		return
	}
	if len(p.events) > 0 {
		last := p.events[len(p.events)-1]
		if last.typ == "presence_changed" && last.seq > p.deliveredThrough {
			m.notifyLocked(p)
			return
		}
	}
	m.appendEventLocked(p, "presence_changed", []byte(`{}`))
}

func (m *onlineManager) invalidateFacilityLocked(facility, excludeID string) {
	for _, pres := range m.byFacility[facility] {
		if pres.closing || pres.id == excludeID {
			continue
		}
		m.appendInvalidationLocked(pres)
	}
}

func (m *onlineManager) statusOfLocked(p *presence) string {
	if p.closing || p.closed {
		return "closing"
	}
	if p.sessionID != "" {
		if sess, ok := m.sessions[p.sessionID]; ok {
			if sess.contract.Kind == "trade" {
				return "in_trade"
			}
			return "in_battle"
		}
	}
	if p.groupID != "" {
		if grp, ok := m.groups[p.groupID]; ok {
			if grpMemberCount(grp) >= grp.capacity {
				return "negotiating"
			}
			return "recruiting"
		}
	}
	return "available"
}

func (m *onlineManager) touchLocked(p *presence, now time.Time) {
	p.leaseDeadline = now.Add(presenceLease)
}

// boundPresenceLocked returns the live presence only when it belongs
// to the caller's exact account and device and is not closing.
func (m *onlineManager) boundPresenceLocked(p principal, presenceID string) *presence {
	pres, ok := m.byPresence[presenceID]
	if !ok || pres.closing || pres.accountID != p.accountID || pres.deviceID != p.deviceID {
		return nil
	}
	return pres
}

func (m *onlineManager) allocatePlazaLocked(pres *presence) {
	for _, shard := range m.plazaOrder {
		if shard.occupied >= 16 {
			continue
		}
		for slot, occupant := range shard.slots {
			if occupant == "" {
				shard.slots[slot] = pres.id
				shard.occupied++
				pres.plazaID = shard.id
				pres.plazaSlot = slot
				return
			}
		}
	}
	m.nextPlazaSeq++
	shard := &plaza{id: uuid.New().String(), created: m.nextPlazaSeq}
	shard.slots[0] = pres.id
	shard.occupied = 1
	m.plazas[shard.id] = shard
	m.plazaOrder = append(m.plazaOrder, shard)
	pres.plazaID = shard.id
	pres.plazaSlot = 0
}

func (m *onlineManager) releasePlazaLocked(pres *presence) {
	if pres.plazaID == "" {
		return
	}
	shard, ok := m.plazas[pres.plazaID]
	if !ok {
		return
	}
	if shard.slots[pres.plazaSlot] == pres.id {
		shard.slots[pres.plazaSlot] = ""
		shard.occupied--
	}
	if shard.occupied <= 0 {
		delete(m.plazas, shard.id)
		order := m.plazaOrder[:0]
		for _, candidate := range m.plazaOrder {
			if candidate.id != shard.id {
				order = append(order, candidate)
			}
		}
		m.plazaOrder = order
	}
}

func (m *onlineManager) removePresenceLocked(pres *presence, now time.Time) {
	if pres.plazaID != "" {
		m.releasePlazaLocked(pres)
	}
	delete(m.byPresence, pres.id)
	if bucket, ok := m.byFacility[pres.facility]; ok {
		delete(bucket, pres.id)
		if len(bucket) == 0 {
			delete(m.byFacility, pres.facility)
		}
	}
	if m.byAccount[pres.accountID] == pres.id {
		delete(m.byAccount, pres.accountID)
	}
	pres.closed = true
	pres.closedAt = now
	pres.groupID = ""
	pres.sessionID = ""
	reason := pres.closeReason
	if reason == "" {
		reason = "user_leave"
	}
	payload, err := encodeOnline(struct {
		Reason string `json:"reason"`
	}{Reason: reason})
	if err == nil {
		// The closure notice is appended to the retained queue
		// after the closed flag is set so appendEventLocked still
		// records it.
		pres.closed = false
		m.appendEventLocked(pres, "presence_closed", payload)
		pres.closed = true
	}
	m.closedPresences[pres.id] = pres
	for len(m.closedPresences) > maxClosedPresences {
		var oldestID string
		var oldest time.Time
		first := true
		for id, candidate := range m.closedPresences {
			if first || candidate.closedAt.Before(oldest) {
				oldestID = id
				oldest = candidate.closedAt
				first = false
			}
		}
		delete(m.closedPresences, oldestID)
	}
}

// sweepLocked applies clock-driven expiry. It returns close work for
// sessions it newly marked closing; the caller dispatches that work
// after releasing the manager mutex.
func (m *onlineManager) sweepLocked(now time.Time) []closeWork {
	var works []closeWork
	for id, pres := range m.closedPresences {
		if now.After(pres.closedAt.Add(closedRetention)) {
			delete(m.closedPresences, id)
		}
	}
	for id, sess := range m.sessions {
		if sess.state == sessionClosed && now.After(sess.closedAt.Add(closedRetention)) {
			delete(m.sessions, id)
			for groupID, consumed := range m.consumedGroups {
				if consumed.sessionID == id {
					delete(m.consumedGroups, groupID)
				}
			}
		}
	}
	for _, grp := range m.groups {
		if !now.Before(grp.deadline) {
			m.disbandGroupLocked(grp)
		}
	}
	for _, sess := range m.sessions {
		if sess.state == sessionActive && sess.frontier != nil && sess.frontier.phase != frontierPhaseTerminal {
			ch := sess.frontier
			if !now.Before(ch.hardDeadline) || (ch.activeBattleID == "" && !now.Before(ch.progressDeadline)) {
				works = append(works, m.closeSessionLocked(sess, "session_timeout"))
				continue
			}
		}
		if sess.state == sessionActive && sess.reservation == nil && !now.Before(sess.idleDeadline) {
			works = append(works, m.closeSessionLocked(sess, "session_timeout"))
		}
	}
	// Collect first: expiry handling mutates the live maps.
	var expired []*presence
	for _, pres := range m.byPresence {
		if !pres.closing && !now.Before(pres.leaseDeadline) {
			expired = append(expired, pres)
		}
	}
	for _, pres := range expired {
		pres.closing = true
		pres.closeReason = "presence_expired"
		works = append(works, m.detachPresenceLocked(pres, now, "presence_expired")...)
		if pres.sessionID == "" {
			m.removePresenceLocked(pres, now)
		}
	}
	return works
}

// detachPresenceLocked removes a closing presence from its group and
// pending requests and closes its session, returning any close work.
func (m *onlineManager) detachPresenceLocked(pres *presence, now time.Time, sessionReason string) []closeWork {
	var works []closeWork
	if pres.groupID != "" {
		if grp, ok := m.groups[pres.groupID]; ok {
			if grp.leaderID == pres.id {
				m.disbandGroupLocked(grp)
			} else {
				m.removeMemberLocked(grp, pres)
			}
		}
		pres.groupID = ""
	}
	for _, affected := range m.cancelRequestsWhereLocked(func(req *invitation) bool {
		return req.fromID == pres.id || req.toID == pres.id
	}) {
		if other := m.byPresence[affected]; other != nil {
			m.appendInvalidationLocked(other)
		}
	}
	if pres.sessionID != "" {
		if sess, ok := m.sessions[pres.sessionID]; ok && sess.state == sessionActive {
			works = append(works, m.closeSessionLocked(sess, sessionReason))
		}
	}
	return works
}

func (m *onlineManager) closeSessionLocked(sess *session, reason string) closeWork {
	if sess.frontier != nil {
		m.markFrontierTerminalLocked(sess, frontierResultAborted)
	}
	sess.state = sessionClosing
	reasonCopy := reason
	sess.closeReason = &reasonCopy
	payload, err := encodeOnline(struct {
		SessionID string `json:"session_id"`
		Reason    string `json:"reason"`
	}{SessionID: sess.id, Reason: reason})
	if err == nil {
		for _, member := range sess.bindings {
			if pres, ok := m.byPresence[member.PresenceID]; ok {
				m.appendSharedEventLocked(pres, "session_closed", payload)
			}
		}
	}
	return closeWork{
		SessionID:   sess.id,
		Kind:        sess.contract.Kind,
		Reason:      reason,
		Reservation: cloneReservation(sess.reservation),
	}
}

func (m *onlineManager) finalizeSessionCloseLocked(sess *session, now time.Time) {
	sess.state = sessionClosed
	sess.closedAt = now
	sess.reservation = nil
	for _, member := range sess.bindings {
		pres, ok := m.byPresence[member.PresenceID]
		if !ok || pres.sessionID == "" || pres.sessionID != sess.id {
			continue
		}
		pres.sessionID = ""
		if pres.closing {
			m.removePresenceLocked(pres, now)
		}
	}
}

// dispatchCloseWorks runs concrete cleanup outside the manager
// mutex. Trade sessions delegate to the trade owner, which must
// prove the durable round safe (terminal or aborted) before the
// session may finalize; a failed proof leaves the closing fence
// in place for the maintenance retry. Battle sessions delegate to
// the battle owner, which freezes the volatile battle as aborted
// (history loss maps to its own reason) and only then may the
// session finalize. Sessions of other kinds with no operation
// reservation finalize directly.
func (s *Server) dispatchCloseWorks(works []closeWork) {
	for _, work := range works {
		if work.Kind == "trade" {
			if s.closeTradeSession(work) {
				if err := s.finalizeSessionClose(work); err != nil {
					s.log.Debug("finalize trade session close skipped", slog.String("error", err.Error()))
				}
			}
			continue
		}
		if kindIsBattleLike(work.Kind) {
			if work.Reservation == nil {
				if err := s.finalizeSessionClose(work); err != nil {
					s.log.Debug("finalize automatic session close skipped", slog.String("error", err.Error()))
				}
				continue
			}
			if s.abortBattleForSession(work) {
				if err := s.finalizeSessionClose(work); err != nil {
					s.log.Debug("finalize battle session close skipped", slog.String("error", err.Error()))
				}
			}
			continue
		}
		if work.Reservation == nil {
			if err := s.finalizeSessionClose(work); err != nil {
				s.log.Debug("finalize automatic session close skipped", slog.String("error", err.Error()))
			}
		}
	}
}

// --- session operation provider surface ---

// withOnline runs fn with the manager mutex held, after sweeping
// expired state, then unlocks and dispatches the sweep's close work
// before returning fn's result. fn must not dispatch close work
// itself: withOnline dispatches the sweep works exactly once.
func withOnline[T any](s *Server, fn func(m *onlineManager) (T, error)) (T, error) {
	m := s.online
	m.mu.Lock()
	works := m.sweepLocked(m.now())
	result, err := fn(m)
	m.mu.Unlock()
	s.dispatchCloseWorks(works)
	return result, err
}

func (s *Server) touchPresence(p principal, presenceID string) error {
	_, err := withOnline(s, func(m *onlineManager) (struct{}, error) {
		pres := m.boundPresenceLocked(p, presenceID)
		if pres == nil {
			found, ok := m.byPresence[presenceID]
			if ok && found.accountID == p.accountID && found.deviceID == p.deviceID {
				return struct{}{}, conflictError("presence_expired", "presence is no longer live")
			}
			return struct{}{}, notFoundError()
		}
		m.touchLocked(pres, m.now())
		return struct{}{}, nil
	})
	return err
}

func (m *onlineManager) bindingForLocked(p principal, sess *session) (sessionBinding, error) {
	seat := -1
	for i, member := range sess.bindings {
		if member.AccountID == p.accountID && member.DeviceID == p.deviceID {
			seat = i
			break
		}
	}
	if seat < 0 {
		return sessionBinding{}, notFoundError()
	}
	member := sess.bindings[seat]
	pres, ok := m.byPresence[member.PresenceID]
	if !ok || pres.closing || pres.deviceID != p.deviceID || pres.sessionID == "" || pres.sessionID != sess.id {
		return sessionBinding{}, notFoundError()
	}
	return sessionBinding{
		Contract:   cloneContract(sess.contract),
		Members:    slices.Clone(sess.bindings),
		CallerSeat: seat,
	}, nil
}

func (s *Server) sessionForMember(p principal, sessionID string) (sessionBinding, error) {
	return withOnline(s, func(m *onlineManager) (sessionBinding, error) {
		sess, ok := m.sessions[sessionID]
		if !ok || sess.state != sessionActive {
			return sessionBinding{}, notFoundError()
		}
		return m.bindingForLocked(p, sess)
	})
}

func sameReservation(a, b *sessionReservation) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.ReservationID == b.ReservationID && a.SessionID == b.SessionID &&
		a.ContractID == b.ContractID && a.Revision == b.Revision && a.OperationID == b.OperationID
}

func (s *Server) reserveSessionOperation(p principal, sessionID, contractID, revision, operationID string) (sessionReservation, error) {
	if !canonicalUUID(operationID) {
		return sessionReservation{}, invalidRequest("operation_id must be a canonical UUID")
	}
	return withOnline(s, func(m *onlineManager) (sessionReservation, error) {
		sess, ok := m.sessions[sessionID]
		if !ok {
			return sessionReservation{}, notFoundError()
		}
		if sess.state != sessionActive {
			return sessionReservation{}, conflictError("session_busy", "session is not active")
		}
		binding, err := m.bindingForLocked(p, sess)
		if err != nil {
			return sessionReservation{}, err
		}
		if sess.contract.ID != contractID || sess.contract.Revision != revision {
			return sessionReservation{}, conflictError("contract_conflict", "session contract does not match")
		}
		if sess.reservation != nil {
			if sess.reservation.OperationID == operationID {
				reservation := cloneReservation(sess.reservation)
				if reservation != nil {
					return *reservation, nil
				}
				return sessionReservation{}, internalError()
			}
			return sessionReservation{}, conflictError("session_busy", "session already has an operation")
		}
		reservation := &sessionReservation{
			ReservationID: uuid.New().String(),
			SessionID:     sess.id,
			ContractID:    sess.contract.ID,
			Revision:      sess.contract.Revision,
			OperationID:   operationID,
			Binding:       binding,
		}
		sess.reservation = reservation
		copied := cloneReservation(reservation)
		if copied == nil {
			return sessionReservation{}, internalError()
		}
		return *copied, nil
	})
}

func contractsEqual(a, b sessionContract) bool {
	if a.ID != b.ID || a.Revision != b.Revision || a.Facility != b.Facility || a.Kind != b.Kind ||
		a.Format != b.Format || a.Ruleset != b.Ruleset {
		return false
	}
	if (a.Engine == nil) != (b.Engine == nil) {
		return false
	}
	if a.Engine != nil && *a.Engine != *b.Engine {
		return false
	}
	if len(a.Capabilities) != len(b.Capabilities) {
		return false
	}
	for key, value := range a.Capabilities {
		if b.Capabilities[key] != value {
			return false
		}
	}
	if len(a.Participants) != len(b.Participants) {
		return false
	}
	for i := range a.Participants {
		pa, pb := a.Participants[i], b.Participants[i]
		if pa.Seat != pb.Seat || pa.ParticipantID != pb.ParticipantID || !sameSideValue(pa.Side, pb.Side) ||
			!slices.Equal(pa.Battlers, pb.Battlers) {
			return false
		}
	}
	return true
}

// sameSeatIdentities compares the detached binding to the frozen
// session by seat and presence identity. The copy's private fields
// are not authoritative; the reservation match is.
func sameSeatIdentities(detached, frozen []seatBinding) bool {
	if len(detached) != len(frozen) {
		return false
	}
	for i := range detached {
		if detached[i].Seat != frozen[i].Seat || detached[i].PresenceID != frozen[i].PresenceID {
			return false
		}
	}
	return true
}

func sameSideValue(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// publishLocked fans one session-scoped payload out to every
// member presence. Every caller passes a freshly encoded buffer
// that is never mutated after publishing (terminal hashes only
// read it), so all members share the one backing array.
func (m *onlineManager) publishLocked(sess *session, eventType string, payload []byte) {
	for _, member := range sess.bindings {
		if pres, ok := m.byPresence[member.PresenceID]; ok {
			m.appendSharedEventLocked(pres, eventType, payload)
		}
	}
}

func (s *Server) publishSessionEvent(binding sessionBinding, reservation *sessionReservation, eventType string, payload []byte) error {
	if !validOnlineIdentifier(eventType) {
		return invalidRequest("event type is invalid")
	}
	if !validEventPayload(payload) {
		return invalidRequest("event payload must be a bounded JSON object")
	}
	_, err := withOnline(s, func(m *onlineManager) (struct{}, error) {
		var sess *session
		if reservation != nil {
			sess = m.sessions[reservation.SessionID]
		} else {
			for _, candidate := range m.sessions {
				if candidate.contract.ID == binding.Contract.ID {
					sess = candidate
					break
				}
			}
		}
		if sess == nil || sess.state == sessionClosed {
			return struct{}{}, notFoundError()
		}
		// Battle publications require an active session: expiry that
		// sweeps this session closing at the publication boundary
		// wins before any competing event is appended. (Trade
		// publications are exempt: their durable row already won at
		// SQL, so the event can only restate the recorded outcome.)
		if kindIsBattleLike(sess.contract.Kind) && sess.state != sessionActive {
			return struct{}{}, conflictError("session_busy", "session is closing")
		}
		if !contractsEqual(binding.Contract, sess.contract) || !sameSeatIdentities(binding.Members, sess.bindings) ||
			binding.CallerSeat < 0 || binding.CallerSeat >= len(sess.bindings) {
			return struct{}{}, conflictError("contract_conflict", "session binding does not match the frozen session")
		}
		if reservation != nil {
			if sess.reservation == nil || !sameReservation(sess.reservation, reservation) {
				return struct{}{}, conflictError("session_busy", "session reservation does not match")
			}
		} else {
			if sess.state != sessionActive || sess.reservation != nil {
				return struct{}{}, conflictError("session_busy", "session is not available for a browse event")
			}
		}
		m.publishLocked(sess, eventType, payload)
		return struct{}{}, nil
	})
	return err
}

func (s *Server) finishSessionOperation(reservation sessionReservation, terminalEvent []byte) error {
	if !validEventPayload(terminalEvent) {
		return invalidRequest("terminal event must be a bounded JSON object")
	}
	_, err := withOnline(s, func(m *onlineManager) (struct{}, error) {
		sess, ok := m.sessions[reservation.SessionID]
		if !ok {
			return struct{}{}, notFoundError()
		}
		hash := fmt.Sprintf("%x", sha256.Sum256(terminalEvent))
		// An exact repeat finish is a no-op while the finished
		// reservation is retained.
		if sess.finishedReservation != nil && sameReservation(sess.finishedReservation, &reservation) &&
			sess.finishedHash == hash {
			if sess.state == sessionClosed || sess.reservation == nil || sameReservation(sess.reservation, &reservation) {
				if sess.state != sessionClosed || sess.finishedViaFinish {
					return struct{}{}, nil
				}
			}
		}
		if sess.state == sessionClosed {
			return struct{}{}, conflictError("session_busy", "session is closed")
		}
		if sess.reservation == nil || !sameReservation(sess.reservation, &reservation) {
			return struct{}{}, conflictError("session_busy", "session reservation does not match")
		}
		now := m.now()
		m.publishLocked(sess, "operation_finished", terminalEvent)
		reservationCopy := cloneReservation(sess.reservation)
		sess.finishedReservation = reservationCopy
		sess.finishedHash = hash
		sess.finishedViaFinish = true
		if sess.state == sessionClosing {
			m.finalizeSessionCloseLocked(sess, now)
			return struct{}{}, nil
		}
		if sess.contract.Kind == "battle" {
			sess.state = sessionClosing
			sess.reservation = nil
			m.finalizeSessionCloseLocked(sess, now)
		} else {
			sess.reservation = nil
			sess.idleDeadline = now.Add(sessionIdleTimeout)
		}
		return struct{}{}, nil
	})
	return err
}

func (s *Server) releaseSessionReservation(reservation sessionReservation) error {
	_, err := withOnline(s, func(m *onlineManager) (struct{}, error) {
		sess, ok := m.sessions[reservation.SessionID]
		if !ok || sess.reservation == nil || !sameReservation(sess.reservation, &reservation) {
			return struct{}{}, conflictError("session_busy", "session reservation does not match")
		}
		sess.reservation = nil
		return struct{}{}, nil
	})
	return err
}

func (s *Server) closeSession(sessionID, reason string) (closeWork, error) {
	switch reason {
	case "user_leave", "presence_expired", "device_revoked", "friend_removed", "history_lost", "session_timeout", "server_shutdown":
	default:
		return closeWork{}, invalidRequest("close reason is invalid")
	}
	work, err := withOnline(s, func(m *onlineManager) (closeWork, error) {
		sess, ok := m.sessions[sessionID]
		if !ok || sess.state != sessionActive {
			return closeWork{}, conflictError("session_busy", "session is not active")
		}
		return m.closeSessionLocked(sess, reason), nil
	})
	if err != nil {
		return closeWork{}, err
	}
	return cloneCloseWork(work), nil
}

func (s *Server) finalizeSessionClose(work closeWork) error {
	_, err := withOnline(s, func(m *onlineManager) (struct{}, error) {
		sess, ok := m.sessions[work.SessionID]
		if !ok {
			return struct{}{}, notFoundError()
		}
		if sess.state == sessionClosed {
			return struct{}{}, nil
		}
		if sess.state != sessionClosing {
			return struct{}{}, conflictError("session_busy", "session is not closing")
		}
		if sess.contract.Kind != work.Kind || sess.closeReason == nil || *sess.closeReason != work.Reason ||
			!sameReservation(sess.reservation, work.Reservation) {
			return struct{}{}, conflictError("contract_conflict", "close work does not match the closing session")
		}
		m.finalizeSessionCloseLocked(sess, m.now())
		return struct{}{}, nil
	})
	return err
}

// --- maintenance and invalidation ---

func (s *Server) onlineMaintenanceLoop() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.rootCtx.Done():
			return
		case <-ticker.C:
			s.identityMu.Lock()
			m := s.online
			m.mu.Lock()
			works := m.sweepLocked(m.now())
			// Retry fenced reservations one bounded pass per tick.
			// Trade sessions are retried too, including browse-only
			// closes whose durable proof may not have landed yet.
			for _, sess := range m.sessions {
				if sess.state == sessionClosing && sess.reservation != nil {
					works = append(works, cloneCloseWork(closeWork{
						SessionID:   sess.id,
						Kind:        sess.contract.Kind,
						Reason:      reasonOr(sess.closeReason, "user_leave"),
						Reservation: sess.reservation,
					}))
				} else if sess.state == sessionClosing && sess.contract.Kind == "trade" {
					works = append(works, cloneCloseWork(closeWork{
						SessionID: sess.id,
						Kind:      sess.contract.Kind,
						Reason:    reasonOr(sess.closeReason, "user_leave"),
					}))
				}
			}
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			// Between bounded passes, honor shutdown promptly so the
			// maintenance join is not held by a stale tick: root
			// cancellation (checked here) ends the pass early.
			cleanupDone := func() bool {
				select {
				case <-s.rootCtx.Done():
					return true
				default:
					return false
				}
			}
			if !cleanupDone() {
				s.runBattleMaintenance()
			}
			if !cleanupDone() {
				s.runTradeExpiryPass()
			}
			if !cleanupDone() {
				s.runDurableCleanup()
			}
			s.identityMu.Unlock()
		}
	}
}

func reasonOr(reason *string, fallback string) string {
	if reason == nil {
		return fallback
	}
	return *reason
}

// invalidateAccountLocked closes the live presence bound to one
// account (optionally only one device) after a durable credential
// change. The caller holds identityMu; the returned work is
// dispatched outside the manager mutex but inside the gate.
func (s *Server) invalidateAccountLocked(accountID, deviceID string) []closeWork {
	m := s.online
	m.mu.Lock()
	defer m.mu.Unlock()
	works := m.sweepLocked(m.now())
	var targets []*presence
	for _, pres := range m.byPresence {
		if pres.accountID == accountID && (deviceID == "" || pres.deviceID == deviceID) && !pres.closing {
			targets = append(targets, pres)
		}
	}
	for _, pres := range targets {
		pres.closing = true
		pres.closeReason = "device_revoked"
		works = append(works, m.detachPresenceLocked(pres, m.now(), "device_revoked")...)
		if pres.sessionID == "" {
			m.removePresenceLocked(pres, m.now())
		}
	}
	return works
}

// --- presence HTTP handlers ---

type joinRequestWire struct {
	Facility      *string          `json:"facility"`
	PlaythroughID *string          `json:"playthrough_id"`
	TradeSeq      *string          `json:"trade_seq"`
	Profile       *presenceProfile `json:"profile"`
	Advertisement *advertisement   `json:"advertisement"`
}

type joinResponseWire struct {
	PresenceID string  `json:"presence_id"`
	BootID     string  `json:"boot_id"`
	Facility   string  `json:"facility"`
	PlazaID    *string `json:"plaza_id"`
}

type ownBindingWire struct {
	PresenceID    string  `json:"presence_id"`
	ParticipantID string  `json:"participant_id"`
	PlaythroughID string  `json:"playthrough_id"`
	Facility      string  `json:"facility"`
	PlazaID       *string `json:"plaza_id"`
	GroupID       *string `json:"group_id"`
	SessionID     *string `json:"session_id"`
}

type ownPresenceWire struct {
	BootID        string          `json:"boot_id"`
	Presence      *ownBindingWire `json:"presence"`
	AccountOnline bool            `json:"account_online"`
}

type ownSnapshotWire struct {
	Presence      participantWire `json:"presence"`
	OwnBinding    *ownBindingWire `json:"own_binding"`
	BootID        string          `json:"boot_id"`
	LastEventSeq  string          `json:"last_event_seq"`
	GroupID       *string         `json:"group_id"`
	SessionID     *string         `json:"session_id"`
	PlaythroughID *string         `json:"playthrough_id"`
}

func validatePresenceProfile(profile presenceProfile) error {
	if !validOnlineIdentifier(profile.GameID) || !validOnlineIdentifier(profile.AvatarID) {
		return invalidRequest("profile game_id and avatar_id must be valid identifiers")
	}
	if !validateDisplayName(profile.TrainerName, 1) {
		return invalidRequest("profile trainer_name must be 1-32 characters without control characters")
	}
	return nil
}

func ownBindingLocked(pres *presence) *ownBindingWire {
	binding := &ownBindingWire{
		PresenceID:    pres.id,
		ParticipantID: pres.id,
		PlaythroughID: pres.playthroughID,
		Facility:      pres.facility,
	}
	if pres.plazaID != "" {
		binding.PlazaID = strPtr(pres.plazaID)
	}
	if pres.groupID != "" {
		binding.GroupID = strPtr(pres.groupID)
	}
	if pres.sessionID != "" {
		binding.SessionID = strPtr(pres.sessionID)
	}
	return binding
}

func (s *Server) createPresence(w http.ResponseWriter, r *http.Request) {
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req joinRequestWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Facility == nil || req.PlaythroughID == nil || req.TradeSeq == nil ||
		req.Profile == nil || req.Advertisement == nil {
		s.writeError(w, r, invalidRequest("facility, playthrough_id, trade_seq, profile, and advertisement are required"))
		return
	}
	if !validFacility(*req.Facility) {
		s.writeError(w, r, invalidRequest("facility is not supported"))
		return
	}
	if !canonicalUUID(*req.PlaythroughID) {
		s.writeError(w, r, invalidRequest("playthrough_id must be a canonical UUID"))
		return
	}
	tradeSeq, ok := parseDecimalString(*req.TradeSeq)
	if !ok {
		s.writeError(w, r, invalidRequest("trade_seq must be a canonical decimal string"))
		return
	}
	if err := validatePresenceProfile(*req.Profile); err != nil {
		s.writeError(w, r, err)
		return
	}
	if err := validateAdvertisement(*req.Advertisement); err != nil {
		s.writeError(w, r, err)
		return
	}

	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		key, keyErr := onlineKey(r)
		if keyErr != nil {
			return onlineOutcome{err: keyErr}
		}
		m := s.online
		// Exact replay first: a live binding replays its original
		// admission, a closed one never resurrects.
		m.mu.Lock()
		sweepWorks := m.sweepLocked(m.now())
		replay, found, conflict := m.receiptLookupLocked(p, http.MethodPost, "/v1/presences", key, rawBody)
		if conflict != nil {
			m.mu.Unlock()
			s.dispatchCloseWorks(sweepWorks)
			return onlineOutcome{err: conflict}
		}
		if found {
			var probe struct {
				PresenceID string `json:"presence_id"`
			}
			_ = json.Unmarshal(replay.body, &probe)
			pres, live := m.byPresence[probe.PresenceID]
			if live && pres.accountID == p.accountID && pres.deviceID == p.deviceID && !pres.closing {
				m.touchLocked(pres, m.now())
				m.mu.Unlock()
				s.dispatchCloseWorks(sweepWorks)
				return onlineOutcome{status: replay.status, body: replay.body}
			}
			m.mu.Unlock()
			s.dispatchCloseWorks(sweepWorks)
			return onlineOutcome{err: conflictError("presence_expired", "the original presence is no longer live")}
		}
		m.mu.Unlock()
		s.dispatchCloseWorks(sweepWorks)

		var callbackWorks []closeWork
		reply, receiptErr := m.withReceipt(p, http.MethodPost, "/v1/presences", key, rawBody, func() (onlineReply, error) {
			m.mu.Lock()
			callbackWorks = m.sweepLocked(m.now())
			if _, occupied := m.byAccount[p.accountID]; occupied {
				m.mu.Unlock()
				return onlineReply{}, conflictError("account_online", "account already has a live presence")
			}
			if len(m.byPresence) >= maxLivePresences {
				m.mu.Unlock()
				return onlineReply{}, newAPIError(http.StatusServiceUnavailable, "online_full", "online capacity reached", true)
			}
			m.mu.Unlock()
			if ensureErr := s.ensureOnlinePlaythrough(r.Context(), p, *req.PlaythroughID, tradeSeq); ensureErr != nil {
				return onlineReply{}, ensureErr
			}
			// Capture the server-owned report reference once, on
			// admission outside the manager mutex; client-supplied
			// profiles cannot set it (strict decoding rejects the
			// unknown member).
			moderation, modErr := loadModerationState(r.Context(), s.db, p.accountID)
			if modErr != nil {
				return onlineReply{}, modErr
			}
			if moderation.banned() {
				return onlineReply{}, invalidCredentialsError()
			}
			m.mu.Lock()
			if _, occupied := m.byAccount[p.accountID]; occupied {
				m.mu.Unlock()
				return onlineReply{}, conflictError("account_online", "account already has a live presence")
			}
			now := m.now()
			pres := &presence{
				id:            uuid.New().String(),
				accountID:     p.accountID,
				deviceID:      p.deviceID,
				playthroughID: *req.PlaythroughID,
				facility:      *req.Facility,
				profile:       *req.Profile,
				reportRef:     moderation.reportRef,
				advertisement: cloneAdvertisement(*req.Advertisement),
				leaseDeadline: now.Add(presenceLease),
				notify:        make(chan struct{}),
			}
			if pres.facility == "union_room" {
				m.allocatePlazaLocked(pres)
			}
			m.byPresence[pres.id] = pres
			if m.byFacility == nil {
				m.byFacility = map[string]map[string]*presence{}
			}
			bucket, ok := m.byFacility[pres.facility]
			if !ok {
				bucket = map[string]*presence{}
				m.byFacility[pres.facility] = bucket
			}
			bucket[pres.id] = pres
			m.byAccount[p.accountID] = pres.id
			m.invalidateFacilityLocked(pres.facility, pres.id)
			var plazaID *string
			if pres.plazaID != "" {
				plazaID = strPtr(pres.plazaID)
			}
			m.mu.Unlock()
			body, encErr := encodeOnline(joinResponseWire{
				PresenceID: pres.id,
				BootID:     s.bootID,
				Facility:   pres.facility,
				PlazaID:    plazaID,
			})
			if encErr != nil {
				return onlineReply{}, encErr
			}
			return onlineReply{status: http.StatusCreated, body: body}, nil
		})
		s.dispatchCloseWorks(callbackWorks)
		if receiptErr != nil {
			return onlineOutcome{err: receiptErr}
		}
		return onlineOutcome{status: reply.status, body: reply.body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

func (s *Server) getOwnPresence(w http.ResponseWriter, r *http.Request) {
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, false)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		m := s.online
		m.mu.Lock()
		works := m.sweepLocked(m.now())
		var binding *ownBindingWire
		accountOnline := false
		if pid, ok := m.byAccount[p.accountID]; ok {
			if pres, live := m.byPresence[pid]; live && pres.deviceID == p.deviceID && !pres.closing {
				m.touchLocked(pres, m.now())
				binding = ownBindingLocked(pres)
			} else {
				accountOnline = true
			}
		}
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		body, encErr := encodeOnline(ownPresenceWire{
			BootID:        s.bootID,
			Presence:      binding,
			AccountOnline: accountOnline,
		})
		if encErr != nil {
			return onlineOutcome{err: encErr}
		}
		return onlineOutcome{status: http.StatusOK, body: body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

func (s *Server) getPresenceSnapshot(w http.ResponseWriter, r *http.Request, presenceID string) {
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, false)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		m := s.online
		m.mu.Lock()
		works := m.sweepLocked(m.now())
		pres := m.boundPresenceLocked(p, presenceID)
		if pres == nil {
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineOutcome{err: notFoundError()}
		}
		m.touchLocked(pres, m.now())
		if pres.lastSeq > pres.deliveredThrough {
			pres.deliveredThrough = pres.lastSeq
		}
		snapshot := ownSnapshotWire{
			Presence:     m.participantViewLocked(pres, pres, nil),
			OwnBinding:   ownBindingLocked(pres),
			BootID:       s.bootID,
			LastEventSeq: strconv.FormatInt(pres.lastSeq, 10),
		}
		if pres.groupID != "" {
			snapshot.GroupID = strPtr(pres.groupID)
		}
		if pres.sessionID != "" {
			snapshot.SessionID = strPtr(pres.sessionID)
		}
		snapshot.PlaythroughID = strPtr(pres.playthroughID)
		m.mu.Unlock()
		s.dispatchCloseWorks(works)
		body, encErr := encodeOnline(snapshot)
		if encErr != nil {
			return onlineOutcome{err: encErr}
		}
		return onlineOutcome{status: http.StatusOK, body: body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

type putAdvertisementWire struct {
	Advertisement *advertisement `json:"advertisement"`
}

type putAdvertisementResponseWire struct {
	PresenceID    string  `json:"presence_id"`
	GroupRevision *string `json:"group_revision"`
}

func (s *Server) putAdvertisement(w http.ResponseWriter, r *http.Request, presenceID string) {
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req putAdvertisementWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Advertisement == nil {
		s.writeError(w, r, invalidRequest("advertisement is required"))
		return
	}
	if err := validateAdvertisement(*req.Advertisement); err != nil {
		s.writeError(w, r, err)
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		key, keyErr := onlineKey(r)
		if keyErr != nil {
			return onlineOutcome{err: keyErr}
		}
		m := s.online
		var callbackWorks []closeWork
		reply, receiptErr := m.withReceipt(p, http.MethodPut, r.URL.Path, key, rawBody, func() (onlineReply, error) {
			m.mu.Lock()
			callbackWorks = m.sweepLocked(m.now())
			pres := m.boundPresenceLocked(p, presenceID)
			if pres == nil {
				m.mu.Unlock()
				return onlineReply{}, notFoundError()
			}
			if pres.sessionID != "" {
				m.mu.Unlock()
				return onlineReply{}, conflictError("presence_busy", "presence is in an activity session")
			}
			m.touchLocked(pres, m.now())
			pres.advertisement = cloneAdvertisement(*req.Advertisement)
			var groupRevision *string
			if pres.groupID != "" {
				if grp, ok := m.groups[pres.groupID]; ok {
					grp.revision++
					m.rebuildCandidateLocked(grp)
					m.groupChangedLocked(grp)
					revision := strconv.FormatInt(grp.revision, 10)
					groupRevision = &revision
				}
			}
			m.invalidateFacilityLocked(pres.facility, pres.id)
			m.mu.Unlock()
			body, encErr := encodeOnline(putAdvertisementResponseWire{
				PresenceID:    pres.id,
				GroupRevision: groupRevision,
			})
			if encErr != nil {
				return onlineReply{}, encErr
			}
			return onlineReply{status: http.StatusOK, body: body}, nil
		})
		s.dispatchCloseWorks(callbackWorks)
		if receiptErr != nil {
			return onlineOutcome{err: receiptErr}
		}
		return onlineOutcome{status: reply.status, body: reply.body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

func (s *Server) deletePresence(w http.ResponseWriter, r *http.Request, presenceID string) {
	if r.ContentLength > 0 {
		s.writeError(w, r, invalidRequest("DELETE requests must not carry a body"))
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		key, keyErr := onlineKey(r)
		if keyErr != nil {
			return onlineOutcome{err: keyErr}
		}
		m := s.online
		rawBody := []byte{}
		reply, receiptErr := m.withReceipt(p, http.MethodDelete, r.URL.Path, key, rawBody, func() (onlineReply, error) {
			m.mu.Lock()
			works := m.sweepLocked(m.now())
			pres, ok := m.byPresence[presenceID]
			if !ok {
				if closedPres, retained := m.closedPresences[presenceID]; retained &&
					closedPres.accountID == p.accountID && closedPres.deviceID == p.deviceID {
					m.mu.Unlock()
					s.dispatchCloseWorks(works)
					return onlineReply{status: http.StatusNoContent, body: []byte{}}, nil
				}
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, notFoundError()
			}
			if pres.accountID != p.accountID || pres.deviceID != p.deviceID {
				m.mu.Unlock()
				s.dispatchCloseWorks(works)
				return onlineReply{}, notFoundError()
			}
			if !pres.closing {
				pres.closing = true
				pres.closeReason = "user_leave"
				works = append(works, m.detachPresenceLocked(pres, m.now(), "user_leave")...)
				if pres.sessionID == "" {
					m.removePresenceLocked(pres, m.now())
				}
			}
			m.invalidateFacilityLocked(pres.facility, pres.id)
			m.mu.Unlock()
			s.dispatchCloseWorks(works)
			return onlineReply{status: http.StatusNoContent, body: []byte{}}, nil
		})
		if receiptErr != nil {
			return onlineOutcome{err: receiptErr}
		}
		return onlineOutcome{status: reply.status, body: reply.body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}
