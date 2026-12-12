package server

import (
	"encoding/json/v2"
	"net/http"
	"strconv"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

// presenceProfile is the public trainer presentation attached to a
// live presence. It carries no ownership identifier.
type presenceProfile struct {
	GameID      string `json:"game_id"`
	TrainerName string `json:"trainer_name"`
	AvatarID    string `json:"avatar_id"`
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
