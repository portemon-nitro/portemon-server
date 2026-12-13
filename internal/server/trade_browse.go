package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/store"
)

// Ephemeral both-party browsing for one live trade session. Party
// snapshots are memory-only: the durable round copies exactly one
// selected record per seat into SQLite, and browsing state is
// discarded on settlement or session close. No manager or database
// call is ever made while a browse mutex is held.

// tradePartyRecord pairs one record's opaque bytes with the
// content capabilities the record requires. The pair travels
// together through clone, comparison, and selection so a
// requirement change is a snapshot change even when the bytes
// are identical.
type tradePartyRecord struct {
	blob                 []byte
	requiredCapabilities []string
}

type partySnapshot struct {
	revision     int64
	schema       string
	records      []tradePartyRecord
	tradeSeq     int64
	localSaveSHA [32]byte
}

func cloneSnapshot(p *partySnapshot) *partySnapshot {
	if p == nil {
		return nil
	}
	out := &partySnapshot{
		revision:     p.revision,
		schema:       p.schema,
		tradeSeq:     p.tradeSeq,
		localSaveSHA: p.localSaveSHA,
	}
	out.records = make([]tradePartyRecord, len(p.records))
	for i, record := range p.records {
		out.records[i] = tradePartyRecord{
			blob:                 append([]byte(nil), record.blob...),
			requiredCapabilities: append([]string{}, record.requiredCapabilities...),
		}
	}
	return out
}

// sameContent compares payload identity ignoring the assigned
// revision, which is what exact-replay detection needs.
func (p *partySnapshot) sameContent(other *partySnapshot) bool {
	if p == nil || other == nil {
		return false
	}
	if p.schema != other.schema || p.tradeSeq != other.tradeSeq || p.localSaveSHA != other.localSaveSHA {
		return false
	}
	if len(p.records) != len(other.records) {
		return false
	}
	for i := range p.records {
		if !bytes.Equal(p.records[i].blob, other.records[i].blob) {
			return false
		}
		if !slices.Equal(p.records[i].requiredCapabilities, other.records[i].requiredCapabilities) {
			return false
		}
	}
	return true
}

type tradeCursorState struct {
	side          int
	slot          *int
	partyRevision int64
}

// tradeBrowse is the private per-session browse record. member
// bindings are the exact frozen seat bindings captured at first
// use; all exported views are detached copies. Party-ack retry
// retention lives in the shared receipt owner (withReceipt),
// not here.
type tradeBrowse struct {
	mu             sync.Mutex
	sessionID      string
	contract       sessionContract
	members        [2]seatBinding
	binding        sessionBinding
	submitted      [2]*partySnapshot
	staged         [2]*partySnapshot
	nextRevision   [2]int64
	cursors        [2]*tradeCursorState
	activeTradeID  *string
	reservation    *sessionReservation
	roundTerminal  bool
	terminalState  string
	settleDeadline time.Time
	// Last trade_offer_changed revision and first-confirmation
	// seat published for the active round, so a lost postcommit
	// publication is repaired exactly once by the single
	// project-and-publish owner (mutation, exact retry, or
	// maintenance after an outcome GET) instead of re-notifying
	// on every pass. Reset whenever a round is (re)bound.
	offerNotifiedRevision int64
	confirmNotified       bool
	confirmNotifiedSeat   int
}

// resetTradeNotificationsLocked clears the per-round
// publication markers. The caller holds b.mu.
func (b *tradeBrowse) resetTradeNotificationsLocked() {
	b.offerNotifiedRevision = 0
	b.confirmNotified = false
	b.confirmNotifiedSeat = 0
}

func (b *tradeBrowse) phaseLocked() string {
	if b.activeTradeID != nil {
		if b.roundTerminal {
			return "settling"
		}
		return "offering"
	}
	if b.submitted[0] != nil && b.submitted[1] != nil {
		return "selecting"
	}
	return "party_setup"
}

// frozenSnapshots copies both visible snapshots for round creation.
func (b *tradeBrowse) frozenSnapshots() ([2]*partySnapshot, *string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out [2]*partySnapshot
	if b.submitted[0] == nil || b.submitted[1] == nil {
		return out, nil, conflictError("parties_pending", "both parties must be submitted before a round starts")
	}
	out[0] = cloneSnapshot(b.submitted[0])
	out[1] = cloneSnapshot(b.submitted[1])
	var active *string
	if b.activeTradeID != nil {
		v := *b.activeTradeID
		active = &v
	}
	return out, active, nil
}

func (b *tradeBrowse) visibleSnapshotCopy(seat int) (*partySnapshot, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if seat < 0 || seat > 1 || b.submitted[seat] == nil {
		return nil, conflictError("parties_pending", "party snapshot is not visible")
	}
	return cloneSnapshot(b.submitted[seat]), nil
}

func (s *Server) browseForSession(sessionID string) (*tradeBrowse, bool) {
	s.tradeMu.Lock()
	defer s.tradeMu.Unlock()
	browse, ok := s.tradeBrowses[sessionID]
	return browse, ok
}

func (s *Server) getOrCreateBrowse(sessionID string, binding sessionBinding) (*tradeBrowse, error) {
	s.tradeMu.Lock()
	defer s.tradeMu.Unlock()
	if s.tradeBrowses == nil {
		s.tradeBrowses = map[string]*tradeBrowse{}
	}
	if existing, ok := s.tradeBrowses[sessionID]; ok {
		if !contractsEqual(existing.contract, binding.Contract) ||
			existing.members[0].PresenceID != binding.Members[0].PresenceID ||
			existing.members[1].PresenceID != binding.Members[1].PresenceID {
			return nil, conflictError("contract_conflict", "browse state belongs to a different frozen contract")
		}
		return existing, nil
	}
	if len(s.tradeBrowses) >= maxSessions {
		return nil, newAPIError(http.StatusServiceUnavailable, "online_full", "browse capacity reached", true)
	}
	browse := &tradeBrowse{
		sessionID:    sessionID,
		contract:     cloneContract(binding.Contract),
		nextRevision: [2]int64{1, 1},
	}
	copy(browse.members[:], binding.Members)
	publishBinding := cloneBinding(binding)
	publishBinding.CallerSeat = 0
	browse.binding = publishBinding
	s.tradeBrowses[sessionID] = browse
	return browse, nil
}

func (s *Server) deleteBrowse(sessionID string) {
	s.tradeMu.Lock()
	defer s.tradeMu.Unlock()
	delete(s.tradeBrowses, sessionID)
}

// wrongDeviceForSession peeks at the retained session to tell a
// bound account on the wrong device (403) from a non-member (404).
func (s *Server) wrongDeviceForSession(p principal, sessionID string) bool {
	m := s.online
	m.mu.Lock()
	defer m.mu.Unlock()
	sess, ok := m.sessions[sessionID]
	if !ok {
		return false
	}
	for _, member := range sess.bindings {
		if member.AccountID == p.accountID && member.DeviceID != p.deviceID {
			return true
		}
	}
	return false
}

// liveTradeBinding resolves the caller's exact seat in a live trade
// session, mapping a same-account wrong device to 403.
func (s *Server) liveTradeBinding(p principal, sessionID string) (sessionBinding, *apiError) {
	binding, err := s.sessionForMember(p, sessionID)
	if err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusForbidden {
			return sessionBinding{}, apiErr
		}
		if s.wrongDeviceForSession(p, sessionID) {
			return sessionBinding{}, wrongDeviceTradeError()
		}
		return sessionBinding{}, notFoundError()
	}
	if err := requireTradeContract(binding); err != nil {
		return sessionBinding{}, err
	}
	return binding, nil
}

func requireTradeContract(binding sessionBinding) *apiError {
	contract := binding.Contract
	if contract.Kind != "trade" || contract.Format != "trade" ||
		(contract.Facility != "union_room" && contract.Facility != "wifi_club") ||
		len(binding.Members) != 2 || len(contract.Participants) != 2 ||
		binding.Members[0].AccountID == binding.Members[1].AccountID {
		return conflictError("not_trade_session", "session is not a two-player trade session")
	}
	return nil
}

// --- browse state wire ---

type tradeCursorWire struct {
	Seat          int    `json:"seat"`
	Side          int    `json:"side"`
	Slot          *int   `json:"slot"`
	PartyRevision string `json:"party_revision"`
}

type tradeStateWire struct {
	SessionID        string             `json:"session_id"`
	Phase            string             `json:"phase"`
	VisibleRevisions []*string          `json:"visible_revisions"`
	SubmittedSeats   []int              `json:"submitted_seats"`
	StagedSeats      []int              `json:"staged_seats"`
	Cursors          []*tradeCursorWire `json:"cursors"`
	TradeID          *string            `json:"trade_id"`
}

func (s *Server) tradeBrowseState(w http.ResponseWriter, r *http.Request, sessionID string) {
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, false)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		binding, liveErr := s.liveTradeBinding(p, sessionID)
		if liveErr != nil {
			return onlineOutcome{err: liveErr}
		}
		browse, createErr := s.getOrCreateBrowse(sessionID, binding)
		if createErr != nil {
			return onlineOutcome{err: createErr}
		}
		browse.mu.Lock()
		view := tradeStateWire{
			SessionID:        sessionID,
			Phase:            browse.phaseLocked(),
			VisibleRevisions: []*string{nil, nil},
			SubmittedSeats:   []int{},
			StagedSeats:      []int{},
			Cursors:          []*tradeCursorWire{nil, nil},
		}
		bothVisible := browse.submitted[0] != nil && browse.submitted[1] != nil
		for seat := range [2]int{0, 1} {
			if browse.submitted[seat] != nil {
				view.SubmittedSeats = append(view.SubmittedSeats, seat)
				if bothVisible {
					view.VisibleRevisions[seat] = decimalStringPtr(browse.submitted[seat].revision)
				}
			}
			if browse.staged[seat] != nil {
				view.StagedSeats = append(view.StagedSeats, seat)
			}
			if browse.cursors[seat] != nil {
				cursor := browse.cursors[seat]
				var slot *int
				if cursor.slot != nil {
					v := *cursor.slot
					slot = &v
				}
				view.Cursors[seat] = &tradeCursorWire{
					Seat: seat, Side: cursor.side, Slot: slot,
					PartyRevision: strconv.FormatInt(cursor.partyRevision, 10),
				}
			}
		}
		if browse.activeTradeID != nil {
			v := *browse.activeTradeID
			view.TradeID = &v
		}
		browse.mu.Unlock()
		body, encErr := encodeOnline(view)
		if encErr != nil {
			return onlineOutcome{err: encErr}
		}
		return onlineOutcome{status: http.StatusOK, body: body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

// --- party read ---

type tradePartyCheckpointWire struct {
	PlaythroughID   string `json:"playthrough_id"`
	TradeSeq        string `json:"trade_seq"`
	LocalSaveSHA256 string `json:"local_save_sha256"`
}

type tradePartyWire struct {
	Seat          int                       `json:"seat"`
	PartyRevision string                    `json:"party_revision"`
	MonSchema     string                    `json:"mon_schema"`
	Party         []tradeRecordSlotWire     `json:"party"`
	OwnCheckpoint *tradePartyCheckpointWire `json:"own_checkpoint"`
}

func (s *Server) readTradeParty(w http.ResponseWriter, r *http.Request, sessionID, seatText string) {
	seat, err := strconv.Atoi(seatText)
	if err != nil || (seat != 0 && seat != 1) {
		s.writeError(w, r, invalidRequest("seat must be 0 or 1"))
		return
	}
	// Party reads return full record bytes: share the bounded
	// download admission with the other large responses.
	// Authenticate before taking a slot (no rate debit here;
	// gateCheck revalidates under the identity gate below), so
	// unauthenticated requests cannot monopolize admission while
	// blocked behind the gate.
	if _, ok := s.requireAuth(w, r); !ok {
		return
	}
	if !s.acquireDownloadSlot(w, r) {
		return
	}
	defer s.releaseDownloadSlot()
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, false)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		binding, liveErr := s.liveTradeBinding(p, sessionID)
		if liveErr != nil {
			return onlineOutcome{err: liveErr}
		}
		browse, ok := s.browseForSession(sessionID)
		if !ok {
			return onlineOutcome{err: conflictError("parties_pending", "no party has been submitted")}
		}
		browse.mu.Lock()
		bothVisible := browse.submitted[0] != nil && browse.submitted[1] != nil
		snapshot := cloneSnapshot(browse.submitted[seat])
		browse.mu.Unlock()
		if !bothVisible || snapshot == nil {
			return onlineOutcome{err: conflictError("parties_pending", "both parties must be submitted before inspection")}
		}
		view := tradePartyWire{
			Seat:          seat,
			PartyRevision: strconv.FormatInt(snapshot.revision, 10),
			MonSchema:     snapshot.schema,
			Party:         []tradeRecordSlotWire{},
		}
		for i, record := range snapshot.records {
			sum := sha256.Sum256(record.blob)
			view.Party = append(view.Party, tradeRecordSlotWire{
				Slot:                 i,
				MonBase64:            base64.StdEncoding.EncodeToString(record.blob),
				SHA256:               hex.EncodeToString(sum[:]),
				RequiredCapabilities: append([]string{}, record.requiredCapabilities...),
			})
		}
		if binding.CallerSeat == seat {
			view.OwnCheckpoint = &tradePartyCheckpointWire{
				PlaythroughID:   binding.Members[seat].PlaythroughID,
				TradeSeq:        strconv.FormatInt(snapshot.tradeSeq, 10),
				LocalSaveSHA256: hex.EncodeToString(snapshot.localSaveSHA[:]),
			}
		}
		body, encErr := encodeOnline(view)
		if encErr != nil {
			return onlineOutcome{err: encErr}
		}
		return onlineOutcome{status: http.StatusOK, body: body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

// --- party submission ---

// nullableString records whether a JSON member was present, so a
// required-but-nullable field can be told apart from a missing one.
type nullableString struct {
	present bool
	value   *string
}

func (n *nullableString) UnmarshalJSON(data []byte) error {
	n.present = true
	if string(data) == "null" {
		n.value = nil
		return nil
	}
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	n.value = &text
	return nil
}

// nullableInt is the integer form of nullableString.
type nullableInt struct {
	present bool
	value   *int
}

func (n *nullableInt) UnmarshalJSON(data []byte) error {
	n.present = true
	if string(data) == "null" {
		n.value = nil
		return nil
	}
	var num int
	if err := json.Unmarshal(data, &num); err != nil {
		return err
	}
	n.value = &num
	return nil
}

type tradePartySlotIn struct {
	Slot                 *int     `json:"slot"`
	MonBase64            *string  `json:"mon_base64"`
	SHA256               *string  `json:"sha256"`
	RequiredCapabilities []string `json:"required_capabilities"`
}

type tradePartyRequestWire struct {
	ExpectedPartyRevision *string            `json:"expected_party_revision"`
	SettledTradeID        nullableString     `json:"settled_trade_id"`
	TradeSeq              *string            `json:"trade_seq"`
	LocalSaveSHA256       *string            `json:"local_save_sha256"`
	MonSchema             *string            `json:"mon_schema"`
	Party                 []tradePartySlotIn `json:"party"`
}

type parsedTradeParty struct {
	expectedRevision int64
	settledTradeID   *string
	tradeSeq         int64
	localSaveSHA     [32]byte
	schema           string
	records          []tradePartyRecord
}

// validateTradePartyRequest performs the pre-gate envelope checks:
// decimal strings, record count/size, canonical base64, and digest
// binding. It has no state access, which is what the fuzz target
// exercises.
func validateTradePartyRequest(req tradePartyRequestWire) (parsedTradeParty, error) {
	var out parsedTradeParty
	if req.ExpectedPartyRevision == nil || !req.SettledTradeID.present || req.TradeSeq == nil ||
		req.LocalSaveSHA256 == nil || req.MonSchema == nil || req.Party == nil {
		return out, invalidRequest("expected_party_revision, settled_trade_id, trade_seq, local_save_sha256, mon_schema, and party are required")
	}
	expected, ok := parseDecimalString(*req.ExpectedPartyRevision)
	if !ok {
		return out, invalidRequest("expected_party_revision must be a canonical decimal string")
	}
	tradeSeq, ok := parseDecimalString(*req.TradeSeq)
	if !ok {
		return out, invalidRequest("trade_seq must be a canonical decimal string")
	}
	if !validSHA256Hex(*req.LocalSaveSHA256) {
		return out, invalidRequest("local_save_sha256 must be lowercase hex")
	}
	if *req.MonSchema != tradeRecordSchema {
		return out, conflictError("record_schema_incompatible", "record schema is not supported for this trade")
	}
	if req.SettledTradeID.value != nil && !canonicalUUID(*req.SettledTradeID.value) {
		return out, invalidRequest("settled_trade_id must be a canonical UUID or null")
	}
	if len(req.Party) < 1 || len(req.Party) > 6 {
		return out, invalidRequest("party must contain between 1 and 6 records")
	}
	out.expectedRevision = expected
	out.tradeSeq = tradeSeq
	out.schema = *req.MonSchema
	if req.SettledTradeID.value != nil {
		v := *req.SettledTradeID.value
		out.settledTradeID = &v
	}
	digest, _ := hex.DecodeString(*req.LocalSaveSHA256)
	copy(out.localSaveSHA[:], digest)
	for i, slot := range req.Party {
		if slot.Slot == nil || slot.MonBase64 == nil || slot.SHA256 == nil {
			return parsedTradeParty{}, invalidRequest("each party slot requires slot, mon_base64, and sha256")
		}
		if *slot.Slot != i {
			return parsedTradeParty{}, invalidRequest("party slots must be contiguous ascending from 0")
		}
		record, decodeErr := base64.StdEncoding.DecodeString(*slot.MonBase64)
		if decodeErr != nil || base64.StdEncoding.EncodeToString(record) != *slot.MonBase64 {
			return parsedTradeParty{}, invalidRequest("mon_base64 must be canonical padded base64")
		}
		if len(record) > maxTradeRecordBytes {
			return parsedTradeParty{}, payloadTooLargeError()
		}
		if len(record) == 0 {
			return parsedTradeParty{}, invalidRequest("party records must not be empty")
		}
		if !validSHA256Hex(*slot.SHA256) {
			return parsedTradeParty{}, invalidRequest("slot sha256 must be lowercase hex")
		}
		sum := sha256.Sum256(record)
		if hex.EncodeToString(sum[:]) != *slot.SHA256 {
			return parsedTradeParty{}, invalidRequest("slot sha256 does not match the decoded record")
		}
		required, capsErr := validateCapabilitySet(slot.RequiredCapabilities, maxRecordCapabilities)
		if capsErr != nil {
			return parsedTradeParty{}, capsErr
		}
		out.records = append(out.records, tradePartyRecord{blob: record, requiredCapabilities: required})
	}
	return out, nil
}

type tradePartyAckWire struct {
	PartyRevision string `json:"party_revision"`
	Phase         string `json:"phase"`
}

// tradePartyPublishEvent marks the post-helper dispatch
// putTradeParty performs after a party helper returns, so the
// helpers never publish or settle while holding browse.mu:
// partiesReady publishes trade_parties_ready for a fresh
// submission that completed both parties, and settle runs
// settleTradeBrowse for a staged refresh and stamps the
// post-settle phase onto the ack before it is encoded.
type tradePartyPublishEvent struct {
	partiesReady bool
	settle       bool
}

func (s *Server) putTradeParty(w http.ResponseWriter, r *http.Request, sessionID string) {
	// Authenticate before acquiring a shared upload slot or
	// reading the body: unauthenticated slow senders must not
	// occupy admission. Identity is revalidated under the gate
	// before any mutation below.
	if _, ok := s.requireAuth(w, r); !ok {
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if !canonicalUUID(key) {
		s.writeError(w, r, invalidRequest("Idempotency-Key must be a canonical UUID"))
		return
	}
	select {
	case s.uploadSem <- struct{}{}:
		defer func() { <-s.uploadSem }()
	default:
		w.Header().Set("Retry-After", "5")
		s.writeError(w, r, newAPIError(http.StatusServiceUnavailable, "upload_busy", "too many uploads are in flight", true))
		return
	}
	rawBody, err := readRawBody(w, r, maxPartyBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req tradePartyRequestWire
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	parsed, parseErr := validateTradePartyRequest(req)
	if parseErr != nil {
		s.writeError(w, r, parseErr)
		return
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		binding, liveErr := s.liveTradeBinding(p, sessionID)
		if liveErr != nil {
			return onlineOutcome{err: liveErr}
		}
		seat := binding.CallerSeat
		browse, createErr := s.getOrCreateBrowse(sessionID, binding)
		if createErr != nil {
			return onlineOutcome{err: createErr}
		}
		// The party ack replays through the shared C05 receipt
		// owner (ten-minute boot-scoped retention, admission
		// reserved before any effect), verified against the
		// current bound session above. Before mutation, prove
		// the actual compact ack fits the receipt reservation:
		// encode the worst-case ack (longest revision text and
		// longest phase name) and compare with the bound.
		worstAck, encErr := encodeOnline(tradePartyAckWire{
			PartyRevision: "9223372036854775807", Phase: "party_setup",
		})
		if encErr != nil || len(worstAck) > maxReceiptBodyBytes {
			return onlineOutcome{err: unavailableError()}
		}
		reply, receiptErr := s.online.withReceipt(p, http.MethodPut, r.URL.Path, key, rawBody, func() (onlineReply, error) {
			member := binding.Members[seat]
			var ack tradePartyAckWire
			var event tradePartyPublishEvent
			var helperErr error
			if parsed.settledTradeID == nil {
				ack, event, helperErr = s.submitFreshParty(r.Context(), browse, seat, parsed, member, binding)
			} else {
				ack, event, helperErr = s.stageRefreshedParty(r.Context(), browse, seat, parsed, member, binding)
			}
			if helperErr != nil {
				return onlineReply{}, helperErr
			}
			if event.partiesReady {
				payload, _ := encodeOnline(struct {
					SessionID string   `json:"session_id"`
					Revisions []string `json:"revisions"`
				}{SessionID: sessionID, Revisions: submittedRevisionStrings(browse)})
				s.publishTradeEvent(browse, nil, "trade_parties_ready", payload)
			}
			if event.settle {
				if err := s.settleTradeBrowse(browse); err != nil {
					return onlineReply{}, err
				}
				browse.mu.Lock()
				ack.Phase = browse.phaseLocked()
				browse.mu.Unlock()
			}
			body, encErr := encodeOnline(ack)
			if encErr != nil {
				return onlineReply{}, encErr
			}
			return onlineReply{status: http.StatusOK, body: body}, nil
		})
		if receiptErr != nil {
			return onlineOutcome{err: receiptErr}
		}
		return onlineOutcome{status: reply.status, body: reply.body}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

// submitFreshParty handles a first party submission (no
// settled_trade_id): exact replay of the caller's own submitted
// snapshot, or a new submission when none exists yet. It clones
// only the submitted snapshot, inside its first lock section,
// and reports partiesReady instead of publishing. The caller
// holds identityMu and no browse lock.
func (s *Server) submitFreshParty(ctx context.Context, browse *tradeBrowse, seat int, parsed parsedTradeParty, member seatBinding, binding sessionBinding) (tradePartyAckWire, tradePartyPublishEvent, error) {
	candidate := &partySnapshot{
		schema:       parsed.schema,
		records:      parsed.records,
		tradeSeq:     parsed.tradeSeq,
		localSaveSHA: parsed.localSaveSHA,
	}
	caller := principal{accountID: binding.Members[seat].AccountID, deviceID: binding.Members[seat].DeviceID}

	browse.mu.Lock()
	activeID := browse.activeTradeID
	ownSubmitted := cloneSnapshot(browse.submitted[seat])
	phase := browse.phaseLocked()
	browse.mu.Unlock()

	if activeID != nil {
		return tradePartyAckWire{}, tradePartyPublishEvent{}, conflictError("trade_conflict", "party is frozen during an active round")
	}
	if ownSubmitted != nil {
		if candidate.sameContent(ownSubmitted) &&
			(parsed.expectedRevision == 0 || parsed.expectedRevision == ownSubmitted.revision) {
			return tradePartyAckWire{
				PartyRevision: strconv.FormatInt(ownSubmitted.revision, 10), Phase: phase,
			}, tradePartyPublishEvent{}, nil
		}
		return tradePartyAckWire{}, tradePartyPublishEvent{}, conflictError("party_conflict", "party snapshot already submitted for this round")
	}
	if parsed.expectedRevision != 0 {
		return tradePartyAckWire{}, tradePartyPublishEvent{}, revisionConflictError()
	}
	if ensureErr := s.ensureOnlinePlaythrough(ctx, caller, member.PlaythroughID, parsed.tradeSeq); ensureErr != nil {
		return tradePartyAckWire{}, tradePartyPublishEvent{}, ensureErr
	}
	browse.mu.Lock()
	if browse.submitted[seat] != nil || browse.activeTradeID != nil {
		browse.mu.Unlock()
		return tradePartyAckWire{}, tradePartyPublishEvent{}, conflictError("party_conflict", "party snapshot already submitted for this round")
	}
	candidate.revision = browse.nextRevision[seat]
	browse.nextRevision[seat]++
	if candidate.revision == 0 || candidate.revision < 0 {
		browse.mu.Unlock()
		return tradePartyAckWire{}, tradePartyPublishEvent{}, revisionConflictError()
	}
	browse.submitted[seat] = cloneSnapshot(candidate)
	bothVisible := browse.submitted[0] != nil && browse.submitted[1] != nil
	newPhase := browse.phaseLocked()
	browse.mu.Unlock()
	return tradePartyAckWire{
		PartyRevision: strconv.FormatInt(candidate.revision, 10), Phase: newPhase,
	}, tradePartyPublishEvent{partiesReady: bothVisible}, nil
}

// stageRefreshedParty handles a settlement refresh
// (settled_trade_id naming the terminal round): exact replay of
// the caller's own staged snapshot, or staging a new refreshed
// snapshot. It clones the submitted and staged snapshots its
// entry checks need, inside its first lock section, and reports
// settle instead of settling. The returned ack phase is left
// empty for the caller to stamp after settling. The caller
// holds identityMu and no browse lock.
func (s *Server) stageRefreshedParty(ctx context.Context, browse *tradeBrowse, seat int, parsed parsedTradeParty, member seatBinding, binding sessionBinding) (tradePartyAckWire, tradePartyPublishEvent, error) {
	candidate := &partySnapshot{
		schema:       parsed.schema,
		records:      parsed.records,
		tradeSeq:     parsed.tradeSeq,
		localSaveSHA: parsed.localSaveSHA,
	}
	caller := principal{accountID: binding.Members[seat].AccountID, deviceID: binding.Members[seat].DeviceID}

	browse.mu.Lock()
	activeID := browse.activeTradeID
	roundTerminal := browse.roundTerminal
	ownSubmitted := cloneSnapshot(browse.submitted[seat])
	ownStaged := cloneSnapshot(browse.staged[seat])
	browse.mu.Unlock()

	if activeID == nil || *activeID != *parsed.settledTradeID || !roundTerminal {
		return tradePartyAckWire{}, tradePartyPublishEvent{}, conflictError("trade_conflict", "settled_trade_id does not name the settling round")
	}
	if ownSubmitted == nil || parsed.expectedRevision != ownSubmitted.revision {
		return tradePartyAckWire{}, tradePartyPublishEvent{}, revisionConflictError()
	}
	if ownStaged != nil {
		if candidate.sameContent(ownStaged) {
			return tradePartyAckWire{
				PartyRevision: strconv.FormatInt(ownStaged.revision, 10),
			}, tradePartyPublishEvent{settle: true}, nil
		}
		return tradePartyAckWire{}, tradePartyPublishEvent{}, conflictError("party_conflict", "a different refreshed party was already staged")
	}
	if ensureErr := s.ensureOnlinePlaythrough(ctx, caller, member.PlaythroughID, parsed.tradeSeq); ensureErr != nil {
		return tradePartyAckWire{}, tradePartyPublishEvent{}, ensureErr
	}
	trade, loadErr := s.loadTrade(ctx, *parsed.settledTradeID)
	if loadErr != nil {
		return tradePartyAckWire{}, tradePartyPublishEvent{}, tradeOutcomeUnknownError(*parsed.settledTradeID)
	}
	own, _ := trade.participantByAccount(caller.accountID)
	if own == nil || !tradeIsTerminal(trade.state) {
		return tradePartyAckWire{}, tradePartyPublishEvent{}, conflictError("trade_conflict", "round is not terminally settled")
	}
	if trade.state == "committed" {
		if own.appliedAt == nil || own.resultingTradeSeq == nil || *own.resultingTradeSeq != parsed.tradeSeq {
			return tradePartyAckWire{}, tradePartyPublishEvent{}, conflictError("trade_pending", "committed round refresh requires the applied receipt at the resulting sequence")
		}
	} else if parsed.tradeSeq != own.expectedTradeSeq {
		return tradePartyAckWire{}, tradePartyPublishEvent{}, conflictError("trade_pending", "aborted round refresh requires the unchanged trade sequence")
	}
	browse.mu.Lock()
	if browse.staged[seat] != nil {
		browse.mu.Unlock()
		return tradePartyAckWire{}, tradePartyPublishEvent{}, conflictError("party_conflict", "refreshed party already staged")
	}
	if browse.activeTradeID == nil || *browse.activeTradeID != *parsed.settledTradeID {
		browse.mu.Unlock()
		return tradePartyAckWire{}, tradePartyPublishEvent{}, conflictError("trade_conflict", "round changed during refresh")
	}
	candidate.revision = browse.nextRevision[seat]
	browse.nextRevision[seat]++
	browse.staged[seat] = cloneSnapshot(candidate)
	browse.mu.Unlock()
	return tradePartyAckWire{
		PartyRevision: strconv.FormatInt(candidate.revision, 10),
	}, tradePartyPublishEvent{settle: true}, nil
}

// submittedRevisionStrings reads both visible revisions under one
// browse lock; the caller must not hold it.
func submittedRevisionStrings(browse *tradeBrowse) []string {
	browse.mu.Lock()
	defer browse.mu.Unlock()
	out := make([]string, 2)
	for seat := range [2]int{0, 1} {
		if browse.submitted[seat] != nil {
			out[seat] = strconv.FormatInt(browse.submitted[seat].revision, 10)
		}
	}
	return out
}

// settleTradeBrowse completes the refresh barrier when both seats
// have staged a fresh party. The caller holds identityMu and no
// browse lock.
func (s *Server) settleTradeBrowse(browse *tradeBrowse) error {
	browse.mu.Lock()
	if browse.staged[0] == nil || browse.staged[1] == nil || browse.activeTradeID == nil {
		browse.mu.Unlock()
		return nil
	}
	reservation := cloneReservation(browse.reservation)
	tradeID := *browse.activeTradeID
	revisions := []string{
		strconv.FormatInt(browse.staged[0].revision, 10),
		strconv.FormatInt(browse.staged[1].revision, 10),
	}
	browse.mu.Unlock()
	if reservation == nil {
		return conflictError("trade_conflict", "settling round has no reservation")
	}
	// Finish is repeatable: an exact repeat after a lost response
	// is a no-op in the session owner.
	payload, err := encodeOnline(struct {
		SessionID string   `json:"session_id"`
		TradeID   string   `json:"trade_id"`
		Revisions []string `json:"revisions"`
	}{SessionID: browse.sessionID, TradeID: tradeID, Revisions: revisions})
	if err != nil {
		return err
	}
	if finishErr := s.finishSessionOperation(*reservation, payload); finishErr != nil {
		return finishErr
	}
	browse.mu.Lock()
	defer browse.mu.Unlock()
	if browse.activeTradeID == nil || *browse.activeTradeID != tradeID {
		return nil
	}
	if browse.staged[0] == nil || browse.staged[1] == nil {
		return nil
	}
	browse.submitted = browse.staged
	browse.staged = [2]*partySnapshot{nil, nil}
	browse.cursors = [2]*tradeCursorState{nil, nil}
	browse.activeTradeID = nil
	browse.reservation = nil
	browse.roundTerminal = false
	browse.terminalState = ""
	browse.settleDeadline = time.Time{}
	return nil
}

// --- cursor ---

type tradeCursorRequestWire struct {
	PartyRevision *string     `json:"party_revision"`
	Side          *int        `json:"side"`
	Slot          nullableInt `json:"slot"`
}

func (s *Server) putTradeCursor(w http.ResponseWriter, r *http.Request, sessionID string) {
	var req tradeCursorRequestWire
	if err := decodeRequest(w, r, 0, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.PartyRevision == nil || req.Side == nil || !req.Slot.present {
		s.writeError(w, r, invalidRequest("party_revision, side, and slot are required"))
		return
	}
	partyRevision, ok := parseDecimalString(*req.PartyRevision)
	if !ok {
		s.writeError(w, r, invalidRequest("party_revision must be a canonical decimal string"))
		return
	}
	if *req.Side < 0 || *req.Side > 1 {
		s.writeError(w, r, invalidRequest("side must be 0 or 1"))
		return
	}
	var slot *int
	if req.Slot.value != nil {
		v := *req.Slot.value
		if v < 0 || v > 5 {
			s.writeError(w, r, invalidRequest("slot must be between 0 and 5"))
			return
		}
		slot = &v
	}
	unlock := s.lockIdentity()
	defer unlock()
	out := func() onlineOutcome {
		p, gateErr, retry := s.gateCheck(r, true)
		if gateErr != nil {
			return onlineOutcome{err: gateErr, retryAfter: retry}
		}
		binding, liveErr := s.liveTradeBinding(p, sessionID)
		if liveErr != nil {
			return onlineOutcome{err: liveErr}
		}
		browse, ok := s.browseForSession(sessionID)
		if !ok {
			return onlineOutcome{err: conflictError("parties_pending", "no party has been submitted")}
		}
		seat := binding.CallerSeat
		browse.mu.Lock()
		phase := browse.phaseLocked()
		if phase != "selecting" && phase != "offering" {
			browse.mu.Unlock()
			return onlineOutcome{err: conflictError("trade_conflict", "cursors are not available in this phase")}
		}
		if browse.submitted[0] == nil || browse.submitted[1] == nil {
			browse.mu.Unlock()
			return onlineOutcome{err: conflictError("parties_pending", "both parties must be submitted")}
		}
		snapshot := browse.submitted[*req.Side]
		if snapshot.revision != partyRevision {
			browse.mu.Unlock()
			return onlineOutcome{err: conflictError("party_revision_conflict", "party revision does not match the visible party")}
		}
		if slot != nil && *slot >= len(snapshot.records) {
			browse.mu.Unlock()
			return onlineOutcome{err: invalidRequest("slot is outside the visible party")}
		}
		existing := browse.cursors[seat]
		unchanged := existing != nil && existing.side == *req.Side &&
			existing.partyRevision == partyRevision &&
			((existing.slot == nil && slot == nil) ||
				(existing.slot != nil && slot != nil && *existing.slot == *slot))
		if unchanged {
			browse.mu.Unlock()
			return onlineOutcome{status: http.StatusNoContent}
		}
		browse.mu.Unlock()

		allowed, cursorRetry := s.limiter.allowKeys([]rateKey{
			{key: "trade-cursor:device:" + p.deviceID, burst: 2, perMinute: 120},
		})
		if !allowed {
			return onlineOutcome{err: rateLimitedError(), retryAfter: cursorRetry}
		}

		browse.mu.Lock()
		if browse.phaseLocked() != phase {
			browse.mu.Unlock()
			return onlineOutcome{err: conflictError("trade_conflict", "browse phase changed")}
		}
		stored := &tradeCursorState{side: *req.Side, partyRevision: partyRevision}
		if slot != nil {
			v := *slot
			stored.slot = &v
		}
		browse.cursors[seat] = stored
		reservation := cloneReservation(browse.reservation)
		browse.mu.Unlock()

		payload, _ := encodeOnline(struct {
			SessionID     string `json:"session_id"`
			Seat          int    `json:"seat"`
			Side          int    `json:"side"`
			Slot          *int   `json:"slot"`
			PartyRevision string `json:"party_revision"`
		}{
			SessionID: sessionID, Seat: seat, Side: *req.Side, Slot: slot,
			PartyRevision: strconv.FormatInt(partyRevision, 10),
		})
		s.publishTradeEvent(browse, reservation, "trade_cursor", payload)
		return onlineOutcome{status: http.StatusNoContent}
	}()
	unlock()
	s.finishOnline(w, r, out)
}

// --- session close ---

// closeTradeSession proves a closing trade session durable-safe:
// a reserved round is aborted (current epoch only) or found
// terminal, browse payloads are dropped, and only then may the
// session finalize. The caller holds identityMu and no browse or
// manager lock; this function never re-enters the gate.
func (s *Server) closeTradeSession(work closeWork) bool {
	candidates := []string{}
	seen := map[string]bool{}
	addCandidate := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			candidates = append(candidates, id)
		}
	}
	if work.Reservation != nil {
		addCandidate(work.Reservation.OperationID)
	}
	if browse, ok := s.browseForSession(work.SessionID); ok {
		browse.mu.Lock()
		if browse.activeTradeID != nil {
			addCandidate(*browse.activeTradeID)
		}
		if browse.reservation != nil {
			addCandidate(browse.reservation.OperationID)
		}
		browse.mu.Unlock()
	}
	for _, tradeID := range candidates {
		ctx, cancel := s.cleanupContext()
		trade, err := s.loadTrade(ctx, tradeID)
		cancel()
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			s.log.Debug("trade close lookup failed; fence retained", slog.String("error", err.Error()))
			return false
		}
		if tradeIsTerminal(trade.state) {
			continue
		}
		if trade.effectiveState(s.meta.RecoveryEpoch) == "indeterminate" {
			s.log.Debug("trade close found an indeterminate round; fence retained")
			return false
		}
		if work.Reason == "server_shutdown" {
			// Ordinary shutdown leaves the pending row for startup
			// recovery, which aborts it as a restart decision.
			continue
		}
		if abortErr := s.abortTradeForClose(tradeID); abortErr != nil {
			s.log.Debug("trade close abort failed; fence retained", slog.String("error", abortErr.Error()))
			return false
		}
	}
	s.deleteBrowse(work.SessionID)
	return true
}

func (s *Server) abortTradeForClose(tradeID string) error {
	ctx, cancel := s.cleanupContext()
	defer cancel()
	now := s.now().Unix()
	return store.Write(ctx, s.db, func(tx *sql.Tx) error {
		return abortTradeTx(ctx, tx, tradeID, "session_closed", now)
	})
}
