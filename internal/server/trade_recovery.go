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

// recoverTrades aborts every current-epoch nonterminal trade. It
// runs before the server reports ready, so a failed recovery keeps
// readiness false instead of serving uncertain rounds.
func recoverTrades(ctx context.Context, db *sql.DB, currentEpoch string) error {
	if db == nil {
		return errors.New("trade recovery: nil database")
	}
	return store.Write(ctx, db, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT id FROM trades
			 WHERE creation_epoch = ? AND state IN ('negotiating', 'prepared')
			 ORDER BY expires_at ASC LIMIT ?`, currentEpoch, maxCurrentTradesGlobal)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if scanErr := rows.Scan(&id); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		now := time.Now().Unix()
		for _, id := range ids {
			if abortErr := abortTradeTx(ctx, tx, id, "server_restart", now); abortErr != nil {
				return abortErr
			}
		}
		return nil
	})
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

	var expired []struct {
		id        string
		sessionID string
	}
	rows, queryErr := s.db.QueryContext(ctx,
		`SELECT id, session_id FROM trades
		 WHERE creation_epoch = ? AND state IN ('negotiating', 'prepared') AND expires_at <= ?
		 ORDER BY expires_at ASC LIMIT ?`, s.meta.RecoveryEpoch, nowUnix, maxCurrentTradesGlobal)
	if queryErr != nil {
		s.log.Debug("trade expiry query failed", slog.String("error", queryErr.Error()))
	} else {
		var scanErr error
		for rows.Next() {
			var entry struct {
				id        string
				sessionID string
			}
			if scanErr = rows.Scan(&entry.id, &entry.sessionID); scanErr != nil {
				break
			}
			expired = append(expired, entry)
		}
		if scanErr == nil {
			scanErr = rows.Err()
		}
		if scanErr != nil {
			s.log.Debug("trade expiry scan failed", slog.String("error", scanErr.Error()))
		}
		_ = rows.Close()
	}
	if len(expired) > 0 {
		writeErr := store.Write(ctx, s.db, func(tx *sql.Tx) error {
			for _, entry := range expired {
				if abortErr := abortTradeTx(ctx, tx, entry.id, "expired", nowUnix); abortErr != nil {
					return abortErr
				}
			}
			return nil
		})
		if writeErr != nil {
			s.log.Debug("trade expiry pass failed", slog.String("error", writeErr.Error()))
		} else {
			for _, entry := range expired {
				if trade, loadErr := s.loadTrade(ctx, entry.id); loadErr == nil {
					s.markBrowseTerminal(entry.sessionID, entry.id, "aborted")
					if browse, ok := s.browseForSession(entry.sessionID); ok {
						s.publishTradeDecided(browse, trade)
					}
				}
			}
		}
	}

	// Reconcile the few live trade reservations against the
	// ledger: a committed row whose projection was missed marks
	// settling here instead of wedging the session, and a
	// reservation whose definitive absence is proven releases
	// its exact round. Reads use the bounded cleanup context.
	s.tradeMu.Lock()
	liveBrowses := make([]*tradeBrowse, 0, len(s.tradeBrowses))
	for _, browse := range s.tradeBrowses {
		liveBrowses = append(liveBrowses, browse)
	}
	s.tradeMu.Unlock()
	for _, browse := range liveBrowses {
		browse.mu.Lock()
		activeID := browse.activeTradeID
		reservation := cloneReservation(browse.reservation)
		browse.mu.Unlock()
		candidate := ""
		if activeID != nil {
			candidate = *activeID
		} else if reservation != nil {
			candidate = reservation.OperationID
		}
		if candidate == "" {
			continue
		}
		trade, loadErr := s.loadTrade(ctx, candidate)
		if loadErr == nil {
			s.reconcileTradeProjection(trade)
			continue
		}
		if errors.Is(loadErr, sql.ErrNoRows) && reservation != nil && reservation.OperationID == candidate {
			// The gate is held throughout this pass, so no create
			// for this session can commit between this definitive
			// absence and the release.
			if releaseErr := s.releaseSessionReservation(*reservation); releaseErr == nil {
				browse.mu.Lock()
				if browse.activeTradeID != nil && *browse.activeTradeID == candidate {
					browse.activeTradeID = nil
					browse.reservation = nil
					browse.roundTerminal = false
					browse.terminalState = ""
					browse.settleDeadline = time.Time{}
				}
				browse.mu.Unlock()
			}
		}
	}

	// Settlement deadlines: a terminal round nobody refreshed
	// closes the activity; presences return to their facility and
	// the durable decision stays queryable.
	s.tradeMu.Lock()
	browses := make([]*tradeBrowse, 0, len(s.tradeBrowses))
	for _, browse := range s.tradeBrowses {
		browses = append(browses, browse)
	}
	s.tradeMu.Unlock()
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
