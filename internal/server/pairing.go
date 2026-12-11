package server

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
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
	claimToken, claimHash, err := mintSecret(tokenPrefixPairing, pairingClaimDomain)
	if err != nil {
		s.log.Error("mint pairing claim failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	now := time.Now().Unix()
	expiresAt := now + int64(pairingLifetime/time.Second)
	pairingID := uuid.New().String()
	var code string
	var resultErr error
	writeErr := store.Write(r.Context(), s.db, func(tx *sql.Tx) error {
		if err := s.checkPhysicalReserveFor(metadataGrowthHeadroom); err != nil {
			if typed, raw := deviceValidityErr(err); raw != nil {
				return raw
			} else {
				resultErr = typed
				return resultErr
			}
		}
		var live int
		if err := tx.QueryRowContext(r.Context(),
			"SELECT COUNT(*) FROM pairings WHERE state IN ('pending', 'approved') AND expires_at > ? AND issued_epoch = ?",
			now, s.meta.RecoveryEpoch).Scan(&live); err != nil {
			return err
		}
		if live >= maxLivePairings {
			resultErr = newAPIError(http.StatusServiceUnavailable, "pairing_pool_full", "no pairing slots are available", true)
			return resultErr
		}
		for attempt := 0; attempt < 5; attempt++ {
			candidate, codeErr := newPairingCode()
			if codeErr != nil {
				return codeErr
			}
			codeHash := sha256.Sum256([]byte(pairingCodeDomain + "\x00" + candidate))
			_, insertErr := tx.ExecContext(r.Context(),
				`INSERT INTO pairings (id, code_hash, claim_hash, device_name, state, issued_epoch, expires_at, approved_account_id)
				 VALUES (?, ?, ?, ?, 'pending', ?, ?, NULL)`,
				pairingID, codeHash[:], claimHash, *req.DeviceName, s.meta.RecoveryEpoch, expiresAt)
			if insertErr != nil {
				if strings.Contains(insertErr.Error(), "pairings.code_hash") ||
					strings.Contains(insertErr.Error(), "pairings.claim_hash") {
					// Fresh code and claim secret on the next attempt.
					claimToken, claimHash, err = mintSecret(tokenPrefixPairing, pairingClaimDomain)
					if err != nil {
						return err
					}
					pairingID = uuid.New().String()
					continue
				}
				return insertErr
			}
			code = candidate
			return nil
		}
		resultErr = unavailableError()
		return resultErr
	})
	if writeErr != nil {
		if resultErr != nil {
			s.writeError(w, r, resultErr)
		} else {
			s.log.Error("create pairing failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", writeErr.Error()))
			s.writeError(w, r, unavailableError())
		}
		return
	}
	s.writeJSON(w, r, http.StatusCreated, pairingCreatedResponse{
		PairingID:  pairingID,
		Code:       code,
		ClaimToken: claimToken,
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
	var row pairingRow
	err := s.db.QueryRowContext(r.Context(),
		`SELECT id, claim_hash, device_name, state, issued_epoch, expires_at, approved_account_id
		 FROM pairings WHERE id = ?`, pairingID).Scan(
		&row.id, &row.claimHash, &row.deviceName, &row.state, &row.issuedEpoch, &row.expiresAt, &row.approvedAccount)
	if errors.Is(err, sql.ErrNoRows) {
		s.writeError(w, r, notFoundError())
		return nil, false
	}
	if err != nil {
		s.log.Error("load pairing failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return nil, false
	}
	candidate := secretDigest(pairingClaimDomain, claimToken)
	if len(row.claimHash) != len(candidate) || subtle.ConstantTimeCompare(row.claimHash, candidate) != 1 {
		s.writeError(w, r, invalidCredentialsError())
		return nil, false
	}
	if row.issuedEpoch != s.meta.RecoveryEpoch {
		s.writeError(w, r, invalidCredentialsError())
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
	if allowed, retry := s.limiter.reserveApproveAttempt(failureKeys); !allowed {
		s.writeRateLimited(w, r, retry)
		return
	}
	codeHash := sha256.Sum256([]byte(pairingCodeDomain + "\x00" + *req.Code))
	now := time.Now().Unix()
	var pairingID, deviceName string
	var resultErr error
	writeErr := store.Write(r.Context(), s.db, func(tx *sql.Tx) error {
		// A credential revoked or recovered after request-start
		// authentication cannot approve: validity is rechecked
		// inside this transaction, before any state changes.
		if typed, raw := deviceValidityErr(requireDeviceValidTx(r.Context(), tx, p, s.meta.RecoveryEpoch)); raw != nil {
			return raw
		} else if typed != nil {
			resultErr = typed
			return resultErr
		}
		var state string
		var expiresAt int64
		var issuedEpoch string
		var foundID, foundName string
		err := tx.QueryRowContext(r.Context(),
			"SELECT id, device_name, state, expires_at, issued_epoch FROM pairings WHERE code_hash = ?",
			codeHash[:]).Scan(&foundID, &foundName, &state, &expiresAt, &issuedEpoch)
		if errors.Is(err, sql.ErrNoRows) || issuedEpoch != s.meta.RecoveryEpoch {
			resultErr = invalidCredentialsError()
			return resultErr
		}
		if err != nil {
			return err
		}
		if state != "pending" || expiresAt <= now {
			resultErr = conflictError("pairing_not_approvable", "pairing cannot be approved")
			return resultErr
		}
		res, execErr := tx.ExecContext(r.Context(),
			`UPDATE pairings SET state = 'approved', approved_account_id = ?
			 WHERE id = ? AND state = 'pending' AND expires_at > ? AND issued_epoch = ?`,
			p.accountID, foundID, now, s.meta.RecoveryEpoch)
		if execErr != nil {
			return execErr
		}
		affected, _ := res.RowsAffected()
		if affected != 1 {
			resultErr = conflictError("pairing_not_approvable", "pairing cannot be approved")
			return resultErr
		}
		pairingID = foundID
		deviceName = foundName
		return nil
	})
	if writeErr != nil {
		if resultErr != nil {
			s.writeError(w, r, resultErr)
		} else {
			s.log.Error("approve pairing failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", writeErr.Error()))
			s.writeError(w, r, unavailableError())
		}
		return
	}
	s.writeJSON(w, r, http.StatusOK, approvePairingResponse{
		PairingID:  pairingID,
		DeviceName: deviceName,
		State:      "approved",
	})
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
	var resultErr error
	writeErr := store.Write(r.Context(), s.db, func(tx *sql.Tx) error {
		var row pairingRow
		err := tx.QueryRowContext(r.Context(),
			`SELECT id, claim_hash, device_name, state, issued_epoch, expires_at, approved_account_id
			 FROM pairings WHERE id = ?`, pairingID).Scan(
			&row.id, &row.claimHash, &row.deviceName, &row.state, &row.issuedEpoch, &row.expiresAt, &row.approvedAccount)
		if errors.Is(err, sql.ErrNoRows) {
			resultErr = notFoundError()
			return resultErr
		}
		if err != nil {
			return err
		}
		if len(row.claimHash) != len(candidateHash) || subtle.ConstantTimeCompare(row.claimHash, candidateHash) != 1 {
			resultErr = invalidCredentialsError()
			return resultErr
		}
		if row.issuedEpoch != s.meta.RecoveryEpoch {
			resultErr = invalidCredentialsError()
			return resultErr
		}
		if row.state == "consumed" {
			resultErr = conflictError("pairing_consumed", "pairing has already been claimed")
			return resultErr
		}
		if row.state != "approved" {
			resultErr = conflictError("pairing_not_approved", "pairing has not been approved")
			return resultErr
		}
		if row.expiresAt <= now {
			resultErr = conflictError("pairing_expired", "pairing has expired")
			return resultErr
		}
		if !row.approvedAccount.Valid || row.approvedAccount.String == "" {
			resultErr = conflictError("pairing_not_approved", "pairing has not been approved")
			return resultErr
		}
		accountID = row.approvedAccount.String
		deviceName := row.deviceName
		// A banned account cannot mint a device through pairing;
		// the refusal leaves the pairing unconsumed.
		if eligibleErr := requireModerationEligibleTx(r.Context(), tx, accountID); eligibleErr != nil {
			if typed, raw := deviceValidityErr(eligibleErr); raw != nil {
				return raw
			} else if typed != nil {
				resultErr = typed
				return resultErr
			}
		}
		if err := s.checkPhysicalReserveFor(metadataGrowthHeadroom); err != nil {
			if typed, raw := deviceValidityErr(err); raw != nil {
				return raw
			} else {
				resultErr = typed
				return resultErr
			}
		}
		if _, execErr := tx.ExecContext(r.Context(),
			"UPDATE pairings SET state = 'consumed' WHERE id = ? AND state = 'approved'", pairingID); execErr != nil {
			return execErr
		}
		if _, execErr := tx.ExecContext(r.Context(),
			"INSERT INTO devices (id, account_id, name, token_hash, issued_epoch, created_at, revoked_at) VALUES (?, ?, ?, ?, ?, ?, NULL)",
			deviceID, accountID, deviceName, deviceHash, s.meta.RecoveryEpoch, now); execErr != nil {
			return execErr
		}
		err = tx.QueryRowContext(r.Context(),
			"SELECT friend_code FROM accounts WHERE id = ?", accountID).Scan(&friendCode)
		return err
	})
	if writeErr != nil {
		if resultErr != nil {
			s.writeError(w, r, resultErr)
		} else {
			s.log.Error("claim pairing failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", writeErr.Error()))
			s.writeError(w, r, unavailableError())
		}
		return
	}
	s.writeJSON(w, r, http.StatusCreated, credentialResponse{
		AccountID:     accountID,
		DeviceID:      deviceID,
		DeviceToken:   deviceToken,
		RecoveryEpoch: s.meta.RecoveryEpoch,
		FriendCode:    friendCode,
	})
}
