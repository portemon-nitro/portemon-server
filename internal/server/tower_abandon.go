package server

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
)

// --- abandon ---

func (s *Server) abandonTowerChallenge(w http.ResponseWriter, r *http.Request, challengeID string) {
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
	if !canonicalUUID(challengeID) {
		s.writeError(w, r, invalidRequest("challenge_id must be a canonical UUID"))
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
	key := r.Header.Get("Idempotency-Key")
	// Abandon is contracted by challenge identity
	// (receiptResourceIdentity): any abandon -- fresh key,
	// re-spaced bytes, exhausted quota -- observes or records
	// the challenge's single terminal transition and returns
	// the same terminal response. No key/hash is recorded:
	// a challenge closed by maintenance expiry has no closing
	// key at all, which is exactly why the identity cannot be
	// a key binding.
	reply, writeErr := s.writeOnce(r.Context(), p, http.MethodPost, r.URL.Path, key, rawBody, receiptResourceIdentity, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		now := s.now().Unix()
		ch, found, loadErr := loadTowerChallengeTx(ctx, tx, challengeID)
		if loadErr != nil {
			return mutationReply{}, loadErr
		}
		if !found || ch.accountID != p.accountID {
			return mutationReply{}, notFoundError()
		}
		switch ch.state {
		case "completed":
			return mutationReply{}, towerClosedError()
		case "abandoned", "expired":
			// Terminal by an earlier decision (this request, a
			// peer device, or maintenance expiry, which recorded
			// no key at all): the challenge identity is the whole
			// contract, so every abandon retry returns the same
			// terminal response at every capacity level.
			resp, respErr := towerResponseFromRow(ch, now, s.meta.RecoveryEpoch)
			if respErr != nil {
				return mutationReply{}, respErr
			}
			body, encErr := encodeReply(resp)
			if encErr != nil {
				return mutationReply{}, encErr
			}
			return mutationReply{status: http.StatusOK, body: body}, nil
		}
		// Open. Only a current-epoch challenge past its lifetime
		// closes as automatic expiry at the original deadline.
		// An old-epoch indeterminate challenge — however far past
		// that deadline — closes only through this explicit
		// abandon decision at now, so terminal retention runs
		// from the actual decision. Either way the transition
		// itself is the record: later abandons re-derive the
		// same terminal response from the stored state.
		newState := "abandoned"
		terminalAt := now
		if ch.creationEpoch == s.meta.RecoveryEpoch && ch.expiresAt <= now {
			newState = "expired"
			terminalAt = ch.expiresAt
		}
		if _, updateErr := tx.ExecContext(ctx,
			`UPDATE tower_challenges SET state = ?, terminal_at = ?
			 WHERE id = ? AND state = 'open'`,
			newState, terminalAt, ch.id); updateErr != nil {
			return mutationReply{}, updateErr
		}
		ch.state = newState
		ch.terminalAt = sql.NullInt64{Int64: terminalAt, Valid: true}
		resp, respErr := towerResponseFromRow(ch, now, s.meta.RecoveryEpoch)
		if respErr != nil {
			return mutationReply{}, respErr
		}
		body, encErr := encodeReply(resp)
		if encErr != nil {
			return mutationReply{}, encErr
		}
		return mutationReply{status: http.StatusOK, body: body}, nil
	})
	s.writeMutationReply(w, r, reply, writeErr)
}

// runTowerCleanup expires open challenges, prunes frozen
// snapshots thirty days past terminal, deletes retained terminal
// rows after ninety days, and removes expired teams, in bounded
// batches. A pruned terminal challenge keeps its digest and
// outcome summary; reads report the pruned snapshot explicitly.
func (s *Server) runTowerCleanup(ctx context.Context) {
	now := s.now().Unix()
	stmts := []struct {
		sql  string
		args []any
	}{
		{
			`UPDATE tower_challenges SET state = 'expired', terminal_at = expires_at
		 WHERE rowid IN (SELECT rowid FROM tower_challenges WHERE state = 'open' AND expires_at <= ? AND creation_epoch = ? LIMIT 100)`,
			[]any{now, s.meta.RecoveryEpoch},
		},
		{
			`UPDATE tower_challenges SET snapshot = X''
		 WHERE rowid IN (SELECT rowid FROM tower_challenges
			 WHERE state <> 'open' AND terminal_at IS NOT NULL AND terminal_at < ? AND length(snapshot) > 0 LIMIT 100)`,
			[]any{now - towerSnapshotRetention},
		},
		{
			`DELETE FROM tower_challenges WHERE rowid IN
			(SELECT rowid FROM tower_challenges
			 WHERE state <> 'open' AND terminal_at IS NOT NULL AND terminal_at < ? LIMIT 100)`,
			[]any{now - towerChallengeRetention},
		},
		{
			`DELETE FROM tower_teams WHERE rowid IN
			(SELECT rowid FROM tower_teams WHERE expires_at <= ? LIMIT 100)`,
			[]any{now},
		},
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			s.log.Debug("tower cleanup batch failed", slog.String("error", err.Error()))
		}
	}
}
