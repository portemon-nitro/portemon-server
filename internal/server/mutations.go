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

// mutationReply is an already-encoded successful response held for
// durable replay. Credential-bearing replies never use this path.
type mutationReply struct {
	status int
	body   []byte
}

const receiptRetention = 7 * 24 * time.Hour

// writeOnce runs fn inside one transaction together with its durable
// receipt. A repeated request with the same scope, key, and exact
// body replays the stored reply; the same key with different bytes
// conflicts. Receipts older than the retention window are treated as
// absent at lookup, so the underlying guards decide instead.
func (s *Server) writeOnce(ctx context.Context, p principal, method, path, key string, rawBody []byte, fn func(*sql.Tx) (mutationReply, error)) (mutationReply, error) {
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
		if err == nil {
			if storedCreated >= cutoff {
				if !bytes.Equal(storedHash, requestHash[:]) {
					return conflictError("idempotency_conflict", "idempotency key was used with different request bytes")
				}
				reply = mutationReply{status: storedStatus, body: storedBody}
				return nil
			}
			// Expired: fall through and let the mutation guards decide.
			if _, execErr := tx.ExecContext(ctx,
				`DELETE FROM mutation_receipts WHERE account_id = ? AND device_id = ? AND method = ? AND path = ? AND "key" = ?`,
				p.accountID, p.deviceID, method, path, key); execErr != nil {
				return execErr
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		result, cbErr := fn(tx)
		if cbErr != nil {
			return cbErr
		}
		if _, execErr := tx.ExecContext(ctx,
			`INSERT INTO mutation_receipts (account_id, device_id, method, path, "key", request_hash, status, response, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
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
