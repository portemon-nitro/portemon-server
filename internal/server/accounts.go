package server

import (
	"crypto/subtle"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/store"
	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

type createAccountRequest struct {
	DisplayName *string `json:"display_name"`
	DeviceName  *string `json:"device_name"`
}

type recoverAccountRequest struct {
	AccountID   *string `json:"account_id"`
	RecoveryKey *string `json:"recovery_key"`
	DeviceName  *string `json:"device_name"`
}

type credentialResponse struct {
	AccountID     string `json:"account_id"`
	DeviceID      string `json:"device_id"`
	DeviceToken   string `json:"device_token"`
	RecoveryEpoch string `json:"recovery_epoch"`
	FriendCode    string `json:"friend_code"`
}

type createAccountResponse struct {
	AccountID     string `json:"account_id"`
	DeviceID      string `json:"device_id"`
	DeviceToken   string `json:"device_token"`
	RecoveryKey   string `json:"recovery_key"`
	RecoveryEpoch string `json:"recovery_epoch"`
	FriendCode    string `json:"friend_code"`
}

type accountViewResponse struct {
	AccountID   string `json:"account_id"`
	DisplayName string `json:"display_name"`
	DeviceID    string `json:"device_id"`
	FriendCode  string `json:"friend_code"`
	ReportRef   string `json:"report_ref"`
}

type deviceView struct {
	DeviceID  string `json:"device_id"`
	Name      string `json:"name"`
	CreatedAt string `json:"created_at"`
	Revoked   bool   `json:"revoked"`
}

type deviceListResponse struct {
	Devices []deviceView `json:"devices"`
}

func (s *Server) issuanceAllowed(w http.ResponseWriter, r *http.Request) bool {
	allowed, retry := s.limiter.allowKeys([]rateKey{
		{key: "issuance:ip:" + s.clientKey(r), burst: 5, perMinute: 5},
		{key: "issuance:global", burst: 100, perMinute: 100},
	})
	if !allowed {
		s.writeRateLimited(w, r, retry)
	}
	return allowed
}

func (s *Server) normalAllowed(w http.ResponseWriter, r *http.Request, p principal) bool {
	allowed, retry := s.limiter.allowKeys([]rateKey{
		{key: "command:device:" + p.deviceID, burst: 30, perMinute: 120},
	})
	if !allowed {
		s.writeRateLimited(w, r, retry)
	}
	return allowed
}

func isFriendCodeCollision(err error) bool {
	return err != nil && strings.Contains(err.Error(), "accounts.friend_code")
}

// createAccount registers a new pseudonymous account. Registration is
// deliberately not replayable: a lost response means a new
// registration creates a new empty identity.
func (s *Server) createAccount(w http.ResponseWriter, r *http.Request) {
	var req createAccountRequest
	if err := decodeRequest(w, r, 0, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.DisplayName == nil || req.DeviceName == nil ||
		!validateDisplayName(*req.DisplayName, 1) || !validateDisplayName(*req.DeviceName, 1) {
		s.writeError(w, r, invalidRequest("display_name and device_name must be 1-32 characters without control characters"))
		return
	}
	if !s.issuanceAllowed(w, r) {
		return
	}
	recoveryKey, recoveryHash, err := mintSecret(tokenPrefixRecovery, "portemon-recovery-key-v1")
	if err != nil {
		s.log.Error("mint recovery key failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	deviceToken, deviceHash, err := mintSecret(tokenPrefixDevice, "portemon-device-token-v1")
	if err != nil {
		s.log.Error("mint device token failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	accountID := uuid.New().String()
	deviceID := uuid.New().String()
	now := time.Now().Unix()
	var friendCode string
	created := false
	writeErr := store.Write(r.Context(), s.db, func(tx *sql.Tx) error {
		if err := s.checkPhysicalReserveFor(metadataGrowthHeadroom); err != nil {
			return err
		}
		for attempt := 0; attempt < 5; attempt++ {
			code, codeErr := newFriendCode()
			if codeErr != nil {
				return codeErr
			}
			_, insertErr := tx.ExecContext(r.Context(),
				"INSERT INTO accounts (id, display_name, friend_code, recovery_hash, created_at) VALUES (?, ?, ?, ?, ?)",
				accountID, *req.DisplayName, code, recoveryHash, now)
			if insertErr != nil {
				if isFriendCodeCollision(insertErr) {
					continue
				}
				return insertErr
			}
			insertedModeration := false
			for attempt := 0; attempt < 5; attempt++ {
				ref, refErr := newReportRef()
				if refErr != nil {
					return refErr
				}
				_, modErr := tx.ExecContext(r.Context(),
					"INSERT INTO account_moderation (account_id, report_ref) VALUES (?, ?)",
					accountID, ref)
				if modErr == nil {
					insertedModeration = true
					break
				}
				if isReportRefCollision(modErr) {
					continue
				}
				return modErr
			}
			if !insertedModeration {
				return unavailableError()
			}
			friendCode = code
			break
		}
		if friendCode == "" {
			return unavailableError()
		}
		if _, insertErr := tx.ExecContext(r.Context(),
			"INSERT INTO devices (id, account_id, name, token_hash, issued_epoch, created_at, revoked_at) VALUES (?, ?, ?, ?, ?, ?, NULL)",
			deviceID, accountID, *req.DeviceName, deviceHash, s.meta.RecoveryEpoch, now); insertErr != nil {
			return insertErr
		}
		created = true
		return nil
	})
	if writeErr != nil {
		var apiErr *apiError
		if errors.As(writeErr, &apiErr) {
			s.writeError(w, r, writeErr)
		} else {
			s.log.Error("create account failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", writeErr.Error()))
			s.writeError(w, r, unavailableError())
		}
		return
	}
	if !created {
		s.writeError(w, r, unavailableError())
		return
	}
	s.writeJSON(w, r, http.StatusCreated, createAccountResponse{
		AccountID:     accountID,
		DeviceID:      deviceID,
		DeviceToken:   deviceToken,
		RecoveryKey:   recoveryKey,
		RecoveryEpoch: s.meta.RecoveryEpoch,
		FriendCode:    friendCode,
	})
}

// recoverAccount revokes every existing device, clears approvals made
// by the account, and issues one new device. The recovery key does
// not rotate, so a lost response can be retried safely.
func (s *Server) recoverAccount(w http.ResponseWriter, r *http.Request) {
	var req recoverAccountRequest
	if err := decodeRequest(w, r, 0, &req); err != nil {
		s.writeError(w, r, err)
		return
	}
	if req.AccountID == nil || req.RecoveryKey == nil || req.DeviceName == nil ||
		*req.AccountID == "" || *req.RecoveryKey == "" || !validateDisplayName(*req.DeviceName, 1) {
		s.writeError(w, r, invalidRequest("account_id, recovery_key and device_name are required"))
		return
	}
	if !s.issuanceAllowed(w, r) {
		return
	}
	deviceToken, deviceHash, err := mintSecret(tokenPrefixDevice, "portemon-device-token-v1")
	if err != nil {
		s.log.Error("mint device token failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	deviceID := uuid.New().String()
	now := time.Now().Unix()
	var friendCode string
	var resultErr error
	unlock := s.lockIdentity()
	defer unlock()
	writeErr := store.Write(r.Context(), s.db, func(tx *sql.Tx) error {
		var storedHash []byte
		var storedCode string
		err := tx.QueryRowContext(r.Context(),
			"SELECT recovery_hash, friend_code FROM accounts WHERE id = ?", *req.AccountID).Scan(&storedHash, &storedCode)
		if errors.Is(err, sql.ErrNoRows) {
			resultErr = newAPIError(http.StatusUnauthorized, "account_not_recoverable", "account is not recoverable", false)
			return resultErr
		}
		if err != nil {
			return err
		}
		stored := storedHash
		candidate := secretDigest("portemon-recovery-key-v1", *req.RecoveryKey)
		if len(stored) != len(candidate) || subtle.ConstantTimeCompare(stored, candidate) != 1 {
			resultErr = invalidCredentialsError()
			return resultErr
		}
		// A banned account cannot mint a replacement credential;
		// a missing moderation row fails closed the same way.
		if eligibleErr := requireModerationEligibleTx(r.Context(), tx, *req.AccountID); eligibleErr != nil {
			if typed, raw := deviceValidityErr(eligibleErr); raw != nil {
				return raw
			} else if typed != nil {
				resultErr = typed
				return resultErr
			}
		}
		friendCode = storedCode
		// Recovery replaces credentials under only the small
		// emergency budget; it is never discretionary growth.
		if err := s.checkEmergencyReserve(); err != nil {
			var apiErr *apiError
			if errors.As(err, &apiErr) {
				resultErr = apiErr
				return resultErr
			}
			return err
		}
		if _, execErr := tx.ExecContext(r.Context(),
			"UPDATE devices SET revoked_at = ? WHERE account_id = ? AND revoked_at IS NULL", now, *req.AccountID); execErr != nil {
			return execErr
		}
		if _, execErr := tx.ExecContext(r.Context(),
			"DELETE FROM pairings WHERE approved_account_id = ? AND state = 'approved'", *req.AccountID); execErr != nil {
			return execErr
		}
		_, execErr := tx.ExecContext(r.Context(),
			"INSERT INTO devices (id, account_id, name, token_hash, issued_epoch, created_at, revoked_at) VALUES (?, ?, ?, ?, ?, ?, NULL)",
			deviceID, *req.AccountID, *req.DeviceName, deviceHash, s.meta.RecoveryEpoch, now)
		return execErr
	})
	// Recovery revokes every old device in this transaction;
	// close any presence bound to them under the same gate.
	if writeErr == nil {
		s.dispatchCloseWorks(s.invalidateAccountLocked(*req.AccountID, ""))
	}
	unlock()
	if writeErr != nil {
		if resultErr != nil {
			s.writeError(w, r, resultErr)
		} else {
			var apiErr *apiError
			if errors.As(writeErr, &apiErr) {
				s.writeError(w, r, writeErr)
			} else {
				s.log.Error("recover account failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", writeErr.Error()))
				s.writeError(w, r, unavailableError())
			}
		}
		return
	}
	s.writeJSON(w, r, http.StatusOK, credentialResponse{
		AccountID:     *req.AccountID,
		DeviceID:      deviceID,
		DeviceToken:   deviceToken,
		RecoveryEpoch: s.meta.RecoveryEpoch,
		FriendCode:    friendCode,
	})
}

func (s *Server) getAccount(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	var view accountViewResponse
	view.AccountID = p.accountID
	view.DeviceID = p.deviceID
	err := s.db.QueryRowContext(r.Context(),
		`SELECT a.display_name, a.friend_code, m.report_ref
		 FROM accounts a
		 JOIN account_moderation m ON m.account_id = a.id
		 WHERE a.id = ?`, p.accountID).Scan(&view.DisplayName, &view.FriendCode, &view.ReportRef)
	if errors.Is(err, sql.ErrNoRows) {
		s.writeError(w, r, invalidCredentialsError())
		return
	}
	if err != nil {
		s.log.Error("get account failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	s.writeJSON(w, r, http.StatusOK, view)
}

func (s *Server) listDevices(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	rows, err := s.db.QueryContext(r.Context(),
		"SELECT id, name, created_at, revoked_at FROM devices WHERE account_id = ? ORDER BY created_at, id", p.accountID)
	if err != nil {
		s.log.Error("list devices failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	defer func() { _ = rows.Close() }()
	out := deviceListResponse{Devices: []deviceView{}}
	for rows.Next() {
		var view deviceView
		var created int64
		var revokedAt sql.NullInt64
		if scanErr := rows.Scan(&view.DeviceID, &view.Name, &created, &revokedAt); scanErr != nil {
			s.log.Error("list devices scan failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", scanErr.Error()))
			s.writeError(w, r, unavailableError())
			return
		}
		view.CreatedAt = formatUnix(created)
		view.Revoked = revokedAt.Valid
		out.Devices = append(out.Devices, view)
	}
	if err := rows.Err(); err != nil {
		s.log.Error("list devices failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

func (s *Server) revokeDevice(w http.ResponseWriter, r *http.Request, deviceID string) {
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
	if !canonicalUUID(deviceID) {
		s.writeError(w, r, invalidRequest("device_id must be a canonical UUID"))
		return
	}
	now := time.Now().Unix()
	found := false
	var resultErr error
	unlock := s.lockIdentity()
	defer unlock()
	writeErr := store.Write(r.Context(), s.db, func(tx *sql.Tx) error {
		// The caller's own credential must still be valid inside
		// this transaction; a stale principal cannot revoke.
		if typed, raw := deviceValidityErr(requireDeviceValidTx(r.Context(), tx, p, s.meta.RecoveryEpoch)); raw != nil {
			return raw
		} else if typed != nil {
			resultErr = typed
			return resultErr
		}
		var owner string
		err := tx.QueryRowContext(r.Context(),
			"SELECT account_id FROM devices WHERE id = ?", deviceID).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			resultErr = notFoundError()
			return resultErr
		}
		if err != nil {
			return err
		}
		if owner != p.accountID {
			resultErr = notFoundError()
			return resultErr
		}
		found = true
		_, execErr := tx.ExecContext(r.Context(),
			"UPDATE devices SET revoked_at = COALESCE(revoked_at, ?) WHERE id = ?", now, deviceID)
		return execErr
	})
	// A revoked device's live presence closes under the same gate
	// as the durable revocation.
	if writeErr == nil {
		s.dispatchCloseWorks(s.invalidateAccountLocked(p.accountID, deviceID))
	}
	unlock()
	if writeErr != nil {
		if resultErr != nil {
			s.writeError(w, r, resultErr)
		} else {
			s.log.Error("revoke device failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", writeErr.Error()))
			s.writeError(w, r, unavailableError())
		}
		return
	}
	if !found {
		s.writeError(w, r, notFoundError())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
