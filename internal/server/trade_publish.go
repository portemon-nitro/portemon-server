package server

import (
	"context"
	"encoding/hex"
	"log/slog"
	"strconv"
	"time"
)

// settlementDeadlineFor derives the settlement deadline from the
// recorded terminal decision: five minutes from the decision,
// never extended by retries, heartbeats, or repair passes.
func (s *Server) settlementDeadlineFor(t tradeRow) time.Time {
	if t.terminalAt != nil {
		return time.Unix(*t.terminalAt, 0).Add(tradeSettlementLifetime)
	}
	return s.now().Add(tradeSettlementLifetime)
}

// tradeSubmittedMatches reports whether both submitted snapshots
// name the same accounts, devices, playthroughs, and party
// revisions the durable row froze, seat for seat.
func tradeSubmittedMatches(members [2]seatBinding, submitted [2]*partySnapshot, participants [2]tradeParticipantRow) bool {
	if submitted[0] == nil || submitted[1] == nil {
		return false
	}
	for seat, participant := range participants {
		if members[seat].AccountID != participant.accountID || members[seat].DeviceID != participant.deviceID ||
			members[seat].PlaythroughID != participant.playthroughID ||
			submitted[seat].revision != participant.partyRevision {
			return false
		}
	}
	return true
}

// tradeBindingMatches reports whether the reservation's frozen
// seat binding and the live members both name the same accounts,
// devices, and playthroughs the durable row froze, seat for seat.
func tradeBindingMatches(members [2]seatBinding, boundMembers []seatBinding, participants [2]tradeParticipantRow) bool {
	if len(boundMembers) != 2 {
		return false
	}
	for seat, participant := range participants {
		bound := boundMembers[seat]
		if bound.AccountID != participant.accountID || bound.DeviceID != participant.deviceID ||
			bound.PlaythroughID != participant.playthroughID ||
			members[seat].AccountID != participant.accountID || members[seat].DeviceID != participant.deviceID ||
			members[seat].PlaythroughID != participant.playthroughID {
			return false
		}
	}
	return true
}

// reconcileTradeProjection is the single idempotent transition
// from a durable trade row to the live browse projection. It is
// used by create, offer, confirmation, abort, expiry, retries,
// and maintenance repair: a terminal row marks the round
// settling once with the stable recorded-decision deadline, a
// live row (re)acquires its exact active binding, and a row that
// no longer matches the browse (settled and refreshed, or
// superseded) is left alone. It reports whether the projection
// changed, so callers can notify participants exactly once when
// a decision first becomes visible live. The caller holds
// identityMu and no browse lock.
func (s *Server) reconcileTradeProjection(t tradeRow) bool {
	browse, ok := s.browseForSession(t.sessionID)
	if !ok {
		return false
	}
	if t.effectiveState(s.meta.RecoveryEpoch) == "indeterminate" {
		return false
	}
	browse.mu.Lock()
	if browse.activeTradeID != nil {
		if *browse.activeTradeID != t.id {
			browse.mu.Unlock()
			return false
		}
		changed := false
		if tradeIsTerminal(t.state) && !browse.roundTerminal {
			browse.roundTerminal = true
			browse.terminalState = t.state
			browse.settleDeadline = s.settlementDeadlineFor(t)
			changed = true
		}
		browse.mu.Unlock()
		return changed
	}
	// No active binding yet: evaluate exact-restore candidates
	// under the browse lock, then act on copies outside it.
	members := browse.members
	submittedMatches := tradeSubmittedMatches(members, browse.submitted, t.participants)
	reservation := cloneReservation(browse.reservation)
	browse.mu.Unlock()
	if reservation == nil || reservation.OperationID != t.id {
		if found, foundOK := s.sessionReservationFor(t.sessionID, t.id); foundOK {
			reservation = found
		}
	}
	if reservation == nil || reservation.OperationID != t.id {
		return false
	}
	if !submittedMatches {
		// Fall back to the reservation's frozen seat binding: it
		// must name the same accounts/devices/playthroughs the
		// durable row froze, seat for seat.
		if len(reservation.Binding.Members) != 2 {
			return false
		}
		if !tradeBindingMatches(members, reservation.Binding.Members, t.participants) {
			return false
		}
	}
	browse.mu.Lock()
	defer browse.mu.Unlock()
	if browse.activeTradeID != nil {
		return false
	}
	id := t.id
	browse.activeTradeID = &id
	browse.reservation = cloneReservation(reservation)
	browse.resetTradeNotificationsLocked()
	if tradeIsTerminal(t.state) {
		browse.roundTerminal = true
		browse.terminalState = t.state
		browse.settleDeadline = s.settlementDeadlineFor(t)
	} else {
		browse.roundTerminal = false
		browse.terminalState = ""
		browse.settleDeadline = time.Time{}
	}
	return true
}

// projectAndNotifyTrade is the single owner that reconciles one
// durable row into the live browse projection and publishes
// whatever the peer has not yet successfully been announced:
// a recovered live round emits trade_created (the peer cannot
// query an undisclosed trade ID), a newly terminal decision
// emits trade_decided once, and a matching nonterminal round
// emits trade_offer_changed / trade_confirmed whenever the
// durable revision or first confirmation is newer than the last
// successfully published state — whether the caller is the
// successful mutation, an exact replay, or maintenance repair
// after the caller recovered via the outcome GET. Terminal
// rows publish only the decision, never intermediate offer or
// confirmation history. The caller holds identityMu.
func (s *Server) projectAndNotifyTrade(t tradeRow) {
	browse, ok := s.browseForSession(t.sessionID)
	if !ok {
		return
	}
	if t.effectiveState(s.meta.RecoveryEpoch) == "indeterminate" {
		return
	}
	changed := s.reconcileTradeProjection(t)
	browse.mu.Lock()
	bound := browse.activeTradeID != nil && *browse.activeTradeID == t.id
	browse.mu.Unlock()
	if !bound {
		return
	}
	if tradeIsTerminal(t.state) {
		if changed {
			s.publishTradeDecided(browse, t)
		}
		return
	}
	if changed {
		s.publishTradeCreated(browse, t)
	}
	s.publishTradeOfferChanged(browse, t)
	for _, participant := range t.participants {
		if participant.confirmed {
			s.publishTradeConfirmed(browse, t, participant.seat)
			break
		}
	}
}

func (s *Server) publishTradeCreated(browse *tradeBrowse, t tradeRow) {
	if browse == nil {
		return
	}
	payload, err := encodeOnline(struct {
		SessionID string `json:"session_id"`
		TradeID   string `json:"trade_id"`
		Revision  string `json:"revision"`
	}{SessionID: t.sessionID, TradeID: t.id, Revision: strconv.FormatInt(t.revision, 10)})
	if err != nil {
		return
	}
	s.publishTradeEvent(browse, nil, "trade_created", payload)
}

// manifestSHAText is the hex manifest digest as a newly allocated
// string, or nil when the row carries no manifest digest yet.
func manifestSHAText(t tradeRow) *string {
	if t.manifestSHA == nil {
		return nil
	}
	text := hex.EncodeToString(t.manifestSHA)
	return &text
}

// publishTradeOnce publishes payload when guard allows it and
// runs mark only after a successful publish. The caller holds
// identityMu (which serializes the guard against the publish),
// and neither guard nor mark is ever invoked under browse.mu
// during publication: each takes browse.mu itself, and the
// payload is published with no browse lock held.
func (s *Server) publishTradeOnce(browse *tradeBrowse, guard func() bool, mark func(), eventType string, payload []byte) {
	if browse == nil || guard == nil || !guard() {
		return
	}
	if s.publishTradeEvent(browse, nil, eventType, payload) && mark != nil {
		mark()
	}
}

// publishTradeOfferChanged emits trade_offer_changed for the
// durable revision unless this round already published it. The
// caller holds identityMu, which serializes the check against
// the publish, so an exact-replay retry after a lost first
// publication repairs the peer's stream exactly once and
// repeated retries stay silent.
func (s *Server) publishTradeOfferChanged(browse *tradeBrowse, t tradeRow) {
	if browse == nil || t.revision == 0 {
		return
	}
	payload, err := encodeOnline(struct {
		SessionID      string  `json:"session_id"`
		TradeID        string  `json:"trade_id"`
		Revision       string  `json:"revision"`
		State          string  `json:"state"`
		ManifestSHA256 *string `json:"manifest_sha256"`
	}{
		SessionID: t.sessionID, TradeID: t.id,
		Revision: strconv.FormatInt(t.revision, 10), State: t.state, ManifestSHA256: manifestSHAText(t),
	})
	if err != nil {
		return
	}
	s.publishTradeOnce(browse, func() bool {
		browse.mu.Lock()
		defer browse.mu.Unlock()
		return browse.activeTradeID != nil && *browse.activeTradeID == t.id && browse.offerNotifiedRevision < t.revision
	}, func() {
		browse.mu.Lock()
		defer browse.mu.Unlock()
		if browse.offerNotifiedRevision < t.revision {
			browse.offerNotifiedRevision = t.revision
		}
	}, "trade_offer_changed", payload)
}

// publishTradeConfirmed emits trade_confirmed for the first
// confirmation by seat unless this round already published it;
// an exact confirm retry therefore repairs a lost first
// publication exactly once. The caller holds identityMu.
func (s *Server) publishTradeConfirmed(browse *tradeBrowse, t tradeRow, seat int) {
	if browse == nil {
		return
	}
	payload, err := encodeOnline(struct {
		SessionID string `json:"session_id"`
		TradeID   string `json:"trade_id"`
		Revision  string `json:"revision"`
		Seat      int    `json:"seat"`
	}{
		SessionID: t.sessionID, TradeID: t.id,
		Revision: strconv.FormatInt(t.revision, 10), Seat: seat,
	})
	if err != nil {
		return
	}
	s.publishTradeOnce(browse, func() bool {
		browse.mu.Lock()
		defer browse.mu.Unlock()
		return browse.activeTradeID != nil && *browse.activeTradeID == t.id &&
			!(browse.confirmNotified && browse.confirmNotifiedSeat == seat)
	}, func() {
		browse.mu.Lock()
		defer browse.mu.Unlock()
		browse.confirmNotified = true
		browse.confirmNotifiedSeat = seat
	}, "trade_confirmed", payload)
}

// detachedTradeReservations copies the exact trade-operation
// reservations currently held by live sessions. This is the
// session manager's existing reservation authority, enumerated
// for maintenance recovery; no separate index is maintained.
func (s *Server) detachedTradeReservations() []*sessionReservation {
	m := s.online
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*sessionReservation
	for _, sess := range m.sessions {
		if sess.contract.Kind == "trade" && sess.reservation != nil {
			out = append(out, cloneReservation(sess.reservation))
		}
	}
	return out
}

// reconcileTradeByID loads one trade under a bounded cleanup
// context (never a possibly-canceled request context) and
// reconciles its projection.
func (s *Server) reconcileTradeByID(tradeID string) error {
	ctx, cancel := s.cleanupContext()
	defer cancel()
	t, err := s.loadTrade(ctx, tradeID)
	if err != nil {
		return err
	}
	s.projectAndNotifyTrade(t)
	return nil
}

// reloadAndPublishTrade reloads one committed trade under a
// bounded cleanup context (never the possibly-canceled ctx,
// which only supplies the request ID for an encode-failure log),
// reconciles by ID and reports the outcome unknown when that
// reload fails, then projects/notifies and encodes the summary.
// The caller holds identityMu.
func (s *Server) reloadAndPublishTrade(ctx context.Context, tradeID, accountID string) (tradeRow, []byte, *apiError) {
	cleanupCtx, cleanupCancel := s.cleanupContext()
	updated, loadErr := s.loadTrade(cleanupCtx, tradeID)
	cleanupCancel()
	if loadErr != nil {
		_ = s.reconcileTradeByID(tradeID)
		return tradeRow{}, nil, tradeOutcomeUnknownError(tradeID)
	}
	s.projectAndNotifyTrade(updated)
	body, encErr := s.tradeSummaryBody(updated, accountID)
	if encErr != nil {
		s.log.Error("online request failed", slog.String("request_id", tradeRequestID(ctx)), slog.String("error", encErr.Error()))
		return updated, nil, unavailableError()
	}
	return updated, body, nil
}

func (s *Server) sessionReservationFor(sessionID, operationID string) (*sessionReservation, bool) {
	m := s.online
	if m == nil {
		return nil, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.sessions[sessionID]
	if !ok || sess.reservation == nil || sess.reservation.OperationID != operationID {
		return nil, false
	}
	return cloneReservation(sess.reservation), true
}

func (s *Server) publishTradeEvent(browse *tradeBrowse, reservation *sessionReservation, eventType string, payload []byte) bool {
	if browse == nil {
		return false
	}
	var resPtr *sessionReservation
	if reservation != nil {
		copied := cloneReservation(reservation)
		resPtr = copied
	} else if browse != nil {
		browse.mu.Lock()
		resPtr = cloneReservation(browse.reservation)
		browse.mu.Unlock()
	}
	binding := browse.binding
	if err := s.publishSessionEvent(binding, resPtr, eventType, payload); err != nil {
		s.log.Debug("trade event publish skipped", slog.String("error", err.Error()))
		return false
	}
	return true
}

type tradeDecidedPayload struct {
	SessionID      string  `json:"session_id"`
	TradeID        string  `json:"trade_id"`
	State          string  `json:"state"`
	Revision       string  `json:"revision"`
	ManifestSHA256 *string `json:"manifest_sha256"`
	TerminalReason string  `json:"terminal_reason"`
}

func (s *Server) publishTradeDecided(browse *tradeBrowse, t tradeRow) {
	if browse == nil {
		return
	}
	manifestSHA := manifestSHAText(t)
	reason := ""
	if t.terminalReason != nil {
		reason = *t.terminalReason
	}
	payload, err := encodeOnline(tradeDecidedPayload{
		SessionID: t.sessionID, TradeID: t.id, State: t.state,
		Revision: strconv.FormatInt(t.revision, 10), ManifestSHA256: manifestSHA, TerminalReason: reason,
	})
	if err != nil {
		return
	}
	s.publishTradeEvent(browse, nil, "trade_decided", payload)
}
