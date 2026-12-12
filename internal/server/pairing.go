package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/store"
	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

const (
	pairingLifetime    = 5 * time.Minute
	maxLivePairings    = 256
	pairingCodeDomain  = "portemon-pairing-code-v1"
	pairingClaimDomain = "portemon-pairing-claim-v1"
	deviceTokenDomain  = "portemon-device-token-v1"
)

type createPairingRequest struct {
	DeviceName *string `json:"device_name"`
}

type approvePairingRequest struct {
	Code *string `json:"code"`
}

type emptyRequest struct{}

type pairingCreatedResponse struct {
	PairingID  string `json:"pairing_id"`
	Code       string `json:"code"`
	ClaimToken string `json:"claim_token"`
	ExpiresAt  string `json:"expires_at"`
}

type pairingViewResponse struct {
	State      string `json:"state"`
	DeviceName string `json:"device_name"`
	ExpiresAt  string `json:"expires_at"`
}

type approvePairingResponse struct {
	PairingID  string `json:"pairing_id"`
	DeviceName string `json:"device_name"`
	State      string `json:"state"`
}

func newPairingCode() (string, error) {
	var raw [4]byte
	// Rejection sampling keeps the eight-digit space unbiased.
	for {
		if _, err := rand.Read(raw[:]); err != nil {
			return "", err
		}
		value := binary.BigEndian.Uint32(raw[:])
		if value >= 4294900000 {
			continue
		}
		return fmt.Sprintf("%08d", value%100000000), nil
	}
}

func pairingCodeValid(code string) bool {
	if len(code) != 8 {
		return false
	}
	for i := 0; i < 8; i++ {
		if code[i] < '0' || code[i] > '9' {
			return false
		}
	}
	return true
}

// createPairingTx inserts a pending pairing inside the caller's
// transaction, retrying with a fresh pairing ID and claim secret
// on a code or claim collision. It returns the pairing ID, code,
// and claim token of the successful attempt for the response.
func (s *Server) createPairingTx(ctx context.Context, tx *sql.Tx, deviceName, attemptPairingID, attemptClaimToken string, claimHash []byte, epoch string, now, expiresAt int64) (string, string, string, error) {
	if err := s.checkPhysicalReserveFor(metadataGrowthHeadroom); err != nil {
		return "", "", "", err
	}
	attemptClaimHash := claimHash
	var live int
	if err := tx.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM pairings WHERE state IN ('pending', 'approved') AND expires_at > ? AND issued_epoch = ?",
		now, epoch).Scan(&live); err != nil {
		return "", "", "", err
	}
	if live >= maxLivePairings {
		return "", "", "", newAPIError(http.StatusServiceUnavailable, "pairing_pool_full", "no pairing slots are available", true)
	}
	for attempt := 0; attempt < 5; attempt++ {
		candidate, codeErr := newPairingCode()
		if codeErr != nil {
			return "", "", "", codeErr
		}
		codeHash := sha256.Sum256([]byte(pairingCodeDomain + "\x00" + candidate))
		_, insertErr := tx.ExecContext(ctx,
			`INSERT INTO pairings (id, code_hash, claim_hash, device_name, state, issued_epoch, expires_at, approved_account_id)
			 VALUES (?, ?, ?, ?, 'pending', ?, ?, NULL)`,
			attemptPairingID, codeHash[:], attemptClaimHash, deviceName, epoch, expiresAt)
		if insertErr != nil {
			if isUniqueViolationOn(insertErr, "pairings.code_hash") ||
				isUniqueViolationOn(insertErr, "pairings.claim_hash") {
				// Fresh code and claim secret on the next attempt.
				var mintErr error
				attemptClaimToken, attemptClaimHash, mintErr = mintSecret(tokenPrefixPairing, pairingClaimDomain)
				if mintErr != nil {
					return "", "", "", mintErr
				}
				attemptPairingID = uuid.New().String()
				continue
			}
			return "", "", "", insertErr
		}
		return attemptPairingID, candidate, attemptClaimToken, nil
	}
	return "", "", "", unavailableError()
}

func (s *Server) createPairing(w http.ResponseWriter, r *http.Request) {
	var req createPairingRequest
	if err := decodeRequest(w, r, 0, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.DeviceName == nil || !validateDisplayName(*req.DeviceName, 1) {
		s.writeError(w, r, invalidRequest("device_name must be 1-32 characters without control characters"))
		return
	}
	if !s.issuanceAllowed(w, r) {
		return
	}
	attemptClaimToken, claimHash, err := mintSecret(tokenPrefixPairing, pairingClaimDomain)
	if err != nil {
		s.log.Error("mint pairing claim failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	now := time.Now().Unix()
	expiresAt := now + int64(pairingLifetime/time.Second)
	attemptPairingID := uuid.New().String()
	var attemptCode string
	writeErr := store.Write(r.Context(), s.db, func(tx *sql.Tx) error {
		var txErr error
		attemptPairingID, attemptCode, attemptClaimToken, txErr = s.createPairingTx(r.Context(), tx, *req.DeviceName, attemptPairingID, attemptClaimToken, claimHash, s.meta.RecoveryEpoch, now, expiresAt)
		return txErr
	})
	if writeErr != nil {
		s.writeTxError(w, r, "create pairing", writeErr)
		return
	}
	s.writeJSON(w, r, http.StatusCreated, pairingCreatedResponse{
		PairingID:  attemptPairingID,
		Code:       attemptCode,
		ClaimToken: attemptClaimToken,
		ExpiresAt:  formatUnix(expiresAt),
	})
}

type pairingRow struct {
	id              string
	claimHash       []byte
	deviceName      string
	state           string
	issuedEpoch     string
	expiresAt       int64
	approvedAccount sql.NullString
}

func scanPairingRow(ctx context.Context, q rowQuerier, id string) (pairingRow, error) {
	var row pairingRow
	err := q.QueryRowContext(ctx,
		`SELECT id, claim_hash, device_name, state, issued_epoch, expires_at, approved_account_id
		 FROM pairings WHERE id = ?`, id).Scan(
		&row.id, &row.claimHash, &row.deviceName, &row.state, &row.issuedEpoch, &row.expiresAt, &row.approvedAccount)
	if err != nil {
		return pairingRow{}, err
	}
	return row, nil
}

func verifyPairingClaim(row pairingRow, candidateHash []byte, epoch string) error {
	if len(row.claimHash) != len(candidateHash) || subtle.ConstantTimeCompare(row.claimHash, candidateHash) != 1 {
		return invalidCredentialsError()
	}
	if row.issuedEpoch != epoch {
		return invalidCredentialsError()
	}
	return nil
}

func (s *Server) pairingByID(w http.ResponseWriter, r *http.Request, pairingID string) (*pairingRow, bool) {
	if !canonicalUUID(pairingID) {
		s.writeError(w, r, invalidRequest("pairing_id must be a canonical UUID"))
		return nil, false
	}
	claimToken, ok := bearerToken(r, "Pairing")
	if !ok || !validSecretShape(claimToken, tokenPrefixPairing) {
		s.writeError(w, r, invalidCredentialsError())
		return nil, false
	}
	row, err := scanPairingRow(r.Context(), s.db, pairingID)
	if errors.Is(err, sql.ErrNoRows) {
		s.writeError(w, r, notFoundError())
		return nil, false
	}
	if err != nil {
		s.log.Error("load pairing failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return nil, false
	}
	candidateHash := secretDigest(pairingClaimDomain, claimToken)
	if err := verifyPairingClaim(row, candidateHash, s.meta.RecoveryEpoch); err != nil {
		s.writeError(w, r, err)
		return nil, false
	}
	return &row, true
}

func (s *Server) getPairing(w http.ResponseWriter, r *http.Request, pairingID string) {
	row, ok := s.pairingByID(w, r, pairingID)
	if !ok {
		return
	}
	s.writeJSON(w, r, http.StatusOK, pairingViewResponse{
		State:      row.state,
		DeviceName: row.deviceName,
		ExpiresAt:  formatUnix(row.expiresAt),
	})
}

// approvePairingTx revalidates the approving device and marks the
// pending pairing for codeHash approved inside the caller's
// transaction, returning the pairing ID and device name.
func (s *Server) approvePairingTx(ctx context.Context, tx *sql.Tx, p principal, codeHash []byte, epoch string, now int64) (pairingID, deviceName string, err error) {
	// A credential revoked or recovered after request-start
	// authentication cannot approve: validity is rechecked
	// inside this transaction, before any state changes.
	if err := requireDeviceValidTx(ctx, tx, p, epoch); err != nil {
		return "", "", err
	}
	var state string
	var expiresAt int64
	var issuedEpoch string
	var foundID, foundName string
	err = tx.QueryRowContext(ctx,
		"SELECT id, device_name, state, expires_at, issued_epoch FROM pairings WHERE code_hash = ?",
		codeHash).Scan(&foundID, &foundName, &state, &expiresAt, &issuedEpoch)
	if errors.Is(err, sql.ErrNoRows) || issuedEpoch != epoch {
		return "", "", invalidCredentialsError()
	}
	if err != nil {
		return "", "", err
	}
	if state != "pending" || expiresAt <= now {
		return "", "", conflictError("pairing_not_approvable", "pairing cannot be approved")
	}
	res, execErr := tx.ExecContext(ctx,
		`UPDATE pairings SET state = 'approved', approved_account_id = ?
		 WHERE id = ? AND state = 'pending' AND expires_at > ? AND issued_epoch = ?`,
		p.accountID, foundID, now, epoch)
	if execErr != nil {
		return "", "", execErr
	}
	affected, countErr := res.RowsAffected()
	if countErr != nil {
		return "", "", countErr
	}
	if affected != 1 {
		return "", "", conflictError("pairing_not_approvable", "pairing cannot be approved")
	}
	return foundID, foundName, nil
}

func (s *Server) approvePairing(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.requireEpoch(w, r) {
		return
	}
	var req approvePairingRequest
	if err := decodeRequest(w, r, 0, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.Code == nil || !pairingCodeValid(*req.Code) {
		s.writeError(w, r, invalidRequest("code must be eight digits"))
		return
	}
	failureKeys := []string{"approve:device:" + p.deviceID, "approve:ip:" + s.clientKey(r)}
	now := time.Now()
	if allowed, retry := s.limiter.reserveApproveAttempt(failureKeys, now); !allowed {
		s.writeRateLimited(w, r, retry)
		return
	}
	codeHash := sha256.Sum256([]byte(pairingCodeDomain + "\x00" + *req.Code))
	var pairingID, deviceName string
	writeErr := store.Write(r.Context(), s.db, func(tx *sql.Tx) error {
		var txErr error
		pairingID, deviceName, txErr = s.approvePairingTx(r.Context(), tx, p, codeHash[:], s.meta.RecoveryEpoch, now.Unix())
		return txErr
	})
	if writeErr != nil {
		s.writeTxError(w, r, "approve pairing", writeErr)
		return
	}
	s.writeJSON(w, r, http.StatusOK, approvePairingResponse{
		PairingID:  pairingID,
		DeviceName: deviceName,
		State:      "approved",
	})
}

// claimPairingTx verifies the claim secret and marks the approved
// pairing consumed, inserting the new device inside the caller's
// transaction. It returns the approved account ID and its friend
// code; a banned account is refused before any state changes and
// the pairing is left unconsumed.
func (s *Server) claimPairingTx(ctx context.Context, tx *sql.Tx, pairingID string, candidateHash []byte, deviceID string, deviceHash []byte, epoch string, now int64) (accountID, friendCode string, err error) {
	row, err := scanPairingRow(ctx, tx, pairingID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", notFoundError()
	}
	if err != nil {
		return "", "", err
	}
	if err := verifyPairingClaim(row, candidateHash, epoch); err != nil {
		return "", "", err
	}
	if row.state == "consumed" {
		return "", "", conflictError("pairing_consumed", "pairing has already been claimed")
	}
	if row.state != "approved" {
		return "", "", conflictError("pairing_not_approved", "pairing has not been approved")
	}
	if row.expiresAt <= now {
		return "", "", conflictError("pairing_expired", "pairing has expired")
	}
	if !row.approvedAccount.Valid || row.approvedAccount.String == "" {
		return "", "", conflictError("pairing_not_approved", "pairing has not been approved")
	}
	accountID = row.approvedAccount.String
	deviceName := row.deviceName
	// A banned account cannot mint a device through pairing;
	// the refusal leaves the pairing unconsumed.
	if eligibleErr := requireModerationEligibleTx(ctx, tx, accountID); eligibleErr != nil {
		return "", "", eligibleErr
	}
	if err := s.checkPhysicalReserveFor(metadataGrowthHeadroom); err != nil {
		return "", "", err
	}
	if _, execErr := tx.ExecContext(ctx,
		"UPDATE pairings SET state = 'consumed' WHERE id = ? AND state = 'approved'", pairingID); execErr != nil {
		return "", "", execErr
	}
	if execErr := insertDeviceTx(ctx, tx, deviceID, accountID, deviceName, deviceHash, epoch, now); execErr != nil {
		return "", "", execErr
	}
	err = tx.QueryRowContext(ctx,
		"SELECT friend_code FROM accounts WHERE id = ?", accountID).Scan(&friendCode)
	return accountID, friendCode, err
}

func (s *Server) claimPairing(w http.ResponseWriter, r *http.Request, pairingID string) {
	if !canonicalUUID(pairingID) {
		s.writeError(w, r, invalidRequest("pairing_id must be a canonical UUID"))
		return
	}
	var empty emptyRequest
	if err := decodeRequest(w, r, 0, &empty); err != nil {
		s.writeError(w, r, err)
		return
	}
	claimToken, ok := bearerToken(r, "Pairing")
	if !ok || !validSecretShape(claimToken, tokenPrefixPairing) {
		s.writeError(w, r, invalidCredentialsError())
		return
	}
	deviceToken, deviceHash, err := mintSecret(tokenPrefixDevice, deviceTokenDomain)
	if err != nil {
		s.log.Error("mint claim device token failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	candidateHash := secretDigest(pairingClaimDomain, claimToken)
	deviceID := uuid.New().String()
	now := time.Now().Unix()
	var accountID, friendCode string
	writeErr := store.Write(r.Context(), s.db, func(tx *sql.Tx) error {
		var txErr error
		accountID, friendCode, txErr = s.claimPairingTx(r.Context(), tx, pairingID, candidateHash, deviceID, deviceHash, s.meta.RecoveryEpoch, now)
		return txErr
	})
	if writeErr != nil {
		s.writeTxError(w, r, "claim pairing", writeErr)
		return
	}
	s.writeJSON(w, r, http.StatusCreated, credentialResponseFor(
		accountID, deviceID, deviceToken, s.meta.RecoveryEpoch, friendCode))
}
