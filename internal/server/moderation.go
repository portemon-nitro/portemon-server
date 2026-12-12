package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/store"
)

// ModerationAccount is the operator-only view resolved from a
// report reference. It carries no credential material and is never
// returned over HTTP.
type ModerationAccount struct {
	AccountID   string  `json:"account_id"`
	ReportRef   string  `json:"report_ref"`
	DisplayName string  `json:"display_name"`
	CreatedAt   string  `json:"created_at"`
	Banned      bool    `json:"banned"`
	BannedAt    *string `json:"banned_at"`
	Reason      *string `json:"reason"`
}

var (
	ErrModerationNotFound      = errors.New("moderation: no account for report reference")
	ErrModerationInvalidRef    = errors.New("moderation: report reference must be 32 lowercase hex characters")
	ErrModerationInvalidReason = errors.New("moderation: reason must be 1-256 Unicode characters without control characters")
)

type moderationState struct {
	reportRef string
	bannedAt  sql.NullInt64
	reason    sql.NullString
}

func (m moderationState) banned() bool { return m.bannedAt.Valid }

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func validReportRef(ref string) bool {
	if len(ref) != 32 {
		return false
	}
	for _, c := range ref {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validModerationReason(reason string) bool {
	return validTextRunes(reason, 1, 256, false)
}

func newReportRef() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func isUniqueViolationOn(err error, substr string) bool {
	return err != nil && strings.Contains(err.Error(), substr)
}

func isReportRefCollision(err error) bool {
	return isUniqueViolationOn(err, "account_moderation.report_ref")
}

// insertModerationRowTx inserts the moderation row for a new
// account inside the caller's transaction, retrying with a fresh
// report ref on collision and returning the assigned ref.
func insertModerationRowTx(ctx context.Context, tx *sql.Tx, accountID string) (ref string, err error) {
	for refAttempt := 0; refAttempt < 5; refAttempt++ {
		var refErr error
		ref, refErr = newReportRef()
		if refErr != nil {
			return "", refErr
		}
		_, err = tx.ExecContext(ctx,
			"INSERT INTO account_moderation (account_id, report_ref) VALUES (?, ?)",
			accountID, ref)
		if err == nil {
			return ref, nil
		}
		if isReportRefCollision(err) {
			continue
		}
		return "", err
	}
	return "", unavailableError()
}

// loadModerationState reads the eligibility row for one account. A
// missing row fails closed as invalid credentials; a database
// failure is returned raw so callers can distinguish the two.
func loadModerationState(ctx context.Context, q rowQuerier, accountID string) (moderationState, error) {
	var state moderationState
	err := q.QueryRowContext(ctx,
		"SELECT report_ref, banned_at, reason FROM account_moderation WHERE account_id = ?",
		accountID).Scan(&state.reportRef, &state.bannedAt, &state.reason)
	if errors.Is(err, sql.ErrNoRows) {
		return moderationState{}, invalidCredentialsError()
	}
	if err != nil {
		return moderationState{}, err
	}
	return state, nil
}

func loadModerationTx(ctx context.Context, tx *sql.Tx, accountID string) (moderationState, error) {
	return loadModerationState(ctx, tx, accountID)
}

// requireModerationEligibleTx rejects a banned (or missing-row)
// account inside a transaction. Database errors pass through raw.
func requireModerationEligibleTx(ctx context.Context, tx *sql.Tx, accountID string) error {
	state, err := loadModerationTx(ctx, tx, accountID)
	if err != nil {
		return err
	}
	if state.banned() {
		return invalidCredentialsError()
	}
	return nil
}

func moderationAccountFromRow(ref, displayName string, createdAt int64, bannedAt sql.NullInt64, reason sql.NullString) ModerationAccount {
	out := ModerationAccount{
		ReportRef:   ref,
		DisplayName: displayName,
		CreatedAt:   formatUnix(createdAt),
		Banned:      bannedAt.Valid,
	}
	if bannedAt.Valid {
		at := formatUnix(bannedAt.Int64)
		out.BannedAt = &at
	}
	if reason.Valid {
		text := reason.String
		out.Reason = &text
	}
	return out
}

func loadModerationByRef(ctx context.Context, q rowQuerier, reportRef string) (ModerationAccount, error) {
	var accountID, ref, displayName string
	var createdAt int64
	var bannedAt sql.NullInt64
	var reason sql.NullString
	err := q.QueryRowContext(ctx,
		`SELECT a.id, m.report_ref, a.display_name, a.created_at, m.banned_at, m.reason
		 FROM account_moderation m
		 JOIN accounts a ON a.id = m.account_id
		 WHERE m.report_ref = ?`, reportRef).Scan(&accountID, &ref, &displayName, &createdAt, &bannedAt, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return ModerationAccount{}, ErrModerationNotFound
	}
	if err != nil {
		return ModerationAccount{}, err
	}
	out := moderationAccountFromRow(ref, displayName, createdAt, bannedAt, reason)
	out.AccountID = accountID
	return out, nil
}

// LookupModerationAccount resolves a report reference for the
// offline operator command. It never returns credential material.
func LookupModerationAccount(ctx context.Context, db *sql.DB, reportRef string) (ModerationAccount, error) {
	if !validReportRef(reportRef) {
		return ModerationAccount{}, ErrModerationInvalidRef
	}
	return loadModerationByRef(ctx, db, reportRef)
}

// BanModerationAccount bans the account behind a report reference
// in one transaction: the ban row is set, every active device is
// revoked, and approved unclaimed pairings are deleted. Repeating a
// ban is idempotent and keeps the first recorded reason. The
// caller owns the exclusive storage lock and database lifetime.
func BanModerationAccount(ctx context.Context, db *sql.DB, reportRef, reason string) (ModerationAccount, error) {
	if !validReportRef(reportRef) {
		return ModerationAccount{}, ErrModerationInvalidRef
	}
	if !validModerationReason(reason) {
		return ModerationAccount{}, ErrModerationInvalidReason
	}
	var out ModerationAccount
	err := store.Write(ctx, db, func(tx *sql.Tx) error {
		current, lookupErr := loadModerationByRef(ctx, tx, reportRef)
		if lookupErr != nil {
			return lookupErr
		}
		if current.Banned {
			out = current
			return nil
		}
		now := time.Now().Unix()
		res, execErr := tx.ExecContext(ctx,
			"UPDATE account_moderation SET banned_at = ?, reason = ? WHERE account_id = ? AND banned_at IS NULL",
			now, reason, current.AccountID)
		if execErr != nil {
			return execErr
		}
		affected, countErr := res.RowsAffected()
		if countErr != nil {
			return countErr
		}
		if affected != 1 {
			return fmt.Errorf("moderation: ban touched %d rows, want exactly one", affected)
		}
		if _, execErr := tx.ExecContext(ctx,
			"UPDATE devices SET revoked_at = ? WHERE account_id = ? AND revoked_at IS NULL",
			now, current.AccountID); execErr != nil {
			return execErr
		}
		if _, execErr := tx.ExecContext(ctx,
			"DELETE FROM pairings WHERE approved_account_id = ? AND state = 'approved'",
			current.AccountID); execErr != nil {
			return execErr
		}
		updated, lookupErr := loadModerationByRef(ctx, tx, reportRef)
		if lookupErr != nil {
			return lookupErr
		}
		out = updated
		return nil
	})
	if err != nil {
		return ModerationAccount{}, err
	}
	return out, nil
}

// UnbanModerationAccount clears the ban fields for the account
// behind a report reference. Devices revoked by the ban stay
// revoked; the account recovers with its original recovery key.
// The caller owns the exclusive storage lock and database lifetime.
func UnbanModerationAccount(ctx context.Context, db *sql.DB, reportRef string) (ModerationAccount, error) {
	if !validReportRef(reportRef) {
		return ModerationAccount{}, ErrModerationInvalidRef
	}
	var out ModerationAccount
	err := store.Write(ctx, db, func(tx *sql.Tx) error {
		current, lookupErr := loadModerationByRef(ctx, tx, reportRef)
		if lookupErr != nil {
			return lookupErr
		}
		if _, execErr := tx.ExecContext(ctx,
			"UPDATE account_moderation SET banned_at = NULL, reason = NULL WHERE account_id = ?",
			current.AccountID); execErr != nil {
			return execErr
		}
		updated, lookupErr := loadModerationByRef(ctx, tx, reportRef)
		if lookupErr != nil {
			return lookupErr
		}
		out = updated
		return nil
	})
	if err != nil {
		return ModerationAccount{}, err
	}
	return out, nil
}
