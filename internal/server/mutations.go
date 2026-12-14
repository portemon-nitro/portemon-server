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
// domain-owned operations there is no receipt row at all: the
// durable domain record owns the response (see writeOnce).
// Credential-bearing replies never use this path.
type mutationReply struct {
	status int
	body   []byte
	// newDomainWrite records that fn performed a new
	// discretionary domain write in this transaction (a created
	// publication or tower challenge), as opposed to resolving
	// an inert replay of an existing record. writeOnce is the
	// single admission owner: for receiptDomainOwned operations
	// it requires the post-mutation item counts to fit both logical
	// budgets exactly when this is set, so a new write can never
	// land over quota, while a replay commits at any capacity.
	// Full-receipt operations always admit their final domain
	// state plus the pending receipt in writeOnce's one pass;
	// callbacks never pre-admit.
	newDomainWrite bool
}

const receiptRetention = 7 * 24 * time.Hour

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
	// (Geonet, rankings, terminal marks) whose response is tiny
	// and whose effect must never re-run on a retry.
	receiptFull receiptMode = iota
	// receiptDomainOwned is for operations whose own durable row
	// is the immutable decision for this request identity and
	// binds the owner and exact request hash: a terminal
	// publication row (publication id = key, enforced by the
	// handler, owner, request hash), a tower challenge row
	// (challenge id = key, owner, playthrough, request hash),
	// or a tower result (result key and hash recorded on the
	// challenge row by the committing request). fn resolves
	// that record first -- inert on an exact replay, conflict
	// on the same identity with different bytes -- and
	// re-derives the reply from it. No receipt row is looked
	// up or stored: the retained domain row is the sole
	// binding for exactly its retention lifetime, so a replay
	// never needs new storage at any capacity and there is no
	// second, independently expiring key binding to disagree
	// with it. A NEW discretionary domain write
	// (newDomainWrite) is admitted by writeOnce against both
	// logical budgets in its single post-mutation aggregate
	// pass; a terminal decision whose growth was prefunded by a
	// reservation (a tower result publishing a team) and an
	// inert replay need no new logical admission.
	// Callers must be able to point at the durable fields that
	// establish the binding; a row that merely exists is not a
	// binding (see receiptResourceIdentity for the weaker,
	// honest contract those operations use).
	receiptDomainOwned
	// receiptResourceIdentity is for operations whose durable
	// resource identity — not the request key or its exact
	// bytes — is the idempotency contract: a gift entitlement
	// (account, playthrough, gift), a publication tombstone
	// (publication id, owner), and tower abandon of an already
	// terminal challenge (challenge id). fn resolves the
	// existing resource first and returns its stored outcome
	// for any key and any valid body; no receipt row is looked
	// up or stored, so the behavior is identical at every
	// capacity level and recovery reads go through the resource
	// GET. This mode is only sound when re-execution is
	// naturally inert: the entitlement is unique and immutable
	// once created, deletion only moves a publication into its
	// terminal tombstone state, and abandon only ever observes
	// or records the challenge's single terminal transition.
	receiptResourceIdentity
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
// receipt where the mode has one. A repeated request with the same
// scope, key, and exact body replays the stored reply
// (receiptFull/receiptReclamation) or re-derives it from the
// immutable domain record (receiptDomainOwned); the same key with
// different bytes conflicts. Under receiptDomainOwned and
// receiptResourceIdentity no receipt row is looked up or stored:
// fn resolves identity from the durable record itself (hash-bound
// for the former, resource-only for the latter). Receipts older
// than the retention window are treated as absent at lookup, so the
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
		now := s.now().Unix()
		cutoff := now - int64(receiptRetention/time.Second)
		var storedHash []byte
		var storedStatus int
		var storedBody []byte
		var storedCreated int64
		// Only the receipt modes look up a stored binding.
		// Domain-owned and resource-identity operations have
		// no receipt row: fn resolves the durable record
		// directly, so no aggregate scan or second key binding
		// participates in their replay.
		var err error
		if mode == receiptFull || mode == receiptReclamation {
			err = tx.QueryRowContext(ctx,
				`SELECT request_hash, status, response, created_at FROM mutation_receipts
				 WHERE account_id = ? AND device_id = ? AND method = ? AND path = ? AND "key" = ?`,
				p.accountID, p.deviceID, method, path, key).Scan(&storedHash, &storedStatus, &storedBody, &storedCreated)
		} else {
			err = sql.ErrNoRows
		}
		if err == nil {
			if storedCreated >= cutoff {
				if !bytes.Equal(storedHash, requestHash[:]) {
					return conflictError("idempotency_conflict", "idempotency key was used with different request bytes")
				}
				reply = mutationReply{status: storedStatus, body: storedBody}
				return nil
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
		// Reclamation admission compares the post-mutation item count
		// against the pre-mutation one, captured before fn runs.
		var beforeAccount, beforeGlobal int64
		if mode == receiptReclamation {
			var countsErr error
			beforeAccount, beforeGlobal, countsErr = domainItemCountsTx(ctx, tx, p.accountID)
			if countsErr != nil {
				return countsErr
			}
		}
		result, cbErr := fn(tx)
		if cbErr != nil {
			return cbErr
		}
		if status := result.status; status == 0 {
			result.status = http.StatusOK
		}
		if mode == receiptResourceIdentity {
			// No receipt row is stored: the durable resource is
			// the whole contract and its GET is the recovery
			// path, so capacity can never change the outcome.
			reply = result
			return nil
		}
		if mode == receiptDomainOwned {
			// No receipt row is stored: the retained domain
			// row is the sole binding, and fn already resolved
			// (and, on an exact replay, inertly re-derived the
			// reply from) that row. writeOnce remains the
			// single admission owner for new discretionary
			// growth: a newDomainWrite must fit both logical
			// budgets in this one post-mutation aggregate
			// pass, while a terminal decision whose growth was
			// prefunded by a reservation and an inert replay
			// commit at any capacity.
			if result.newDomainWrite {
				accountItems, globalItems, countsErr := domainItemCountsTx(ctx, tx, p.accountID)
				if countsErr != nil {
					return countsErr
				}
				budget := itemBudget(s.cfg.StorageBudgetItems)
				if accountItems > maxAccountItems || globalItems > budget {
					return quotaError("item budget reached")
				}
			}
			reply = result
			return nil
		}
		// One prospective item for the pending receipt row.
		items := int64(1)
		if mode == receiptReclamation {
			if err := s.reclamationAdmissionTx(ctx, tx, p.accountID, items, beforeAccount, beforeGlobal); err != nil {
				return err
			}
		} else {
			// Full-body receipt: its growth is admitted in this
			// transaction (physical reserve for the body, shared
			// logical budgets for the one prospective item) before
			// the mutation commits, so a committed operation never
			// leaves an uncounted receipt behind. This is the one
			// aggregate pass for the whole mutation: the callback's
			// final domain state is admitted together with the
			// pending receipt, and refusal rolls everything back.
			if err := s.receiptAdmissionTx(ctx, tx, p.accountID, items, int64(len(result.body))); err != nil {
				return err
			}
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

// mutationReceiptItemCountsTx returns the item count of the
// ordinary mutation receipts: one item per receipt row, for
// both the account and the aggregate budget.
func mutationReceiptItemCountsTx(ctx context.Context, tx *sql.Tx, accountID string) (int64, int64, error) {
	var accountItems, globalItems int64
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM mutation_receipts WHERE account_id = ?", accountID).Scan(&accountItems); err != nil {
		return 0, 0, err
	}
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM mutation_receipts").Scan(&globalItems); err != nil {
		return 0, 0, err
	}
	return accountItems, globalItems, nil
}

// reclamationAdmissionTx admits the receipt of a
// storage-releasing mutation: the small emergency reserve must
// hold, and either the post-mutation item counts plus the receipt
// fit the normal budgets, or the mutation genuinely reduced
// both counts relative to before it ran.
func (s *Server) reclamationAdmissionTx(ctx context.Context, tx *sql.Tx, accountID string, items, beforeAccount, beforeGlobal int64) error {
	if err := s.checkEmergencyReserve(); err != nil {
		return err
	}
	accountItems, globalItems, err := domainItemCountsTx(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if accountItems+items <= maxAccountItems && globalItems+items <= itemBudget(s.cfg.StorageBudgetItems) {
		return nil
	}
	if accountItems+items <= beforeAccount && globalItems+items <= beforeGlobal {
		return nil
	}
	return quotaError("item budget reached")
}

// receiptAdmissionTx is the single growth gate for receipt rows,
// evaluated inside the caller's transaction after the mutation
// callback: the physical reserve must cover headroom further
// bytes, and the shared account and aggregate budgets must cover
// that many further items (the pending row is not yet in
// the counts the aggregate sums).
func (s *Server) receiptAdmissionTx(ctx context.Context, tx *sql.Tx, accountID string, items, headroom int64) error {
	if err := s.checkPhysicalReserveFor(headroom); err != nil {
		return err
	}
	accountItems, globalItems, err := domainItemCountsTx(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if accountItems+items > maxAccountItems {
		return quotaError("account item limit reached")
	}
	if globalItems+items > itemBudget(s.cfg.StorageBudgetItems) {
		return quotaError("item budget reached")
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
	now := s.now().Unix()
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
