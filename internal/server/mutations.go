package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/portemon-nitro/portemon-server/internal/store"
)

// mutationReply is an already-encoded successful response. For
// operations whose durable domain record owns the response, the
// stored receipt is only a compact hash binding (see writeOnce);
// credential-bearing replies never use this path.
type mutationReply struct {
	status int
	body   []byte
}

const receiptRetention = 7 * 24 * time.Hour

// mutationReceiptChargeBytes is the fixed logical charge of one
// receipt row, on top of any stored response bytes, in the shared
// account and aggregate budgets (see domainChargesTx).
const mutationReceiptChargeBytes = 4096

// receiptMode selects how writeOnce makes a mutation idempotent.
// The distinction is ownership, made explicit at every call site:
// a durable row is not by itself an immutable decision for the
// current request, so replay-without-stored-bytes is only sound
// when fn resolves reading an already-committed immutable
// decision, never when it would re-execute a new effect.
type receiptMode int

const (
	// receiptFull stores the bounded response body with the
	// request-hash binding. A retry replays the stored reply
	// without running fn; the same key with different bytes
	// always conflicts. Mandatory for small mutable operations
	// (Geonet, rankings, terminal marks/deletion) whose response
	// is tiny and whose effect must never re-run on a retry.
	receiptFull receiptMode = iota
	// receiptDomainOwned is for operations whose own durable row
	// is the immutable decision for this request identity and
	// binds the owner and exact request hash (a terminal
	// publication row, a gift entitlement, a tower challenge /
	// result / abandon record): fn re-derives the reply from
	// that record and must be inert when the decision already
	// exists. The receipt row keeps only the hash binding, with
	// no response body, so a known replay never needs new
	// storage; when quota or reserve refusal blocks the compact
	// row, the reply still commits because the domain row itself
	// carries the binding. Any other admission failure (a real
	// database error) aborts the transaction.
	receiptDomainOwned
	// receiptReclamation is a full receipt for a
	// storage-releasing operation (save deletion). Admission
	// uses the small emergency reserve instead of the
	// discretionary floor, and a deletion that genuinely reduces
	// logical usage is admitted even when the account or
	// aggregate is already over its normal budget, so reclaiming
	// storage stays possible exactly when it is needed.
	receiptReclamation
)

// writeOnce runs fn inside one transaction together with its durable
// receipt. A repeated request with the same scope, key, and exact
// body replays the stored reply (receiptFull/receiptReclamation) or
// re-derives it from the immutable domain record (receiptDomainOwned);
// the same key with different bytes conflicts. Receipts older than
// the retention window are treated as absent at lookup, so the
// underlying guards decide instead.
func (s *Server) writeOnce(ctx context.Context, p principal, method, path, key string, rawBody []byte, mode receiptMode, fn func(*sql.Tx) (mutationReply, error)) (mutationReply, error) {
	if !canonicalUUID(key) {
		return mutationReply{}, invalidRequest("idempotency key must be a canonical UUID")
	}
	requestHash := sha256.Sum256(rawBody)
	var reply mutationReply
	err := store.Write(ctx, s.db, func(tx *sql.Tx) error {
		// Credential validity is a condition of this transaction,
		// checked before receipt lookup: a device revoked after
		// request-start authentication neither mutates nor replays.
		if err := requireDeviceValidTx(ctx, tx, p, s.meta.RecoveryEpoch); err != nil {
			return err
		}
		now := time.Now().Unix()
		cutoff := now - int64(receiptRetention/time.Second)
		var storedHash []byte
		var storedStatus int
		var storedBody []byte
		var storedCreated int64
		err := tx.QueryRowContext(ctx,
			`SELECT request_hash, status, response, created_at FROM mutation_receipts
			 WHERE account_id = ? AND device_id = ? AND method = ? AND path = ? AND "key" = ?`,
			p.accountID, p.deviceID, method, path, key).Scan(&storedHash, &storedStatus, &storedBody, &storedCreated)
		// bindingSeen records that a fresh receipt row already
		// binds this key to these exact bytes. For domain-owned
		// operations the reply is re-derived below instead of
		// replaying any stored body, so a cached response can
		// never outlive the domain record's current state.
		bindingSeen := false
		if err == nil {
			if storedCreated >= cutoff {
				if !bytes.Equal(storedHash, requestHash[:]) {
					return conflictError("idempotency_conflict", "idempotency key was used with different request bytes")
				}
				bindingSeen = true
				if mode != receiptDomainOwned && len(storedBody) > 0 {
					reply = mutationReply{status: storedStatus, body: storedBody}
					return nil
				}
			} else {
				// Expired: fall through and let the mutation guards decide.
				if _, execErr := tx.ExecContext(ctx,
					`DELETE FROM mutation_receipts WHERE account_id = ? AND device_id = ? AND method = ? AND path = ? AND "key" = ?`,
					p.accountID, p.deviceID, method, path, key); execErr != nil {
					return execErr
				}
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Reclamation admission compares the post-mutation charge
		// against the pre-mutation one, captured before fn runs.
		var beforeAccount, beforeGlobal int64
		if mode == receiptReclamation {
			var chargeErr error
			beforeAccount, beforeGlobal, chargeErr = domainChargesTx(ctx, tx, p.accountID)
			if chargeErr != nil {
				return chargeErr
			}
		}
		result, cbErr := fn(tx)
		if cbErr != nil {
			return cbErr
		}
		if status := result.status; status == 0 {
			result.status = http.StatusOK
		}
		if mode == receiptDomainOwned {
			if !bindingSeen {
				// Compact hash-binding row only. Quota or reserve
				// refusal is the one admissible skip: the domain
				// row already binds this key's request bytes, and
				// an exact retry re-derives the same reply from it.
				// Any other admission failure is a real storage
				// error and aborts, never a silent success.
				admitErr := s.receiptAdmissionTx(ctx, tx, p.accountID, mutationReceiptChargeBytes, metadataGrowthHeadroom)
				if admitErr == nil {
					if _, execErr := tx.ExecContext(ctx,
						`INSERT INTO mutation_receipts (account_id, device_id, method, path, "key", request_hash, status, response, created_at)
						 VALUES (?, ?, ?, ?, ?, ?, ?, X'', ?)`,
						p.accountID, p.deviceID, method, path, key, requestHash[:], result.status, now); execErr != nil {
						return execErr
					}
				} else if !isQuotaRefusal(admitErr) {
					return admitErr
				}
			}
			reply = result
			return nil
		}
		charge := int64(mutationReceiptChargeBytes) + int64(len(result.body))
		if mode == receiptReclamation {
			if err := s.reclamationAdmissionTx(ctx, tx, p.accountID, charge, beforeAccount, beforeGlobal); err != nil {
				return err
			}
		} else if err := s.receiptAdmissionTx(ctx, tx, p.accountID, charge, int64(len(result.body))); err != nil {
			// Full-body receipt: its growth is admitted in this
			// transaction (physical reserve for the body, shared
			// logical budgets for body plus fixed charge) before
			// the mutation commits, so a committed operation never
			// leaves an uncharged receipt behind.
			return err
		}
		if _, execErr := tx.ExecContext(ctx,
			`INSERT INTO mutation_receipts (account_id, device_id, method, path, "key", request_hash, status, response, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT (account_id, device_id, method, path, "key") DO UPDATE SET
			   status = excluded.status, response = excluded.response, created_at = excluded.created_at`,
			p.accountID, p.deviceID, method, path, key, requestHash[:], result.status, result.body, now); execErr != nil {
			return execErr
		}
		reply = result
		return nil
	})
	if err != nil {
		return mutationReply{}, err
	}
	return reply, nil
}

// mutationReceiptChargesTx returns the durable charge of the
// ordinary mutation receipts: the fixed per-row charge plus the
// exact stored response bytes (zero for compact hash bindings),
// for both the account and the aggregate budget.
func mutationReceiptChargesTx(ctx context.Context, tx *sql.Tx, accountID string) (int64, int64, error) {
	const receiptCharge = "COALESCE(SUM(? + length(response)), 0)"
	var accountBytes, globalBytes int64
	if err := tx.QueryRowContext(ctx,
		"SELECT "+receiptCharge+" FROM mutation_receipts WHERE account_id = ?",
		int64(mutationReceiptChargeBytes), accountID).Scan(&accountBytes); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT "+receiptCharge+" FROM mutation_receipts",
		int64(mutationReceiptChargeBytes)).Scan(&globalBytes); err != nil {
		return 0, 0, err
	}
	return accountBytes, globalBytes, nil
}

// isQuotaRefusal reports whether an admission failure is a
// budget/reserve refusal (a typed quota error) rather than a
// real storage failure.
func isQuotaRefusal(err error) bool {
	var apiErr *apiError
	return errors.As(err, &apiErr) && apiErr.Code == "quota_exceeded"
}

// reclamationAdmissionTx admits the receipt of a
// storage-releasing mutation: the small emergency reserve must
// hold, and either the post-mutation charges plus the receipt
// fit the normal budgets, or the mutation genuinely reduced
// both charges relative to before it ran.
func (s *Server) reclamationAdmissionTx(ctx context.Context, tx *sql.Tx, accountID string, charge, beforeAccount, beforeGlobal int64) error {
	if err := s.checkEmergencyReserve(); err != nil {
		return err
	}
	accountBytes, globalBytes, err := domainChargesTx(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if accountBytes+charge <= maxAccountPayload && globalBytes+charge <= storageBudget(s.cfg.StorageBudgetBytes) {
		return nil
	}
	if accountBytes+charge <= beforeAccount && globalBytes+charge <= beforeGlobal {
		return nil
	}
	return quotaError("storage budget reached")
}

// receiptAdmissionTx is the single growth gate for receipt rows,
// evaluated inside the caller's transaction after the mutation
// callback: the physical reserve must cover headroom further
// bytes, and the shared account and aggregate budgets must cover
// charge further logical bytes (the pending row is not yet in
// the charges the aggregate sums).
func (s *Server) receiptAdmissionTx(ctx context.Context, tx *sql.Tx, accountID string, charge, headroom int64) error {
	if err := s.checkPhysicalReserveFor(headroom); err != nil {
		return err
	}
	accountBytes, globalBytes, err := domainChargesTx(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if accountBytes+charge > maxAccountPayload {
		return quotaError("account storage limit reached")
	}
	if globalBytes+charge > storageBudget(s.cfg.StorageBudgetBytes) {
		return quotaError("storage budget reached")
	}
	return nil
}

// runDurableCleanup reclaims expired receipts and stale pairings
// in bounded batches from the maintenance tick, never as an
// unbounded delete inside a caller transaction. Consumed pairings
// keep their no-double-claim answer for a week past expiry;
// expired pending/approved pairings for a day.
func (s *Server) runDurableCleanup() {
	ctx, cancel := s.cleanupContext()
	defer cancel()
	now := time.Now().Unix()
	cutoff := now - int64(receiptRetention/time.Second)
	stmts := []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM mutation_receipts WHERE rowid IN
			(SELECT rowid FROM mutation_receipts WHERE created_at < ? LIMIT 1000)`, []any{cutoff}},
		{`DELETE FROM pairings WHERE rowid IN
			(SELECT rowid FROM pairings
			 WHERE (state IN ('pending', 'approved') AND expires_at < ?)
			    OR (state = 'consumed' AND expires_at < ?)
			 LIMIT 1000)`, []any{now - 86400, now - 7*86400}},
	}
	for _, stmt := range stmts {
		if _, err := s.db.ExecContext(ctx, stmt.sql, stmt.args...); err != nil {
			s.log.Debug("durable cleanup batch failed", slog.String("error", err.Error()))
		}
	}
	s.runTerminalCleanup(ctx)
	s.runTowerCleanup(ctx)
}

// writeMutationReply commits the error mapping for a writeOnce call:
// typed conflicts pass through, storage failures become a sanitized
// unavailable response after logging the cause.
func (s *Server) writeMutationReply(w http.ResponseWriter, r *http.Request, reply mutationReply, err error) {
	if err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) {
			s.writeError(w, r, err)
		} else {
			s.log.Error("save mutation failed",
				slog.String("request_id", requestIDFrom(r)),
				slog.String("error", err.Error()))
			s.writeError(w, r, unavailableError())
		}
		return
	}
	body := reply.body
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	status := reply.status
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	if _, writeErr := w.Write(body); writeErr != nil {
		s.log.Error("write mutation reply failed",
			slog.String("request_id", requestIDFrom(r)),
			slog.String("error", writeErr.Error()))
	}
}

func encodeReply(v any) ([]byte, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return append(body, '\n'), nil
}

// readRawBody reads and bounds the request body while enforcing the
// same media rules as decodeRequest, returning the exact bytes for
// receipt digesting.
func readRawBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, error) {
	if err := validateContentType(r); err != nil {
		return nil, err
	}
	if encoding := strings.TrimSpace(r.Header.Get("Content-Encoding")); encoding != "" && !strings.EqualFold(encoding, "identity") {
		return nil, unsupportedMediaError()
	}
	if r.ContentLength > limit {
		return nil, payloadTooLargeError()
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, payloadTooLargeError()
		}
		return nil, invalidRequest("request body could not be read")
	}
	return body, nil
}

// decodeJSONBytes strictly decodes one JSON object from exact bytes.
func decodeJSONBytes(body []byte, dst any) error {
	if !utf8.Valid(body) {
		return invalidRequest("request body is not valid UTF-8")
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return invalidRequest("request body must be a JSON object")
	}
	if err := json.Unmarshal(body, dst, json.RejectUnknownMembers(true)); err != nil {
		return invalidRequest("request body is not a valid request object")
	}
	return nil
}
