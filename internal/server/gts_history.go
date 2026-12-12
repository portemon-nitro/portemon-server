package server

import (
	"bytes"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
)

// --- unified transfer history ---

// Decision carries the stored bytes verbatim: for GTS entries
// that is the canonical encoded outcome whose digest the
// operation row retains, never a decode/re-encode round trip
// through an untyped tree.
type gtsTransferEntryWire struct {
	Kind              string         `json:"kind"`
	ResultingTradeSeq string         `json:"resulting_trade_seq"`
	Decision          jsontext.Value `json:"decision"`
}

type gtsTransfersResponse struct {
	Entries         []gtsTransferEntryWire `json:"entries"`
	CurrentTradeSeq string                 `json:"current_trade_seq"`
	ActiveTradeID   *string                `json:"active_trade_id"`
	GTSState        *gtsStateWire          `json:"gts_state"`
	// AttemptGeneration is the playthrough's current GTS
	// attempt generation, read with the head before escrow.
	AttemptGeneration string  `json:"attempt_generation"`
	NextAfter         *string `json:"next_after"`
}

func (s *Server) listGTSTransfers(w http.ResponseWriter, r *http.Request, playthroughID string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	if !s.acquireDownloadSlot(w, r) {
		return
	}
	defer s.releaseDownloadSlot()
	if !canonicalUUID(playthroughID) {
		s.writeError(w, r, invalidRequest("playthrough_id must be a canonical UUID"))
		return
	}
	values := r.URL.Query()
	for key := range values {
		if key != "after" && key != "limit" {
			s.writeError(w, r, invalidRequest("unknown history parameter"))
			return
		}
	}
	after := int64(0)
	if _, present := values["after"]; present {
		parsed, valid := parseDecimalString(values.Get("after"))
		if !valid {
			s.writeError(w, r, invalidRequest("after must be a canonical decimal string"))
			return
		}
		after = parsed
	}
	limit := int64(50)
	if _, present := values["limit"]; present {
		parsed, valid := parseDecimalString(values.Get("limit"))
		if !valid || parsed < 1 || parsed > 50 {
			s.writeError(w, r, invalidRequest("limit must be between 1 and 50"))
			return
		}
		limit = parsed
	}
	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		s.log.Error("list transfer history failed",
			slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	// The history page is computed inside one coherent read
	// transaction and detached from it: the transaction ends
	// before anything is written, so response delivery never
	// extends the single-connection transaction.
	out, apiErr := func() (gtsTransfersResponse, *apiError) {
		defer func() { _ = tx.Rollback() }()
		var currentSeq, generation int64
		var active sql.NullString
		err = tx.QueryRowContext(ctx,
			"SELECT trade_seq, active_trade_id, gts_attempt_generation FROM playthroughs WHERE account_id = ? AND playthrough_id = ?",
			p.accountID, playthroughID).Scan(&currentSeq, &active, &generation)
		if errors.Is(err, sql.ErrNoRows) {
			return gtsTransfersResponse{}, notFoundError()
		}
		if err != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		// Scalar aggregate over the union proves the merged
		// history is exactly 1..currentSeq (an empty history is
		// valid when the head is 0): both the row count and the
		// distinct-sequence count must equal the head, with min 1
		// and max the head. UNION ALL (never UNION) keeps
		// cross-domain duplicates visible to COUNT DISTINCT
		// instead of collapsing them: a gap, a duplicate with a
		// compensating count, or an entry beyond the head all
		// fail this proof and close the read unavailable.
		var entryCount, distinctCount, minSeq, maxSeq int64
		err = tx.QueryRowContext(ctx,
			`SELECT COUNT(*), COUNT(DISTINCT seq), COALESCE(MIN(seq), 0), COALESCE(MAX(seq), 0)
			 FROM (
				SELECT resulting_trade_seq AS seq FROM trade_participants
				 WHERE account_id = ? AND playthrough_id = ? AND resulting_trade_seq IS NOT NULL
				UNION ALL
				SELECT resulting_seq AS seq FROM gts_operations
				 WHERE account_id = ? AND playthrough_id = ? AND resulting_seq IS NOT NULL)`,
			p.accountID, playthroughID, p.accountID, playthroughID).
			Scan(&entryCount, &distinctCount, &minSeq, &maxSeq)
		if err != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		if entryCount != currentSeq || distinctCount != currentSeq ||
			(currentSeq > 0 && (minSeq != 1 || maxSeq != currentSeq)) {
			s.log.Error("transfer history sequence conflict",
				slog.String("request_id", requestIDFrom(r)),
				slog.String("error", fmt.Sprintf("history count=%d distinct=%d min=%d max=%d for head %d",
					entryCount, distinctCount, minSeq, maxSeq, currentSeq)))
			return gtsTransfersResponse{}, unavailableError()
		}
		// One ordered, bounded page of identities from the same
		// union: each branch is limited on its indexed sequence
		// (the first `limit` candidates per domain always suffice
		// for the first `limit` merged entries) and the outer
		// LIMIT bounds the page. Decision payloads are fetched
		// below only for entries this page actually emits.
		type transferRef struct {
			seq   int64
			kind  string
			refID string
		}
		rows, err := tx.QueryContext(ctx,
			`SELECT seq, kind, ref_id FROM (
				SELECT seq, kind, ref_id FROM (
					SELECT resulting_trade_seq AS seq, 'direct_trade' AS kind, trade_id AS ref_id
					 FROM trade_participants
					 WHERE account_id = ? AND playthrough_id = ? AND resulting_trade_seq IS NOT NULL AND resulting_trade_seq > ?
					 ORDER BY resulting_trade_seq ASC LIMIT ?)
				UNION ALL
				SELECT seq, kind, ref_id FROM (
					SELECT resulting_seq AS seq, 'gts_' || kind AS kind, id AS ref_id
					 FROM gts_operations
					 WHERE account_id = ? AND playthrough_id = ? AND resulting_seq IS NOT NULL AND resulting_seq > ?
					 ORDER BY resulting_seq ASC LIMIT ?))
			 ORDER BY seq ASC LIMIT ?`,
			p.accountID, playthroughID, after, limit,
			p.accountID, playthroughID, after, limit,
			limit)
		if err != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		var refs []transferRef
		var scanErr error
		for rows.Next() {
			var ref transferRef
			if scanErr = rows.Scan(&ref.seq, &ref.kind, &ref.refID); scanErr != nil {
				break
			}
			refs = append(refs, ref)
		}
		rowErr := rows.Err()
		_ = rows.Close()
		if scanErr != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", scanErr.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		if rowErr != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", rowErr.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		stateInfo, stateFound, stateErr := gtsStateTx(ctx, tx, p.accountID, playthroughID, s.meta.RecoveryEpoch)
		if stateErr != nil {
			s.log.Error("list transfer history failed",
				slog.String("request_id", requestIDFrom(r)), slog.String("error", stateErr.Error()))
			return gtsTransfersResponse{}, unavailableError()
		}
		out := gtsTransfersResponse{
			Entries:           []gtsTransferEntryWire{},
			CurrentTradeSeq:   strconv.FormatInt(currentSeq, 10),
			AttemptGeneration: strconv.FormatInt(generation, 10),
		}
		if active.Valid {
			value := active.String
			out.ActiveTradeID = &value
		}
		if stateFound {
			out.GTSState = &gtsStateWire{ListingID: stateInfo.ListingID, State: stateInfo.State, CreationEpoch: stateInfo.CreationEpoch}
		}
		// Empty-page envelopes are measured once, with and without
		// a reserved cursor (the largest decimal next_after). Each
		// entry is encoded once for its size below -- the GTS
		// stored-decision decode, canonical re-encode, and digest
		// check stay per entry -- and the page itself is encoded
		// only by the final writeJSON below.
		withCursor := out
		withCursor.NextAfter = decimalStringPtr(9223372036854775807)
		accumulator := pageEntryAccumulator{envelopes: measurePageEnvelopes(out, withCursor)}
		var lastIncluded *int64
		hasMore := false
		// The aggregate proof above establishes contiguity; the
		// page assertion re-checks it cheaply at the point of
		// emission so a gap or duplicate can never be emitted
		// silently even if the proof is later changed.
		expectedSeq := after + 1
		for _, ref := range refs {
			if ref.seq != expectedSeq {
				s.log.Error("transfer history sequence conflict",
					slog.String("request_id", requestIDFrom(r)),
					slog.String("error", fmt.Sprintf("history page sequence %d, want %d", ref.seq, expectedSeq)))
				return gtsTransfersResponse{}, unavailableError()
			}
			expectedSeq++
			var decisionValue jsontext.Value
			if ref.kind == "direct_trade" {
				trade, loadErr := loadTradeWithCols(ctx, tx, ref.refID, false)
				if loadErr != nil {
					s.log.Error("list transfer history failed",
						slog.String("request_id", requestIDFrom(r)), slog.String("error", loadErr.Error()))
					return gtsTransfersResponse{}, unavailableError()
				}
				summaryBody, encErr := encodeReply(buildTradeSummary(trade, p.accountID, s.meta.RecoveryEpoch))
				if encErr != nil {
					s.log.Error("list transfer history failed",
						slog.String("request_id", requestIDFrom(r)), slog.String("error", encErr.Error()))
					return gtsTransfersResponse{}, unavailableError()
				}
				decisionValue = jsontext.Value(bytes.TrimSpace(summaryBody))
			} else {
				// Fetch the decision only for an entry this page
				// may emit, and verify it is the row the identity
				// page named.
				var kind string
				var decision []byte
				var decisionSHA []byte
				loadErr := tx.QueryRowContext(ctx,
					"SELECT kind, decision, decision_sha256 FROM gts_operations WHERE id = ?", ref.refID).Scan(&kind, &decision, &decisionSHA)
				if loadErr != nil {
					s.log.Error("list transfer history failed",
						slog.String("request_id", requestIDFrom(r)), slog.String("error", loadErr.Error()))
					return gtsTransfersResponse{}, unavailableError()
				}
				if "gts_"+kind != ref.kind {
					s.log.Error("transfer history kind conflict",
						slog.String("request_id", requestIDFrom(r)),
						slog.String("error", fmt.Sprintf("operation %s kind %s, want %s", ref.refID, kind, ref.kind)))
					return gtsTransfersResponse{}, unavailableError()
				}
				// Verify the stored bytes are exactly the
				// canonical encoding of the typed decision and
				// match the retained digest, then embed the
				// stored bytes themselves as raw JSON.
				var decoded gtsOutcomeWire
				if err := json.Unmarshal(decision, &decoded, json.RejectUnknownMembers(true)); err != nil {
					s.log.Error("list transfer history failed",
						slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
					return gtsTransfersResponse{}, unavailableError()
				}
				canonical, digestHex, encErr := encodeGTSOutcome(decoded)
				if encErr != nil || !bytes.Equal(bytes.TrimSpace(canonical), bytes.TrimSpace(decision)) || digestHex != hex.EncodeToString(decisionSHA) {
					s.log.Error("transfer history decision digest conflict",
						slog.String("request_id", requestIDFrom(r)),
						slog.String("error", fmt.Sprintf("operation %s decision does not match its canonical encoding/digest", ref.refID)))
					return gtsTransfersResponse{}, unavailableError()
				}
				decisionValue = jsontext.Value(bytes.TrimSpace(decision))
			}
			entry := gtsTransferEntryWire{
				Kind:              ref.kind,
				ResultingTradeSeq: strconv.FormatInt(ref.seq, 10),
				Decision:          decisionValue,
			}
			entrySize := encodedEntrySize(entry)
			if !accumulator.accepts(entrySize, ref.seq < currentSeq) {
				hasMore = true
				break
			}
			out.Entries = append(out.Entries, entry)
			accumulator.add(entrySize)
			seqCopy := ref.seq
			lastIncluded = &seqCopy
		}
		if lastIncluded != nil && *lastIncluded < currentSeq {
			hasMore = true
		}
		if hasMore && len(out.Entries) > 0 && lastIncluded != nil {
			out.NextAfter = decimalStringPtr(*lastIncluded)
		}
		return out, nil
	}()
	if apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}
