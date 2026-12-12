package server

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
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

func credentialResponseFor(accountID, deviceID, deviceToken, recoveryEpoch, friendCode string) credentialResponse {
	return credentialResponse{
		AccountID:     accountID,
		DeviceID:      deviceID,
		DeviceToken:   deviceToken,
		RecoveryEpoch: recoveryEpoch,
		FriendCode:    friendCode,
	}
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
	return isUniqueViolationOn(err, "accounts.friend_code")
}

// insertDeviceTx inserts one nonrevoked device inside the caller's
// transaction.
func insertDeviceTx(ctx context.Context, tx *sql.Tx, deviceID, accountID, name string, tokenHash []byte, epoch string, now int64) error {
	_, err := tx.ExecContext(ctx,
		"INSERT INTO devices (id, account_id, name, token_hash, issued_epoch, created_at, revoked_at) VALUES (?, ?, ?, ?, ?, ?, NULL)",
		deviceID, accountID, name, tokenHash, epoch, now)
	return err
}

// createAccountTx inserts the account, its moderation row, and its
// first device inside the caller's transaction, returning the
// friend code assigned to the new account.
func (s *Server) createAccountTx(ctx context.Context, tx *sql.Tx, accountID, deviceID, displayName, deviceName string, recoveryHash, deviceHash []byte, epoch string, now int64) (string, error) {
	if err := s.checkPhysicalReserveFor(metadataGrowthHeadroom); err != nil {
		return "", err
	}
	var friendCode string
	for codeAttempt := 0; codeAttempt < 5; codeAttempt++ {
		code, codeErr := newFriendCode()
		if codeErr != nil {
			return "", codeErr
		}
		_, insertErr := tx.ExecContext(ctx,
			"INSERT INTO accounts (id, display_name, friend_code, recovery_hash, created_at) VALUES (?, ?, ?, ?, ?)",
			accountID, displayName, code, recoveryHash, now)
		if insertErr != nil {
			if isFriendCodeCollision(insertErr) {
				continue
			}
			return "", insertErr
		}
		if _, err := insertModerationRowTx(ctx, tx, accountID); err != nil {
			return "", err
		}
		friendCode = code
		break
	}
	if friendCode == "" {
		return "", unavailableError()
	}
	if insertErr := insertDeviceTx(ctx, tx, deviceID, accountID, deviceName, deviceHash, epoch, now); insertErr != nil {
		return "", insertErr
	}
	return friendCode, nil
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
	writeErr := store.Write(r.Context(), s.db, func(tx *sql.Tx) error {
		var err error
		friendCode, err = s.createAccountTx(r.Context(), tx, accountID, deviceID, *req.DisplayName, *req.DeviceName, recoveryHash, deviceHash, s.meta.RecoveryEpoch, now)
		return err
	})
	if writeErr != nil {
		s.writeTxError(w, r, "create account", writeErr)
		return
	}
	if friendCode == "" {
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

// recoverAccountTx verifies the recovery key inside the caller's
// transaction, revokes every existing device, clears approvals made
// by the account, and issues one new device, returning the account's
// friend code.
func (s *Server) recoverAccountTx(ctx context.Context, tx *sql.Tx, accountID, recoveryKey, deviceID, deviceName string, deviceHash []byte, epoch string, now int64) (string, error) {
	var storedHash []byte
	var storedCode string
	err := tx.QueryRowContext(ctx,
		"SELECT recovery_hash, friend_code FROM accounts WHERE id = ?", accountID).Scan(&storedHash, &storedCode)
	if errors.Is(err, sql.ErrNoRows) {
		return "", newAPIError(http.StatusUnauthorized, "account_not_recoverable", "account is not recoverable", false)
	}
	if err != nil {
		return "", err
	}
	stored := storedHash
	candidate := secretDigest("portemon-recovery-key-v1", recoveryKey)
	if len(stored) != len(candidate) || subtle.ConstantTimeCompare(stored, candidate) != 1 {
		return "", invalidCredentialsError()
	}
	// A banned account cannot mint a replacement credential;
	// a missing moderation row fails closed the same way.
	if eligibleErr := requireModerationEligibleTx(ctx, tx, accountID); eligibleErr != nil {
		return "", eligibleErr
	}
	friendCode := storedCode
	// Recovery replaces credentials under only the small
	// emergency budget; it is never discretionary growth.
	if err := s.checkEmergencyReserve(); err != nil {
		return "", err
	}
	if _, execErr := tx.ExecContext(ctx,
		"UPDATE devices SET revoked_at = ? WHERE account_id = ? AND revoked_at IS NULL", now, accountID); execErr != nil {
		return "", execErr
	}
	if _, execErr := tx.ExecContext(ctx,
		"DELETE FROM pairings WHERE approved_account_id = ? AND state = 'approved'", accountID); execErr != nil {
		return "", execErr
	}
	if execErr := insertDeviceTx(ctx, tx, deviceID, accountID, deviceName, deviceHash, epoch, now); execErr != nil {
		return "", execErr
	}
	return friendCode, nil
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
	unlock := s.lockIdentity()
	defer unlock()
	writeErr := store.Write(r.Context(), s.db, func(tx *sql.Tx) error {
		var err error
		friendCode, err = s.recoverAccountTx(r.Context(), tx, *req.AccountID, *req.RecoveryKey, deviceID, *req.DeviceName, deviceHash, s.meta.RecoveryEpoch, now)
		return err
	})
	// Recovery revokes every old device in this transaction;
	// close any presence bound to them under the same gate.
	if writeErr == nil {
		s.dispatchCloseWorks(s.invalidateAccountLocked(*req.AccountID, ""))
	}
	unlock()
	if writeErr != nil {
		s.writeTxError(w, r, "recover account", writeErr)
		return
	}
	s.writeJSON(w, r, http.StatusOK, credentialResponseFor(
		*req.AccountID, deviceID, deviceToken, s.meta.RecoveryEpoch, friendCode))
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
	unlock := s.lockIdentity()
	defer unlock()
	writeErr := store.Write(r.Context(), s.db, func(tx *sql.Tx) error {
		// The caller's own credential must still be valid inside
		// this transaction; a stale principal cannot revoke.
		if err := requireDeviceValidTx(r.Context(), tx, p, s.meta.RecoveryEpoch); err != nil {
			return err
		}
		var owner string
		err := tx.QueryRowContext(r.Context(),
			"SELECT account_id FROM devices WHERE id = ?", deviceID).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return notFoundError()
		}
		if err != nil {
			return err
		}
		if owner != p.accountID {
			return notFoundError()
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
		s.writeTxError(w, r, "revoke device", writeErr)
		return
	}
	if !found {
		s.writeError(w, r, notFoundError())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
