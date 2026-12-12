package server

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
)

// --- history ---

type tradeHistoryWire struct {
	Trades          []tradeSummaryWire `json:"trades"`
	CurrentTradeSeq string             `json:"current_trade_seq"`
	ActiveTradeID   *string            `json:"active_trade_id"`
	NextAfter       *string            `json:"next_after"`
}

func (s *Server) listTradeHistory(w http.ResponseWriter, r *http.Request, playthroughID string) {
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
	// One coherent read snapshot: the head, the GTS
	// compatibility fence, the page identities, and every loaded
	// summary describe the same committed state. A first GTS
	// commit therefore yields either the complete pre-GTS page
	// or the explicit protocol-required refusal, never a page
	// whose head straddles the commit. The transaction ends
	// before any response bytes are written.
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		s.log.Error("list trade history failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	out, apiErr := func() (tradeHistoryWire, *apiError) {
		defer func() { _ = tx.Rollback() }()
		unavailable := func(op string, cause error) (tradeHistoryWire, *apiError) {
			s.log.Error("list trade history failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", op+": "+cause.Error()))
			return tradeHistoryWire{}, unavailableError()
		}
		var currentSeq int64
		var active sql.NullString
		err := tx.QueryRowContext(ctx,
			"SELECT trade_seq, active_trade_id FROM playthroughs WHERE account_id = ? AND playthrough_id = ?",
			p.accountID, playthroughID).Scan(&currentSeq, &active)
		if errors.Is(err, sql.ErrNoRows) {
			return tradeHistoryWire{}, notFoundError()
		}
		if err != nil {
			return unavailable("read trade head", err)
		}
		// The legacy view can only speak for synchronous history. Once
		// this playthrough has committed asynchronous operations (or
		// an indeterminate listing awaiting reconciliation), the
		// unified transfer history is the complete record.
		var gtsOps int
		if err := tx.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM gts_operations WHERE account_id = ? AND playthrough_id = ? AND resulting_seq IS NOT NULL",
			p.accountID, playthroughID).Scan(&gtsOps); err != nil {
			return unavailable("check exchange operations", err)
		}
		gtsState, gtsFound, gtsStateErr := gtsStateTx(ctx, tx, p.accountID, playthroughID, s.meta.RecoveryEpoch)
		if gtsStateErr != nil {
			return unavailable("check exchange state", gtsStateErr)
		}
		if gtsOps > 0 || (gtsFound && gtsState.State == gtsStateIndeterminate) {
			return tradeHistoryWire{}, conflictError("transfer_protocol_required", "transfer history requires the unified transfer protocol")
		}
		rows, err := tx.QueryContext(ctx,
			`SELECT p.trade_id FROM trade_participants p
			 WHERE p.account_id = ? AND p.playthrough_id = ? AND p.resulting_trade_seq IS NOT NULL AND p.resulting_trade_seq > ?
			 ORDER BY p.resulting_trade_seq ASC LIMIT ?`,
			p.accountID, playthroughID, after, limit+1)
		if err != nil {
			return unavailable("query trade history", err)
		}
		var ids []string
		for rows.Next() {
			var id string
			if scanErr := rows.Scan(&id); scanErr != nil {
				_ = rows.Close()
				return unavailable("scan trade history", scanErr)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return unavailable("query trade history", err)
		}
		if err := rows.Close(); err != nil {
			return unavailable("query trade history", err)
		}
		out := tradeHistoryWire{
			Trades:          []tradeSummaryWire{},
			CurrentTradeSeq: strconv.FormatInt(currentSeq, 10),
		}
		if active.Valid {
			v := active.String
			out.ActiveTradeID = &v
		}
		// Empty-page envelopes are measured once, with and without
		// a reserved cursor. A cursor is reserved in the accounting
		// whenever further entries remain beyond the candidate, so
		// the byte cap holds for the final body including next_after.
		// Each entry is encoded once for its size; the page itself is
		// encoded only by the final writeJSON below.
		withCursor := out
		withCursor.NextAfter = decimalStringPtr(9223372036854775807)
		accumulator := pageEntryAccumulator{envelopes: measurePageEnvelopes(out, withCursor)}
		hasMore := len(ids) > int(limit)
		var lastIncludedSeq *int64
		for idx, id := range ids {
			if int64(len(out.Trades)) >= limit {
				break
			}
			trade, loadErr := loadTradeWithCols(ctx, tx, id, false)
			if loadErr != nil {
				return unavailable("load trade", loadErr)
			}
			summary := buildTradeSummary(trade, p.accountID, s.meta.RecoveryEpoch)
			entrySize := encodedEntrySize(summary)
			if !accumulator.accepts(entrySize, idx < len(ids)-1) {
				hasMore = true
				break
			}
			out.Trades = append(out.Trades, summary)
			accumulator.add(entrySize)
			// The cursor comes from the checkpoint already loaded for
			// this page; do not reload the last trade to rediscover it.
			if own, _ := trade.participantByAccount(p.accountID); own != nil && own.resultingTradeSeq != nil {
				seq := *own.resultingTradeSeq
				lastIncludedSeq = &seq
			}
		}
		if len(out.Trades) < len(ids) && int64(len(out.Trades)) < limit {
			// Trimmed by the encoded-size bound.
			hasMore = true
		}
		if hasMore && len(out.Trades) > 0 && lastIncludedSeq != nil {
			out.NextAfter = decimalStringPtr(*lastIncludedSeq)
		}
		return out, nil
	}()
	if apiErr != nil {
		s.writeError(w, r, apiErr)
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

// --- capped page accounting ---

// pageEnvelopeSizes holds the encoded lengths (including the
// trailing newline added by encodeReply) of an empty history
// page, with and without a reserved next_after cursor. Measuring
// the envelope once lets a page's exact encoded size be derived
// by summing the entries already accepted into it plus the
// separating commas, instead of re-encoding the whole candidate
// page for every entry.
type pageEnvelopeSizes struct {
	withoutCursor int
	withCursor    int
}

// measurePageEnvelopes encodes each empty-page envelope once. An
// encoding failure leaves the over-limit sentinel, matching the
// former per-candidate measurement failure for every entry past
// the first.
func measurePageEnvelopes(withoutCursor, withCursor any) pageEnvelopeSizes {
	sizes := pageEnvelopeSizes{
		withoutCursor: int(maxOutcomeBodyLimit) + 1,
		withCursor:    int(maxOutcomeBodyLimit) + 1,
	}
	if body, err := encodeReply(withoutCursor); err == nil {
		sizes.withoutCursor = len(body)
	}
	if body, err := encodeReply(withCursor); err == nil {
		sizes.withCursor = len(body)
	}
	return sizes
}

// encodedEntrySize returns the encoded length of one entry as it
// appears embedded in a page array: encodeReply's trailing newline
// is not part of the embedded entry. An encoding failure returns
// the over-limit sentinel, matching the former measurement.
func encodedEntrySize(v any) int {
	body, err := encodeReply(v)
	if err != nil {
		return int(maxOutcomeBodyLimit) + 1
	}
	return len(body) - 1
}

// pageEntryAccumulator tracks the accepted entries of one capped
// page so the next candidate's exact encoded size is the envelope
// plus every accepted entry plus this candidate, plus the commas
// between entries.
type pageEntryAccumulator struct {
	envelopes  pageEnvelopeSizes
	entryBytes int
	included   int
}

func (a *pageEntryAccumulator) candidateSize(entryBytes int, includeCursor bool) int {
	envelope := a.envelopes.withoutCursor
	if includeCursor {
		envelope = a.envelopes.withCursor
	}
	// The envelope already holds the array brackets and trailing
	// newline; a candidate of included+1 entries adds included
	// separating commas.
	return envelope + a.entryBytes + entryBytes + a.included
}

// accepts reports whether the candidate fits under the body cap.
// The first entry is always accepted, as the former measurement
// checks only applied once a page already held an entry.
func (a *pageEntryAccumulator) accepts(entryBytes int, includeCursor bool) bool {
	return a.included == 0 || a.candidateSize(entryBytes, includeCursor) <= int(maxOutcomeBodyLimit)
}

func (a *pageEntryAccumulator) add(entryBytes int) {
	a.entryBytes += entryBytes
	a.included++
}
