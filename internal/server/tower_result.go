package server

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"

	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

// --- challenge read ---

func (s *Server) getTowerChallenge(w http.ResponseWriter, r *http.Request, challengeID string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	if !canonicalUUID(challengeID) {
		s.writeError(w, r, invalidRequest("challenge_id must be a canonical UUID"))
		return
	}
	if !s.acquireDownloadSlot(w, r) {
		return
	}
	defer s.releaseDownloadSlot()
	row, err := scanTowerChallenge(s.db.QueryRowContext(r.Context(),
		"SELECT "+towerChallengeColumns+" FROM tower_challenges WHERE id = ? AND account_id = ?",
		challengeID, p.accountID))
	if errors.Is(err, sql.ErrNoRows) {
		s.writeError(w, r, notFoundError())
		return
	}
	if err != nil {
		s.log.Error("read tower challenge failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	now := s.now().Unix()
	if row.state == "open" && row.creationEpoch != s.meta.RecoveryEpoch {
		s.writeError(w, r, towerIndeterminateError())
		return
	}
	resp, respErr := towerResponseFromRow(row, now, s.meta.RecoveryEpoch)
	if respErr != nil {
		s.log.Error("read tower challenge decode failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", respErr.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// --- result ---

type towerResultRequest struct {
	SnapshotSHA256 *string                    `json:"snapshot_sha256"`
	Wins           *int                       `json:"wins"`
	Completed      *bool                      `json:"completed"`
	Publish        *bool                      `json:"publish"`
	Profile        *publicTrainerProfileInput `json:"profile"`
	Team           *towerTeamInput            `json:"team"`
}

type towerResultResponse struct {
	ChallengeID        string  `json:"challenge_id"`
	CompetitionRuleset string  `json:"competition_ruleset"`
	Wins               int     `json:"wins"`
	OldRank            int     `json:"old_rank"`
	NewRank            int     `json:"new_rank"`
	PublishedTeamID    *string `json:"published_team_id"`
	CompletedAt        string  `json:"completed_at"`
}

func towerRankAfterWins(rank, wins int) int {
	switch {
	case wins == 7:
		if rank+1 > 10 {
			return 10
		}
		return rank + 1
	case wins <= 2:
		if rank-1 < 1 {
			return 1
		}
		return rank - 1
	default:
		return rank
	}
}

func (s *Server) submitTowerResult(w http.ResponseWriter, r *http.Request, challengeID string) {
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
	select {
	case s.uploadSem <- struct{}{}:
		defer func() { <-s.uploadSem }()
	default:
		w.Header().Set("Retry-After", "5")
		s.writeError(w, r, newAPIError(http.StatusServiceUnavailable, "upload_busy", "too many uploads are in flight", true))
		return
	}
	rawBody, err := readRawBody(w, r, defaultBodyLimit)
	if err != nil {
		s.writeError(w, r, err)
		return
	}
	var req towerResultRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.SnapshotSHA256 == nil || req.Wins == nil || req.Completed == nil || req.Publish == nil {
		s.writeError(w, r, invalidRequest("all result fields are required"))
		return
	}
	if !validSHA256Hex(*req.SnapshotSHA256) {
		s.writeError(w, r, invalidRequest("snapshot_sha256 must be lowercase hex"))
		return
	}
	if *req.Wins < 0 || *req.Wins > 7 {
		s.writeError(w, r, invalidRequest("wins must be in 0..7"))
		return
	}
	if !*req.Completed {
		s.writeError(w, r, invalidRequest("only a completed round can be submitted"))
		return
	}
	var validatedTeam towerTeamRecord
	if *req.Publish {
		if req.Profile == nil || req.Team == nil {
			s.writeError(w, r, invalidRequest("a publishing result requires a profile and a team"))
			return
		}
		team, teamErr := validateTowerTeam(req.Team)
		if teamErr != nil {
			s.writeError(w, r, teamErr)
			return
		}
		teamBytes, encErr := json.Marshal(team)
		if encErr != nil {
			s.writeError(w, r, unavailableError())
			return
		}
		if len(teamBytes) > towerTeamMaxBytes {
			s.writeError(w, r, payloadTooLargeError())
			return
		}
		validatedTeam = team
	} else if req.Profile != nil || req.Team != nil {
		s.writeError(w, r, invalidRequest("a non-publishing result carries no profile or team"))
		return
	}
	key := r.Header.Get("Idempotency-Key")
	snapshotSHA := *req.SnapshotSHA256
	wins := *req.Wins
	publish := *req.Publish
	var profileInput publicTrainerProfileInput
	if req.Profile != nil {
		profileInput = *req.Profile
	}
	// Request identity is the exact original body bytes (see
	// challenge creation); the validated team record is still
	// canonically encoded for storage inside the transaction.
	requestHash := sha256.Sum256(rawBody)
	// A result is hash-bound domain identity: the committing
	// request records its exact key and request hash on the
	// challenge row, fn replays that stored result for the
	// same key and bytes (and conflicts on the same key with
	// different bytes), and the pre-reserved terminal growth
	// needs no new discretionary admission -- so this runs as
	// receiptDomainOwned with no newDomainWrite and no
	// receipt row.
	reply, writeErr := s.writeOnce(r.Context(), p, http.MethodPost, r.URL.Path, key, rawBody, receiptDomainOwned, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		now := s.now().Unix()
		ch, found, loadErr := loadTowerChallengeTx(ctx, tx, challengeID)
		if loadErr != nil {
			return mutationReply{}, loadErr
		}
		if !found || ch.accountID != p.accountID {
			return mutationReply{}, notFoundError()
		}
		if ch.state == "completed" {
			if ch.resultKey.Valid && ch.resultKey.String == key && bytes.Equal(ch.resultHash, requestHash[:]) && ch.resultJSON.Valid {
				return mutationReply{status: http.StatusOK, body: append([]byte(ch.resultJSON.String), '\n')}, nil
			}
			if ch.resultKey.Valid && ch.resultKey.String == key {
				return mutationReply{}, conflictError("idempotency_conflict", "idempotency key was used with different request bytes")
			}
			return mutationReply{}, towerClosedError()
		}
		if ch.state != "open" {
			if ch.state == "expired" {
				return mutationReply{}, towerUnknownError()
			}
			return mutationReply{}, towerClosedError()
		}
		if ch.creationEpoch != s.meta.RecoveryEpoch {
			return mutationReply{}, towerIndeterminateError()
		}
		if ch.expiresAt <= now {
			return mutationReply{}, towerUnknownError()
		}
		if snapshotSHA != ch.snapshotSHA256 {
			return mutationReply{}, invalidRequest("snapshot_sha256 does not match the frozen challenge")
		}
		if publish && ch.mode != "ranked" {
			return mutationReply{}, invalidRequest("only a ranked result can publish a team")
		}
		frozen, frozenErr := decodeTowerFrozenEntries(ch.snapshot, ch.snapshotSHA256, ch.competitionRuleset)
		if frozenErr != nil {
			return mutationReply{}, frozenErr
		}
		if publish && !capabilitiesContain(frozen.SupportedCapabilities, validatedTeam.RequiredCapabilities) {
			return mutationReply{}, contentCapabilityIncompatibleError()
		}
		currentRank, hasRank, rankErr := towerRankTx(ctx, tx, p.accountID, ch.playthroughID, ch.competitionRuleset)
		if rankErr != nil {
			return mutationReply{}, rankErr
		}
		oldRank := currentRank
		newRank := oldRank
		if ch.mode == "ranked" {
			if ch.rank != currentRank {
				return mutationReply{}, conflictError("tower_rank_changed", "challenge rank no longer matches the current rank")
			}
			newRank = towerRankAfterWins(currentRank, wins)
		}
		var publishedTeamID *string
		if publish {
			profile, profileErr := publicTrainerProfileTx(ctx, tx, p.accountID, profileInput)
			if profileErr != nil {
				return mutationReply{}, profileErr
			}
			teamJSON, encErr := json.Marshal(validatedTeam)
			if encErr != nil {
				return mutationReply{}, encErr
			}
			profileJSON, encErr := json.Marshal(profile)
			if encErr != nil {
				return mutationReply{}, encErr
			}
			teamSum := sha256.Sum256(teamJSON)
			teamID := uuid.New().String()
			requiredJSON, reqErr := json.Marshal(validatedTeam.RequiredCapabilities)
			if reqErr != nil {
				return mutationReply{}, reqErr
			}
			// One active team per publisher slot in this pool;
			// the account cap replaces the oldest own team in
			// the same transaction across every pool.
			if _, delErr := tx.ExecContext(ctx,
				"DELETE FROM tower_teams WHERE owner_account_id = ? AND playthrough_id = ? AND competition_ruleset = ? AND rank = ? AND room = ?",
				p.accountID, ch.playthroughID, ch.competitionRuleset, ch.rank, ch.room); delErr != nil {
				return mutationReply{}, delErr
			}
			var activeTeams int
			if err := tx.QueryRowContext(ctx,
				"SELECT COUNT(*) FROM tower_teams WHERE owner_account_id = ? AND expires_at > ?",
				p.accountID, now).Scan(&activeTeams); err != nil {
				return mutationReply{}, err
			}
			if activeTeams >= towerMaxActiveTeams {
				var oldest string
				oldestErr := tx.QueryRowContext(ctx,
					`SELECT id FROM tower_teams
					 WHERE owner_account_id = ? AND expires_at > ?
					 ORDER BY created_at ASC, rowid ASC LIMIT 1`,
					p.accountID, now).Scan(&oldest)
				if oldestErr != nil {
					return mutationReply{}, oldestErr
				}
				if _, delErr := tx.ExecContext(ctx, "DELETE FROM tower_teams WHERE id = ?", oldest); delErr != nil {
					return mutationReply{}, delErr
				}
			}
			if _, insertErr := tx.ExecContext(ctx,
				`INSERT INTO tower_teams
				 (id, owner_account_id, playthrough_id, competition_ruleset, required_capabilities_json, rank, room, profile_json, team_json, team_sha256, wins, created_at, expires_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				teamID, p.accountID, ch.playthroughID, ch.competitionRuleset, string(requiredJSON), ch.rank, ch.room, string(profileJSON), string(teamJSON),
				hex.EncodeToString(teamSum[:]), wins, now, now+towerTeamLifetime); insertErr != nil {
				return mutationReply{}, insertErr
			}
			publishedTeamID = &teamID
		}
		if ch.mode == "ranked" {
			if !hasRank {
				if _, insertErr := tx.ExecContext(ctx,
					"INSERT INTO tower_ranks (account_id, playthrough_id, competition_ruleset, rank, updated_at) VALUES (?, ?, ?, ?, ?)",
					p.accountID, ch.playthroughID, ch.competitionRuleset, newRank, now); insertErr != nil {
					return mutationReply{}, insertErr
				}
			} else if _, updateErr := tx.ExecContext(ctx,
				"UPDATE tower_ranks SET rank = ?, updated_at = ? WHERE account_id = ? AND playthrough_id = ? AND competition_ruleset = ?",
				newRank, now, p.accountID, ch.playthroughID, ch.competitionRuleset); updateErr != nil {
				return mutationReply{}, updateErr
			}
		}
		result := towerResultResponse{
			ChallengeID: ch.id, CompetitionRuleset: ch.competitionRuleset, Wins: wins, OldRank: oldRank, NewRank: newRank,
			PublishedTeamID: publishedTeamID, CompletedAt: formatUnix(now),
		}
		resultBody, encErr := encodeReply(result)
		if encErr != nil {
			return mutationReply{}, encErr
		}
		resultJSON := string(bytes.TrimSpace(resultBody))
		resultSum := sha256.Sum256([]byte(resultJSON))
		var publishedValue sql.NullString
		if publishedTeamID != nil {
			publishedValue = sql.NullString{String: *publishedTeamID, Valid: true}
		}
		if _, updateErr := tx.ExecContext(ctx,
			`UPDATE tower_challenges
			 SET state = 'completed', terminal_at = ?, result_json = ?, result_sha256 = ?,
			     result_hash = ?, result_key = ?, published_team_id = ?
			 WHERE id = ? AND state = 'open'`,
			now, resultJSON, hex.EncodeToString(resultSum[:]), requestHash[:], key, publishedValue, ch.id); updateErr != nil {
			return mutationReply{}, updateErr
		}
		// Terminal growth was pre-reserved at creation: the result
		// and its optional team commit without a new discretionary
		// quota or physical-reserve refusal.
		return mutationReply{status: http.StatusOK, body: resultBody}, nil
	})
	s.writeMutationReply(w, r, reply, writeErr)
}
