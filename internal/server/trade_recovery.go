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
// rounds past their deadline abort as expired, and terminal rounds
// whose settlement deadline passed close their session. The caller
// holds identityMu; the pass is bounded per tick.
func (s *Server) runTradeExpiryPass() {
	ctx := context.Background()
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
