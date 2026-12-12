package server

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/portemon-nitro/portemon-server/internal/store"
)

// tradeHeadTx reads the trade checkpoint inside the caller's
// transaction. The trade owner alone advances or reserves it.
func tradeHeadTx(ctx context.Context, tx *sql.Tx, accountID, playthroughID string) (tradeHead, error) {
	var head tradeHead
	var active sql.NullString
	err := tx.QueryRowContext(ctx,
		"SELECT trade_seq, active_trade_id FROM playthroughs WHERE account_id = ? AND playthrough_id = ?",
		accountID, playthroughID).Scan(&head.tradeSeq, &active)
	if err != nil {
		return tradeHead{}, err
	}
	if active.Valid {
		value := active.String
		head.activeTradeID = &value
	}
	return head, nil
}

// ensurePlaythroughTx creates an absent playthrough identity at
// trade head zero when the account identity cap permits it. New
// rows are persistent growth, so they pass physical admission.
func (s *Server) ensurePlaythroughTx(ctx context.Context, tx *sql.Tx, accountID, playthroughID string) error {
	var count int
	var exists sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*), SUM(playthrough_id = ?) FROM playthroughs WHERE account_id = ?",
		playthroughID, accountID).Scan(&count, &exists); err != nil {
		return err
	}
	if exists.Valid && exists.Int64 > 0 {
		return nil
	}
	if count >= maxPlaythroughIDs {
		return quotaError("playthrough identity limit reached")
	}
	if err := s.checkPhysicalReserveFor(metadataGrowthHeadroom); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx,
		"INSERT INTO playthroughs (account_id, playthrough_id, trade_seq, active_trade_id) VALUES (?, ?, 0, NULL)",
		accountID, playthroughID)
	return err
}

// ensureOnlinePlaythrough registers an unsynced playthrough identity
// for online use without creating cloud payload bytes. Refusals are
// side-effect free.
func (s *Server) ensureOnlinePlaythrough(ctx context.Context, p principal, playthroughID string, expectedTradeSeq int64) error {
	if !canonicalUUID(playthroughID) {
		return invalidRequest("playthrough_id must be a canonical UUID")
	}
	if expectedTradeSeq < 0 {
		return invalidRequest("expected trade sequence must not be negative")
	}
	return store.Write(ctx, s.db, func(tx *sql.Tx) error {
		var accountExists int
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM accounts WHERE id = ?", p.accountID).Scan(&accountExists); err != nil {
			return err
		}
		if accountExists == 0 {
			return notFoundError()
		}
		var deleted int
		var headExists bool
		err := tx.QueryRowContext(ctx,
			"SELECT deleted FROM save_heads WHERE account_id = ? AND save_id = ?",
			p.accountID, playthroughID).Scan(&deleted)
		if err == nil {
			headExists = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if headExists && deleted == 1 {
			return conflictError("save_deleted", "save has been deleted")
		}
		head, headErr := tradeHeadTx(ctx, tx, p.accountID, playthroughID)
		if errors.Is(headErr, sql.ErrNoRows) {
			if expectedTradeSeq != 0 {
				return tradeHistoryConflictError(tradeHead{})
			}
			return s.ensurePlaythroughTx(ctx, tx, p.accountID, playthroughID)
		}
		if headErr != nil {
			return headErr
		}
		if head.activeTradeID != nil {
			return conflictError("trade_pending", "a trade is pending for this playthrough")
		}
		gtsState, gtsFound, gtsErr := gtsStateTx(ctx, tx, p.accountID, playthroughID, s.meta.RecoveryEpoch)
		if gtsErr != nil {
			return gtsErr
		}
		if gtsFound && gtsState.State == gtsStateIndeterminate {
			return gtsIndeterminateError()
		}
		if head.tradeSeq != expectedTradeSeq {
			return tradeHistoryConflictError(head)
		}
		return nil
	})
}

func (s *Server) saveUploadAllowed(w http.ResponseWriter, r *http.Request, p principal) bool {
	allowed, retry := s.limiter.allowKeys([]rateKey{
		{key: "save-upload:device:" + p.deviceID, burst: 3, perMinute: 12},
	})
	if !allowed {
		s.writeRateLimited(w, r, retry)
		return false
	}
	return true
}

func revisionConflictError() *apiError {
	return conflictError("revision_conflict", "base revision does not match the current revision")
}

func tradeHistoryConflictError(head tradeHead) *apiError {
	errConflict := conflictError("trade_history_conflict", "trade sequence does not match the current trade head")
	errConflict.Details["trade_seq"] = strconv.FormatInt(head.tradeSeq, 10)
	return errConflict
}

func (s *Server) onlineState(ctx context.Context, accountID, playthroughID string) (onlineStateResponse, bool, error) {
	var out onlineStateResponse
	var seq, generation int64
	var active sql.NullString
	var listingID, listingState, listingEpoch sql.NullString
	// One statement, one committed snapshot: the trade head and
	// the outstanding listing join under the unique partial
	// index, so the pair can never straddle a deposit, claim,
	// or withdrawal that committed between two queries.
	err := s.db.QueryRowContext(ctx,
		`SELECT p.trade_seq, p.active_trade_id, l.id, l.state, l.creation_epoch, p.gts_attempt_generation
		 FROM playthroughs p
		 LEFT JOIN gts_listings l
		   ON l.owner_account_id = p.account_id AND l.owner_playthrough_id = p.playthrough_id
		  AND l.state IN ('open', 'fulfilled')
		 WHERE p.account_id = ? AND p.playthrough_id = ?`,
		accountID, playthroughID).Scan(&seq, &active, &listingID, &listingState, &listingEpoch, &generation)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	out.PlaythroughID = playthroughID
	out.TradeSeq = strconv.FormatInt(seq, 10)
	if active.Valid {
		value := active.String
		out.ActiveTradeID = &value
	}
	out.AttemptGeneration = strconv.FormatInt(generation, 10)
	out.RecoveryEpoch = s.meta.RecoveryEpoch
	if listingID.Valid {
		state := listingState.String
		if listingEpoch.String != s.meta.RecoveryEpoch {
			state = gtsStateIndeterminate
		}
		out.GTSState = &gtsStateWire{
			ListingID:     listingID.String,
			State:         state,
			CreationEpoch: listingEpoch.String,
		}
	}
	return out, true, nil
}

// registerOnlineState is the pre-escrow admission step for a
// playthrough identity: POST /v1/playthroughs/{id}/online-state
// with an empty object admits the identity if absent (the
// same creation owner presence and save admission use, under
// the identity cap and the physical reserve) and returns the
// coherent online state -- trade head, attempt generation,
// and recovery epoch -- that a journaled exchange attempt
// must carry. Registration is contracted by resource
// identity, not by request key or bytes: re-registering an
// admitted identity is inert and returns its current state,
// so no receipt row is stored and a retry after a lost
// response simply re-reads the state. A deleted save and an
// old-epoch indeterminate listing refuse admission exactly as
// they refuse new ownership mutations; an active synchronous
// trade does not refuse the read (its id rides in the state)
// but still refuses the mutations themselves.
func (s *Server) registerOnlineState(w http.ResponseWriter, r *http.Request, playthroughID string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.requireEpoch(w, r) {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	if !canonicalUUID(playthroughID) {
		s.writeError(w, r, invalidRequest("playthrough_id must be a canonical UUID"))
		return
	}
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var empty emptyRequest
	if err := decodeJSONBytes(rawBody, &empty); err != nil {
		s.writeError(w, r, err)
		return
	}
	ctx := r.Context()
	err = store.Write(ctx, s.db, func(tx *sql.Tx) error {
		if err := requireDeviceValidTx(ctx, tx, p, s.meta.RecoveryEpoch); err != nil {
			return err
		}
		if err := requireSaveNotDeletedTx(ctx, tx, p.accountID, playthroughID); err != nil {
			return err
		}
		if _, found, genErr := gtsAttemptGenerationTx(ctx, tx, p.accountID, playthroughID); genErr != nil {
			return genErr
		} else if found {
			return s.requireNoGTSIndeterminateTx(ctx, tx, p.accountID, playthroughID)
		}
		return s.ensurePlaythroughTx(ctx, tx, p.accountID, playthroughID)
	})
	if err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) {
			s.writeError(w, r, err)
		} else {
			s.log.Error("register playthrough failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
			s.writeError(w, r, unavailableError())
		}
		return
	}
	state, found, err := s.onlineState(ctx, p.accountID, playthroughID)
	if err != nil {
		s.log.Error("get online state failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if !found {
		s.writeError(w, r, notFoundError())
		return
	}
	s.writeJSON(w, r, http.StatusOK, state)
}

func (s *Server) getOnlineState(w http.ResponseWriter, r *http.Request, playthroughID string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	if !canonicalUUID(playthroughID) {
		s.writeError(w, r, invalidRequest("playthrough_id must be a canonical UUID"))
		return
	}
	state, found, err := s.onlineState(r.Context(), p.accountID, playthroughID)
	if err != nil {
		s.log.Error("get online state failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	if !found {
		s.writeError(w, r, notFoundError())
		return
	}
	s.writeJSON(w, r, http.StatusOK, state)
}
