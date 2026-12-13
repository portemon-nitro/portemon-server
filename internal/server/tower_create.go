package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// --- challenge creation ---

type towerCreateRequest struct {
	ChallengeID           *string  `json:"challenge_id"`
	GameID                *string  `json:"game_id"`
	Rank                  *int     `json:"rank"`
	Room                  *int     `json:"room"`
	Mode                  *string  `json:"mode"`
	CompetitionRuleset    *string  `json:"competition_ruleset"`
	SupportedCapabilities []string `json:"supported_capabilities"`
}

type towerCandidate struct {
	id        string
	ownerID   string
	profile   publicTrainerProfile
	team      towerTeamRecord
	teamSHA   string
	orderHash [32]byte
}

func towerCandidatesTx(ctx context.Context, tx *sql.Tx, challengeID, excludeAccount string, rank, room int, now int64, competitionRuleset string, supported []string) ([]towerCandidate, error) {
	supportedJSON, err := json.Marshal(supported)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT t.id, t.owner_account_id
		 FROM tower_teams t
		 JOIN account_moderation m ON m.account_id = t.owner_account_id AND m.banned_at IS NULL
		 WHERE t.competition_ruleset = ? AND t.rank = ? AND t.room = ? AND t.expires_at > ? AND t.owner_account_id <> ?
		 AND NOT EXISTS (SELECT 1 FROM json_each(t.required_capabilities_json) AS req
		    WHERE NOT EXISTS (SELECT 1 FROM json_each(?) AS have WHERE have.value = req.value COLLATE BINARY))
		 ORDER BY t.created_at DESC, t.id DESC LIMIT ?`,
		competitionRuleset, rank, room, now, excludeAccount, string(supportedJSON), towerCandidateBound)
	if err != nil {
		return nil, err
	}
	var candidates []towerCandidate
	seenOwners := map[string]bool{}
	for rows.Next() {
		var cand towerCandidate
		if scanErr := rows.Scan(&cand.id, &cand.ownerID); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		if seenOwners[cand.ownerID] {
			continue
		}
		seenOwners[cand.ownerID] = true
		cand.orderHash = sha256.Sum256([]byte(challengeID + "\x00" + cand.id))
		candidates = append(candidates, cand)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	sort.Slice(candidates, func(i, j int) bool {
		if cmp := bytes.Compare(candidates[i].orderHash[:], candidates[j].orderHash[:]); cmp != 0 {
			return cmp < 0
		}
		return candidates[i].id < candidates[j].id
	})
	if len(candidates) > 7 {
		candidates = candidates[:7]
	}
	if len(candidates) == 0 {
		return candidates, nil
	}
	marks := make([]string, len(candidates))
	args := make([]any, len(candidates))
	for i, cand := range candidates {
		marks[i] = "?"
		args[i] = cand.id
	}
	type teamDetail struct {
		profileJSON  string
		teamJSON     string
		teamSHA      string
		requiredJSON string
	}
	detailByID := map[string]teamDetail{}
	rows, err = tx.QueryContext(ctx,
		"SELECT id, profile_json, team_json, team_sha256, required_capabilities_json FROM tower_teams WHERE id IN ("+
			strings.Join(marks, ",")+")", args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		var detail teamDetail
		if scanErr := rows.Scan(&id, &detail.profileJSON, &detail.teamJSON, &detail.teamSHA, &detail.requiredJSON); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		detailByID[id] = detail
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for i := range candidates {
		detail, ok := detailByID[candidates[i].id]
		if !ok {
			return nil, sql.ErrNoRows
		}
		if err := json.Unmarshal([]byte(detail.profileJSON), &candidates[i].profile, json.RejectUnknownMembers(true)); err != nil {
			return nil, err
		}
		var teamInput towerTeamInput
		if err := json.Unmarshal([]byte(detail.teamJSON), &teamInput, json.RejectUnknownMembers(true)); err != nil {
			return nil, err
		}
		team, teamErr := validateTowerTeam(&teamInput)
		if teamErr != nil {
			return nil, teamErr
		}
		teamSum := sha256.Sum256([]byte(detail.teamJSON))
		if hex.EncodeToString(teamSum[:]) != detail.teamSHA {
			return nil, fmt.Errorf("stored tower team %s digest mismatch", candidates[i].id)
		}
		requiredJSON, reqErr := json.Marshal(team.RequiredCapabilities)
		if reqErr != nil {
			return nil, reqErr
		}
		if string(requiredJSON) != detail.requiredJSON {
			return nil, fmt.Errorf("stored tower team %s capability projection mismatch", candidates[i].id)
		}
		if !capabilitiesContain(supported, team.RequiredCapabilities) {
			return nil, fmt.Errorf("stored tower team %s violates its capability projection", candidates[i].id)
		}
		candidates[i].team = team
		candidates[i].teamSHA = detail.teamSHA
	}
	return candidates, nil
}

func (s *Server) createTowerChallenge(w http.ResponseWriter, r *http.Request, playthroughID string) {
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
	var req towerCreateRequest
	if err := decodeJSONBytes(rawBody, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.ChallengeID == nil || req.GameID == nil || req.Rank == nil || req.Room == nil || req.Mode == nil || req.CompetitionRuleset == nil {
		s.writeError(w, r, invalidRequest("all challenge fields are required"))
		return
	}
	if !validOnlineIdentifier(*req.CompetitionRuleset) {
		s.writeError(w, r, invalidRequest("competition_ruleset is invalid"))
		return
	}
	supported, supportedErr := validateCapabilitySet(req.SupportedCapabilities, maxCapabilities)
	if supportedErr != nil {
		s.writeError(w, r, supportedErr)
		return
	}
	if !canonicalUUID(*req.ChallengeID) {
		s.writeError(w, r, invalidRequest("challenge_id must be a canonical UUID"))
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if key != *req.ChallengeID {
		s.writeError(w, r, invalidRequest("challenge_id must equal the idempotency key"))
		return
	}
	if !supportedGames[*req.GameID] {
		s.writeError(w, r, invalidRequest("game_id is not supported"))
		return
	}
	if *req.Rank < 1 || *req.Rank > 10 || *req.Room < 1 || *req.Room > 50 {
		s.writeError(w, r, invalidRequest("rank and room are out of range"))
		return
	}
	if *req.Mode != "ranked" && *req.Mode != "practice" {
		s.writeError(w, r, invalidRequest("mode is not supported"))
		return
	}
	challengeID := *req.ChallengeID
	rank := *req.Rank
	room := *req.Room
	mode := *req.Mode
	competitionRuleset := *req.CompetitionRuleset
	// Request identity is the exact original body bytes, as for
	// every other mutation: a retry with reordered JSON members
	// is a different request, not a replay. Canonical encoding is
	// reserved for the frozen snapshot and stored result.
	requestHash := sha256.Sum256(rawBody)
	reply, writeErr := s.writeOnce(r.Context(), p, http.MethodPost, r.URL.Path, key, rawBody, receiptDomainOwned, func(tx *sql.Tx) (mutationReply, error) {
		ctx := r.Context()
		now := s.now().Unix()
		existing, found, loadErr := loadTowerChallengeTx(ctx, tx, challengeID)
		if loadErr != nil {
			return mutationReply{}, loadErr
		}
		if found {
			if existing.accountID != p.accountID {
				return mutationReply{}, notFoundError()
			}
			if existing.playthroughID != playthroughID {
				return mutationReply{}, conflictError("idempotency_conflict", "challenge_id was already used for a different playthrough")
			}
			if !bytes.Equal(existing.requestHash, requestHash[:]) {
				return mutationReply{}, conflictError("idempotency_conflict", "challenge_id was already used with different request bytes")
			}
			if existing.state == "open" && existing.creationEpoch != s.meta.RecoveryEpoch {
				return mutationReply{}, towerIndeterminateError()
			}
			resp, respErr := towerResponseFromRow(existing, now, s.meta.RecoveryEpoch)
			if respErr != nil {
				return mutationReply{}, respErr
			}
			body, encErr := encodeReply(resp)
			if encErr != nil {
				return mutationReply{}, encErr
			}
			return mutationReply{status: http.StatusOK, body: body}, nil
		}
		var deleted int
		deletedErr := tx.QueryRowContext(ctx,
			"SELECT deleted FROM save_heads WHERE account_id = ? AND save_id = ?",
			p.accountID, playthroughID).Scan(&deleted)
		if deletedErr != nil && !errors.Is(deletedErr, sql.ErrNoRows) {
			return mutationReply{}, deletedErr
		}
		if deletedErr == nil && deleted == 1 {
			return mutationReply{}, conflictError("save_deleted", "save has been deleted")
		}
		if ensureErr := s.ensurePlaythroughTx(ctx, tx, p.accountID, playthroughID); ensureErr != nil {
			return mutationReply{}, ensureErr
		}
		if expireErr := towerExpireOpenTx(ctx, tx, p.accountID, playthroughID, now, s.meta.RecoveryEpoch); expireErr != nil {
			return mutationReply{}, expireErr
		}
		var activeCount, retainedCount int
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM tower_challenges WHERE account_id = ? AND playthrough_id = ? AND state = 'open'",
			p.accountID, playthroughID).Scan(&activeCount); err != nil {
			return mutationReply{}, err
		}
		if activeCount > 0 {
			return mutationReply{}, conflictError("tower_challenge_active", "a tower challenge is already open for this playthrough")
		}
		// Per-account active cap across all playthroughs, using
		// the same effective-state rule as discovery: current-
		// epoch open rows count only before expiry; old-epoch
		// open rows always count while indeterminate. Known-ID
		// replay above precedes this check, so it stays possible
		// at the cap.
		var accountActive int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM tower_challenges
			 WHERE account_id = ? AND state = 'open' AND (creation_epoch <> ? OR expires_at > ?)`,
			p.accountID, s.meta.RecoveryEpoch, now).Scan(&accountActive); err != nil {
			return mutationReply{}, err
		}
		if accountActive >= towerMaxActiveChallenges {
			return mutationReply{}, quotaError("active tower challenge limit reached")
		}
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM tower_challenges WHERE account_id = ?",
			p.accountID).Scan(&retainedCount); err != nil {
			return mutationReply{}, err
		}
		if retainedCount >= towerMaxRetained {
			return mutationReply{}, quotaError("tower challenge retention limit reached")
		}
		currentRank, hasRank, rankErr := towerRankTx(ctx, tx, p.accountID, playthroughID, competitionRuleset)
		if rankErr != nil {
			return mutationReply{}, rankErr
		}
		if mode == "ranked" && rank != currentRank {
			return mutationReply{}, conflictError("tower_rank_changed", "ranked room does not match the current rank")
		}
		candidates, candErr := towerCandidatesTx(ctx, tx, challengeID, p.accountID, rank, room, now, competitionRuleset, supported)
		if candErr != nil {
			return mutationReply{}, candErr
		}
		snap := towerSnapshot{ChallengeID: challengeID, Rank: rank, Room: room, Mode: mode, CompetitionRuleset: competitionRuleset, SupportedCapabilities: supported, Entries: []towerRoomEntry{}}
		for _, cand := range candidates {
			teamID := cand.id
			profile := cand.profile
			team := cand.team
			teamSHA := cand.teamSHA
			snap.Entries = append(snap.Entries, towerRoomEntry{
				Kind: "published", TeamID: &teamID, Profile: &profile, Team: &team, TeamSHA256: &teamSHA,
			})
		}
		for sample := 0; len(snap.Entries) < 7; sample++ {
			index := sample
			snap.Entries = append(snap.Entries, towerRoomEntry{Kind: "sample", SampleIndex: &index})
		}
		snapshotBytes, encErr := json.Marshal(towerFrozenEntries{CompetitionRuleset: competitionRuleset, SupportedCapabilities: supported, Entries: snap.Entries})
		if encErr != nil {
			return mutationReply{}, encErr
		}
		if len(snapshotBytes) > towerSnapshotMaxBytes {
			return mutationReply{}, payloadTooLargeError()
		}
		digestSum := sha256.Sum256(snapshotBytes)
		digest := hex.EncodeToString(digestSum[:])
		headroom := int64(len(snapshotBytes)) + metadataGrowthHeadroom
		if reserveErr := s.checkPhysicalReserveFor(headroom); reserveErr != nil {
			return mutationReply{}, reserveErr
		}
		if !hasRank {
			if _, insertErr := tx.ExecContext(ctx,
				"INSERT INTO tower_ranks (account_id, playthrough_id, competition_ruleset, rank, updated_at) VALUES (?, ?, ?, 1, ?)",
				p.accountID, playthroughID, competitionRuleset, now); insertErr != nil {
				return mutationReply{}, insertErr
			}
		}
		expiresAt := now + towerChallengeLifetime
		if _, insertErr := tx.ExecContext(ctx,
			`INSERT INTO tower_challenges
			 (id, account_id, playthrough_id, competition_ruleset, creation_epoch, rank, room, mode, state, request_hash,
			  snapshot, snapshot_sha256, created_at, expires_at, terminal_at, result_json, result_sha256,
			  result_hash, result_key, published_team_id)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'open', ?, ?, ?, ?, ?, NULL, NULL, NULL, NULL, NULL, NULL)`,
			challengeID, p.accountID, playthroughID, competitionRuleset, s.meta.RecoveryEpoch, rank, room, mode,
			requestHash[:], snapshotBytes, digest, now, expiresAt); insertErr != nil {
			return mutationReply{}, insertErr
		}
		resp := towerResponseFromSnapshot(playthroughID, snap, digest, "open", s.meta.RecoveryEpoch, now, expiresAt, false)
		body, encErr := encodeReply(resp)
		if encErr != nil {
			return mutationReply{}, encErr
		}
		// writeOnce owns admission: a newDomainWrite must fit
		// both logical budgets (no receipt row is stored; this
		// domain row is the binding).
		return mutationReply{status: http.StatusCreated, body: body, newDomainWrite: true}, nil
	})
	s.writeMutationReply(w, r, reply, writeErr)
}
