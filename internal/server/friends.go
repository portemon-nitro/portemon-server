package server

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/store"
)

const (
	friendCodeSymbols      = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	maxFriendRegistrations = 128
)

// friendIdentity is a detached mutual-friend projection. It is never
// marshaled directly and carries no live presence.
type friendIdentity struct {
	accountID   string
	friendCode  string
	displayName string
}

type friendEntryResponse struct {
	FriendCode  string  `json:"friend_code"`
	Mutual      bool    `json:"mutual"`
	DisplayName *string `json:"display_name"`
	ReportRef   *string `json:"report_ref,omitempty"`
}

type friendRosterResponse struct {
	Friends []friendEntryResponse `json:"friends"`
}

func newFriendCode() (string, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	out := make([]byte, 12)
	for i, b := range raw {
		// The alphabet has 32 symbols, so the low five bits of each
		// random byte are an unbiased index.
		out[i] = friendCodeSymbols[b&31]
	}
	return string(out), nil
}

// normalizeFriendCode uppercases ASCII input and validates the
// twelve-symbol alphabet. Codes are locators, never credentials.
func normalizeFriendCode(raw string) (string, bool) {
	if len(raw) != 12 {
		return "", false
	}
	var builder strings.Builder
	builder.Grow(12)
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		if !strings.ContainsRune(friendCodeSymbols, rune(c)) {
			return "", false
		}
		builder.WriteByte(c)
	}
	return builder.String(), true
}

func (s *Server) ownFriendCode(ctx context.Context, accountID string) (string, error) {
	var code string
	err := s.db.QueryRowContext(ctx,
		"SELECT friend_code FROM accounts WHERE id = ?", accountID).Scan(&code)
	if errors.Is(err, sql.ErrNoRows) {
		return "", notFoundError()
	}
	if err != nil {
		return "", err
	}
	return code, nil
}

// mutualFriends returns detached rows for accounts registered in both
// directions, sorted by friend code.
func (s *Server) mutualFriends(ctx context.Context, accountID string) ([]friendIdentity, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT other.id, other.friend_code, other.display_name
		 FROM friend_registrations mine
		 JOIN friend_registrations theirs
		   ON theirs.account_id = mine.friend_account_id
		  AND theirs.friend_account_id = mine.account_id
		 JOIN accounts other ON other.id = mine.friend_account_id
		 WHERE mine.account_id = ?
		 ORDER BY other.friend_code ASC`, accountID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []friendIdentity{}
	for rows.Next() {
		var row friendIdentity
		if scanErr := rows.Scan(&row.accountID, &row.friendCode, &row.displayName); scanErr != nil {
			return nil, scanErr
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) friendRegistrationAllowed(w http.ResponseWriter, r *http.Request, p principal) bool {
	allowed, retry := s.limiter.allowKeys([]rateKey{
		{key: "friend-reg:account:" + p.accountID, burst: 10, perMinute: 10},
		{key: "friend-reg:ip:" + s.clientKey(r), burst: 10, perMinute: 10},
	})
	if !allowed {
		s.writeRateLimited(w, r, retry)
		return false
	}
	return true
}

// putFriendTx registers the friend identified by code for p
// inside the caller's transaction, returning the entry to send
// and the target account ID so the caller can invalidate pair
// views after commit.
func (s *Server) putFriendTx(ctx context.Context, tx *sql.Tx, p principal, code string, now int64, epoch string) (entry friendEntryResponse, targetID string, err error) {
	if err := requireDeviceValidTx(ctx, tx, p, epoch); err != nil {
		return entry, "", err
	}
	err = tx.QueryRowContext(ctx,
		"SELECT id FROM accounts WHERE friend_code = ?", code).Scan(&targetID)
	if errors.Is(err, sql.ErrNoRows) {
		return entry, "", newAPIError(http.StatusNotFound, "friend_unknown", "friend code is not recognized", false)
	}
	if err != nil {
		return entry, "", err
	}
	if targetID == p.accountID {
		return entry, targetID, conflictError("self_friend", "an account cannot register itself")
	}
	var existing, reverse, roster int
	if err := tx.QueryRowContext(ctx,
		`SELECT
			EXISTS (SELECT 1 FROM friend_registrations WHERE account_id = ? AND friend_account_id = ?),
			EXISTS (SELECT 1 FROM friend_registrations WHERE account_id = ? AND friend_account_id = ?),
			(SELECT COUNT(*) FROM friend_registrations WHERE account_id = ?)`,
		p.accountID, targetID, targetID, p.accountID, p.accountID).Scan(&existing, &reverse, &roster); err != nil {
		return entry, targetID, err
	}
	if existing == 0 {
		if roster >= maxFriendRegistrations {
			return entry, targetID, conflictError("friend_limit", "friend registration limit reached")
		}
		if err := s.checkPhysicalReserveFor(metadataGrowthHeadroom); err != nil {
			return entry, targetID, err
		}
		if _, execErr := tx.ExecContext(ctx,
			"INSERT INTO friend_registrations (account_id, friend_account_id, created_at) VALUES (?, ?, ?)",
			p.accountID, targetID, now); execErr != nil {
			return entry, targetID, execErr
		}
	}
	entry.FriendCode = code
	entry.Mutual = reverse > 0
	if entry.Mutual {
		var name string
		var ref string
		var bannedAt sql.NullInt64
		if err := tx.QueryRowContext(ctx,
			`SELECT a.display_name, m.report_ref, m.banned_at
				 FROM accounts a
				 JOIN account_moderation m ON m.account_id = a.id
				 WHERE a.id = ?`, targetID).Scan(&name, &ref, &bannedAt); err != nil {
			return entry, targetID, err
		}
		if !bannedAt.Valid {
			entry.DisplayName = &name
			entry.ReportRef = &ref
		}
	}
	return entry, targetID, nil
}

func (s *Server) putFriend(w http.ResponseWriter, r *http.Request, rawCode string) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.requireEpoch(w, r) {
		return
	}
	code, valid := normalizeFriendCode(rawCode)
	if !valid {
		s.writeError(w, r, invalidRequest("friend_code is malformed"))
		return
	}
	if !s.friendRegistrationAllowed(w, r, p) {
		return
	}
	var empty emptyRequest
	if err := decodeRequest(w, r, 0, &empty); err != nil {
		s.writeError(w, r, err)
		return
	}
	now := time.Now().Unix()
	var entry friendEntryResponse
	var targetAccountID string
	unlock := s.lockIdentity()
	defer unlock()
	writeErr := store.Write(r.Context(), s.db, func(tx *sql.Tx) error {
		var err error
		entry, targetAccountID, err = s.putFriendTx(r.Context(), tx, p, code, now, s.meta.RecoveryEpoch)
		return err
	})
	// Wake club views of both accounts under the same gate.
	if writeErr == nil && targetAccountID != "" {
		s.dispatchCloseWorks(s.invalidateFriendPairLocked(p.accountID, targetAccountID, true))
	}
	unlock()
	if writeErr != nil {
		s.writeTxError(w, r, "register friend", writeErr)
		return
	}
	s.writeJSON(w, r, http.StatusOK, entry)
}

func (s *Server) deleteFriend(w http.ResponseWriter, r *http.Request, rawCode string) {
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
	code, valid := normalizeFriendCode(rawCode)
	if !valid {
		s.writeError(w, r, invalidRequest("friend_code is malformed"))
		return
	}
	var targetAccountID string
	unlock := s.lockIdentity()
	defer unlock()
	writeErr := store.Write(r.Context(), s.db, func(tx *sql.Tx) error {
		if err := requireDeviceValidTx(r.Context(), tx, p, s.meta.RecoveryEpoch); err != nil {
			return err
		}
		var targetID string
		err := tx.QueryRowContext(r.Context(),
			"SELECT id FROM accounts WHERE friend_code = ?", code).Scan(&targetID)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		targetAccountID = targetID
		_, execErr := tx.ExecContext(r.Context(),
			"DELETE FROM friend_registrations WHERE account_id = ? AND friend_account_id = ?",
			p.accountID, targetID)
		return execErr
	})
	// Cancel pair Wi-Fi work and wake both club views under the
	// same gate as the durable removal.
	if writeErr == nil && targetAccountID != "" {
		s.dispatchCloseWorks(s.invalidateFriendPairLocked(p.accountID, targetAccountID, false))
	}
	unlock()
	if writeErr != nil {
		s.writeTxError(w, r, "remove friend", writeErr)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listFriends(w http.ResponseWriter, r *http.Request) {
	p, ok := s.requireAuth(w, r)
	if !ok {
		return
	}
	if !s.normalAllowed(w, r, p) {
		return
	}
	rows, err := s.db.QueryContext(r.Context(),
		`SELECT other.friend_code, other.display_name,
		 EXISTS (SELECT 1 FROM friend_registrations rev
		         WHERE rev.account_id = mine.friend_account_id
		           AND rev.friend_account_id = mine.account_id) AS mutual,
		 m.report_ref, m.banned_at
		 FROM friend_registrations mine
		 JOIN accounts other ON other.id = mine.friend_account_id
		 JOIN account_moderation m ON m.account_id = other.id
		 WHERE mine.account_id = ?
		 ORDER BY other.friend_code ASC`, p.accountID)
	if err != nil {
		s.log.Error("list friends failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	defer func() { _ = rows.Close() }()
	out := friendRosterResponse{Friends: []friendEntryResponse{}}
	for rows.Next() {
		var entry friendEntryResponse
		var name string
		var mutual int
		var ref sql.NullString
		var bannedAt sql.NullInt64
		if scanErr := rows.Scan(&entry.FriendCode, &name, &mutual, &ref, &bannedAt); scanErr != nil {
			s.log.Error("list friends scan failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", scanErr.Error()))
			s.writeError(w, r, unavailableError())
			return
		}
		entry.Mutual = mutual != 0
		if entry.Mutual && !bannedAt.Valid {
			entry.DisplayName = &name
			if ref.Valid {
				entry.ReportRef = &ref.String
			}
		}
		out.Friends = append(out.Friends, entry)
	}
	if err := rows.Err(); err != nil {
		s.log.Error("list friends failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
		s.writeError(w, r, unavailableError())
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}
