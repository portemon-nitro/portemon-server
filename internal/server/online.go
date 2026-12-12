package server

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"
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

	receipts map[receiptKey]*storedReceipt
	// receiptOrder is the FIFO insert order of receipt keys. All
	// receipts share receiptTTL, so expiry order matches insert
	// order. Entries for lazily deleted receipts remain until
	// purge reaches them and are skipped as absent; re-storing a
	// key after lazy deletion appends a second entry.
	receiptOrder           []receiptKey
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
