package server

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/store"
)

// Restart and expiry treatment for durable trade rounds. A normal
// restart durably aborts same-epoch pending rounds; a round from
// an older recovery epoch is never aborted by restart, expiry, or
// cancellation, because a restored backup cannot prove what the
// clients did after the snapshot.

// pendingTradeIDsTx lists pending current-epoch trade ids in
// expiry order, bounded by maxCurrentTradesGlobal. expiresBefore
// is nil for restart recovery (every pending round in the epoch)
// or bounds expires_at for the expiry pass. The caller owns the
// transaction, so selection and the abort batch stay atomic.
func pendingTradeIDsTx(ctx context.Context, tx *sql.Tx, epoch string, expiresBefore *int64) ([]string, error) {
	query := `SELECT id FROM trades
		 WHERE creation_epoch = ? AND state IN ('negotiating', 'prepared')`
	args := []any{epoch}
	if expiresBefore != nil {
		query += ` AND expires_at <= ?`
		args = append(args, *expiresBefore)
	}
	query += ` ORDER BY expires_at ASC LIMIT ?`
	args = append(args, maxCurrentTradesGlobal)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if scanErr := rows.Scan(&id); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return ids, nil
}

// abortPendingTradesTx aborts each pending trade in ids inside
// the caller's transaction, in order, as one atomic batch.
func abortPendingTradesTx(ctx context.Context, tx *sql.Tx, ids []string, reason string, now int64) error {
	for _, id := range ids {
		if abortErr := abortTradeTx(ctx, tx, id, reason, now); abortErr != nil {
			return abortErr
		}
	}
	return nil
}

// recoverTrades aborts every current-epoch nonterminal trade. It
// runs before the server reports ready, so a failed recovery keeps
// readiness false instead of serving uncertain rounds.
func recoverTrades(ctx context.Context, db *sql.DB, currentEpoch string) error {
	if db == nil {
		return errors.New("trade recovery: nil database")
	}
	return store.Write(ctx, db, func(tx *sql.Tx) error {
		ids, err := pendingTradeIDsTx(ctx, tx, currentEpoch, nil)
		if err != nil {
			return err
		}
		now := time.Now().Unix()
		return abortPendingTradesTx(ctx, tx, ids, "server_restart", now)
	})
}

// snapshotBrowses copies the live trade browses under tradeMu.
// Each pass phase enumerates at its own point in the pass, so a
// later snapshot observes browses changed by earlier phases.
func (s *Server) snapshotBrowses() []*tradeBrowse {
	s.tradeMu.Lock()
	defer s.tradeMu.Unlock()
	browses := make([]*tradeBrowse, 0, len(s.tradeBrowses))
	for _, browse := range s.tradeBrowses {
		browses = append(browses, browse)
	}
	return browses
}

// runTradeExpiryPass is the periodic maintenance pass: negotiated
// rounds past their deadline abort as expired, terminal rounds
// whose settlement deadline passed close their session, and live
// trade reservations are reconciled against the durable ledger.
// The caller holds identityMu; the pass is bounded per tick.
func (s *Server) runTradeExpiryPass() {
	ctx, cancel := s.cleanupContext()
	defer cancel()
	now := s.now()
	nowUnix := now.Unix()

	var expiredIDs []string
	writeErr := store.Write(ctx, s.db, func(tx *sql.Tx) error {
		ids, err := pendingTradeIDsTx(ctx, tx, s.meta.RecoveryEpoch, &nowUnix)
		if err != nil {
			return err
		}
		expiredIDs = ids
		return abortPendingTradesTx(ctx, tx, ids, "expired", nowUnix)
	})
	if writeErr != nil {
		s.log.Debug("trade expiry pass failed", slog.String("error", writeErr.Error()))
	} else {
		for _, id := range expiredIDs {
			if trade, loadErr := s.loadTrade(ctx, id); loadErr == nil {
				s.projectAndNotifyTrade(trade)
			}
		}
	}

	// Reconcile live trade reservations against the ledger. The
	// candidate set is the union of browse projections and the
	// session manager's detached exact reservations: the
	// reservation-only fault (session reserved, durable row and
	// browse publication both missing) is visible only in the
	// latter. A matching row restores/notifies through the single
	// projection transition; a reservation whose definitive
	// absence is proven releases its exact round and clears any
	// matching browse state, even if no active ID was ever
	// published. Uncertain reads retain the fence. The gate is
	// held throughout this pass, so no create for these sessions
	// can commit between an absence proof and its release.
	// Reads use the bounded cleanup context.
	type tradeCandidate struct {
		sessionID   string
		reservation *sessionReservation
	}
	candidates := map[string]*tradeCandidate{}
	addCandidate := func(sessionID, operationID string, reservation *sessionReservation) {
		if operationID == "" {
			return
		}
		candidate, ok := candidates[operationID]
		if !ok {
			candidate = &tradeCandidate{sessionID: sessionID}
			candidates[operationID] = candidate
		}
		if candidate.reservation == nil && reservation != nil {
			candidate.reservation = cloneReservation(reservation)
		}
	}
	liveBrowses := s.snapshotBrowses()
	for _, browse := range liveBrowses {
		browse.mu.Lock()
		activeID := browse.activeTradeID
		reservation := cloneReservation(browse.reservation)
		browse.mu.Unlock()
		if activeID != nil {
			addCandidate(browse.sessionID, *activeID, reservation)
		} else if reservation != nil {
			addCandidate(browse.sessionID, reservation.OperationID, reservation)
		}
	}
	for _, reservation := range s.detachedTradeReservations() {
		addCandidate(reservation.SessionID, reservation.OperationID, reservation)
	}
	for operationID, candidate := range candidates {
		if s.rootCtx != nil {
			select {
			case <-s.rootCtx.Done():
				return
			default:
			}
		}
		trade, loadErr := s.loadTrade(ctx, operationID)
		if loadErr == nil {
			s.projectAndNotifyTrade(trade)
			continue
		}
		if !errors.Is(loadErr, sql.ErrNoRows) {
			continue // uncertain read: retain the fence
		}
		if candidate.reservation != nil {
			if releaseErr := s.releaseSessionReservation(*candidate.reservation); releaseErr != nil {
				s.log.Debug("trade reservation release skipped", slog.String("error", releaseErr.Error()))
			}
		}
		if browse, ok := s.browseForSession(candidate.sessionID); ok {
			browse.mu.Lock()
			matches := (browse.activeTradeID != nil && *browse.activeTradeID == operationID) ||
				(browse.reservation != nil && browse.reservation.OperationID == operationID)
			if matches {
				browse.activeTradeID = nil
				browse.reservation = nil
				browse.roundTerminal = false
				browse.terminalState = ""
				browse.settleDeadline = time.Time{}
				browse.resetTradeNotificationsLocked()
			}
			browse.mu.Unlock()
		}
	}

	// Settlement deadlines: a terminal round nobody refreshed
	// closes the activity; presences return to their facility and
	// the durable decision stays queryable.
	browses := s.snapshotBrowses()
	for _, browse := range browses {
		browse.mu.Lock()
		due := browse.roundTerminal && !browse.settleDeadline.IsZero() && !now.Before(browse.settleDeadline)
		sessionID := browse.sessionID
		browse.mu.Unlock()
		if !due {
			continue
		}
		work, closeErr := s.closeSession(sessionID, "session_timeout")
		if closeErr != nil {
			continue
		}
		s.dispatchCloseWorks([]closeWork{work})
	}
}
