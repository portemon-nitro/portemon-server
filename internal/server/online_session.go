package server

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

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
