package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/portemon-nitro/portemon-server/internal/config"
	"github.com/portemon-nitro/portemon-server/internal/uuid"
)

// principal is the immutable account/device identity derived from a
// current token for one request. It must not be cached between
// requests or across a wait.
type principal struct {
	accountID string
	deviceID  string
}

const (
	tokenPrefixRecovery = "ptr_"
	tokenPrefixDevice   = "ptd_"
	tokenPrefixPairing  = "ptp_"
	secretBytes         = 32
	secretTextLen       = 47
)

func secretDigest(domain, secret string) []byte {
	h := sha256.New()
	_, _ = h.Write([]byte(domain))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(secret))
	return h.Sum(nil)
}

func mintSecret(prefix, domain string) (string, []byte, error) {
	var raw [secretBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", nil, err
	}
	token := prefix + base64.RawURLEncoding.EncodeToString(raw[:])
	return token, secretDigest(domain, token), nil
}

func validSecretShape(secret, prefix string) bool {
	if len(secret) != secretTextLen || !strings.HasPrefix(secret, prefix) {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(secret[len(prefix):])
	if err != nil || len(decoded) != secretBytes {
		return false
	}
	return base64.RawURLEncoding.EncodeToString(decoded) == secret[len(prefix):]
}

func invalidCredentialsError() *apiError {
	return newAPIError(http.StatusUnauthorized, "invalid_credentials", "invalid credentials", false)
}

func conflictError(code, message string) *apiError {
	return newAPIError(http.StatusConflict, code, message, false)
}

func quotaError(message string) *apiError {
	return newAPIError(http.StatusConflict, "quota_exceeded", message, false)
}

func rateLimitedError() *apiError {
	return newAPIError(http.StatusTooManyRequests, "rate_limited", "rate limit exceeded", true)
}

// authenticate resolves a raw device token to its principal. The
// token must belong to a nonrevoked device issued in the current
// recovery epoch.
func (s *Server) authenticate(ctx context.Context, bearer string) (principal, error) {
	if !validSecretShape(bearer, tokenPrefixDevice) {
		return principal{}, invalidCredentialsError()
	}
	digest := secretDigest("portemon-device-token-v1", bearer)
	var p principal
	err := s.db.QueryRowContext(ctx,
		`SELECT d.account_id, d.id FROM devices d
		 JOIN account_moderation m ON m.account_id = d.account_id
		 WHERE d.token_hash = ? AND d.revoked_at IS NULL AND d.issued_epoch = ? AND m.banned_at IS NULL`,
		digest, s.meta.RecoveryEpoch).Scan(&p.accountID, &p.deviceID)
	if errors.Is(err, sql.ErrNoRows) {
		return principal{}, invalidCredentialsError()
	}
	if err != nil {
		return principal{}, fmt.Errorf("authenticate: %w", err)
	}
	return p, nil
}

// requireDeviceValidTx revalidates the principal inside the same
// transaction that authorizes a durable write, before any receipt
// lookup or mutation. Absence is invalid credentials; a database
// failure is returned raw so callers can distinguish the two.
func requireDeviceValidTx(ctx context.Context, tx *sql.Tx, p principal, epoch string) error {
	var one int
	err := tx.QueryRowContext(ctx,
		`SELECT 1 FROM devices d
		 JOIN account_moderation m ON m.account_id = d.account_id
		 WHERE d.id = ? AND d.account_id = ? AND d.revoked_at IS NULL AND d.issued_epoch = ? AND m.banned_at IS NULL`,
		p.deviceID, p.accountID, epoch).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return invalidCredentialsError()
	}
	if err != nil {
		return err
	}
	return nil
}

func bearerToken(r *http.Request, scheme string) (string, bool) {
	header := r.Header.Get("Authorization")
	name, token, found := strings.Cut(header, " ")
	if !found || !strings.EqualFold(name, scheme) {
		return "", false
	}
	token = strings.TrimSpace(token)
	if token == "" || strings.ContainsAny(token, " \t") {
		return "", false
	}
	return token, true
}

// requireAuth authenticates the request and writes the error envelope
// on failure.
func (s *Server) requireAuth(w http.ResponseWriter, r *http.Request) (principal, bool) {
	token, ok := bearerToken(r, "Bearer")
	if !ok {
		s.writeError(w, r, invalidCredentialsError())
		return principal{}, false
	}
	p, err := s.authenticate(r.Context(), token)
	if err != nil {
		var apiErr *apiError
		if errors.As(err, &apiErr) {
			s.writeError(w, r, err)
		} else {
			s.log.Error("authenticate failed", slog.String("request_id", requestIDFrom(r)), slog.String("error", err.Error()))
			s.writeError(w, r, unavailableError())
		}
		return principal{}, false
	}
	return p, true
}

// requireEpoch enforces the current-epoch precondition for writes.
func (s *Server) requireEpoch(w http.ResponseWriter, r *http.Request) bool {
	if r.Header.Get("X-Portemon-Recovery-Epoch") == s.meta.RecoveryEpoch {
		return true
	}
	err := conflictError("recovery_epoch_changed", "recovery epoch has changed")
	err.Details["recovery_epoch"] = s.meta.RecoveryEpoch
	s.writeError(w, r, err)
	return false
}

// retryCeil converts a wait in seconds to a whole-second Retry-After
// value, rounded up and clamped to at least one second.
func retryCeil(seconds float64) int {
	wait := int(math.Ceil(seconds))
	if wait < 1 {
		return 1
	}
	return wait
}

func (s *Server) writeRateLimited(w http.ResponseWriter, r *http.Request, retryAfterSeconds int) {
	retryAfterSeconds = retryCeil(float64(retryAfterSeconds))
	w.Header().Set("Retry-After", fmt.Sprintf("%d", retryAfterSeconds))
	s.writeError(w, r, rateLimitedError())
}

func storageBudget(cfgBudget int64) int64 {
	if cfgBudget > 0 {
		return cfgBudget
	}
	return config.DefaultStorageBudgetBytes
}

func canonicalUUID(value string) bool {
	parsed, err := uuid.Parse(value)
	return err == nil && !parsed.IsZero()
}

func validTextRunes(value string, min, max int, rejectBidi bool) bool {
	if !utf8.ValidString(value) {
		return false
	}
	count := utf8.RuneCountInString(value)
	if count < min || count > max {
		return false
	}
	for _, ch := range value {
		if unicode.IsControl(ch) {
			return false
		}
		if rejectBidi {
			switch ch {
			case '\u061c', '\u202d', '\u202e', '\u202b', '\u202c', '\u2066', '\u2067', '\u2068', '\u2069', '\u200e', '\u200f':
				return false
			}
		}
	}
	return true
}

func validateDisplayName(value string, minimum int) bool {
	return validTextRunes(value, minimum, 32, false)
}

func formatUnix(sec int64) string {
	return time.Unix(sec, 0).UTC().Format(time.RFC3339)
}

// rateLimiter is the process-local bounded admission state. Buckets
// refill continuously; at most maxRateEntries are retained and idle
// entries expire after ten minutes.
type rateLimiter struct {
	mu         sync.Mutex
	buckets    map[string]*tokenBucket
	failures   map[string]*failureBucket
	maxEntries int
	idleExpiry time.Duration
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

type failureBucket struct {
	count   int
	resetAt time.Time
}

type rateKey struct {
	key       string
	burst     float64
	perMinute float64
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{
		buckets:    map[string]*tokenBucket{},
		failures:   map[string]*failureBucket{},
		maxEntries: 4096,
		idleExpiry: 10 * time.Minute,
	}
}

// allowKeys consumes one token from every bucket or none of them.
func (l *rateLimiter) allowKeys(keys []rateKey) (bool, int) {
	return l.allowKeysAt(keys, time.Now())
}

func (l *rateLimiter) allowKeysAt(keys []rateKey, now time.Time) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sweepLocked(now)
	newKeys := 0
	seenNew := map[string]bool{}
	for _, k := range keys {
		if _, exists := l.buckets[k.key]; !exists && !seenNew[k.key] {
			seenNew[k.key] = true
			newKeys++
		}
	}
	if !l.roomLocked(len(l.buckets), newKeys) {
		return false, 60
	}
	for _, k := range keys {
		b, exists := l.buckets[k.key]
		if !exists {
			b = &tokenBucket{tokens: k.burst, last: now}
			l.buckets[k.key] = b
		}
		if now.Sub(b.last) > l.idleExpiry {
			b.tokens = k.burst
		}
		elapsed := now.Sub(b.last).Seconds()
		if elapsed > 0 {
			b.tokens = math.Min(k.burst, b.tokens+elapsed*k.perMinute/60)
			b.last = now
		}
	}
	retry := 0
	for _, k := range keys {
		b := l.buckets[k.key]
		if b.tokens < 1 {
			need := (1 - b.tokens) * 60 / k.perMinute
			wait := retryCeil(need)
			if wait > retry {
				retry = wait
			}
		}
	}
	if retry > 0 {
		return false, retry
	}
	for _, k := range keys {
		l.buckets[k.key].tokens--
	}
	return true, 0
}

// roomLocked reports whether current entries plus newKeys distinct
// new keys fit within maxEntries. The caller must hold mu.
func (l *rateLimiter) roomLocked(current, newKeys int) bool {
	return current+newKeys <= l.maxEntries
}

func (l *rateLimiter) sweepLocked(now time.Time) {
	// Expire stale entries opportunistically only when the map is
	// large; small maps simply reuse the idle reset above.
	if len(l.buckets) < 512 {
		return
	}
	for key, b := range l.buckets {
		if now.Sub(b.last) > l.idleExpiry {
			delete(l.buckets, key)
		}
	}
}

// Pairing approval attempts are reserved atomically before any
// database lookup. Every attempt counts (pairing is rare), so
// concurrent wrong-code guesses cannot all pass a check that is
// only recorded after failure.
const (
	approveFailureLimit  = 5
	approveFailureWindow = 5 * time.Minute
)

func (l *rateLimiter) reserveApproveAttempt(keys []string, now time.Time) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for key, b := range l.failures {
		if now.After(b.resetAt) {
			delete(l.failures, key)
		}
	}
	newKeys := 0
	seenNew := map[string]bool{}
	for _, key := range keys {
		if _, exists := l.failures[key]; !exists && !seenNew[key] {
			seenNew[key] = true
			newKeys++
		}
	}
	if !l.roomLocked(len(l.failures), newKeys) {
		return false, 60
	}
	retry := 0
	for _, key := range keys {
		if b, exists := l.failures[key]; exists && b.count >= approveFailureLimit {
			wait := retryCeil(b.resetAt.Sub(now).Seconds())
			if wait > retry {
				retry = wait
			}
		}
	}
	if retry > 0 {
		return false, retry
	}
	for _, key := range keys {
		if b, exists := l.failures[key]; exists {
			b.count++
		} else {
			l.failures[key] = &failureBucket{count: 1, resetAt: now.Add(approveFailureWindow)}
		}
	}
	return true, 0
}

// clientKey identifies the admission peer. A forwarded address is
// honored only from a trusted peer: a loopback transport peer, or
// an exact configured proxy IP/CIDR (PORTEMON_TRUSTED_PROXIES).
// Arbitrary direct clients cannot spoof it, and an unconfigured
// private-network peer is not trusted by default. IPv6 peers
// coalesce to their /64.
func (s *Server) clientKey(r *http.Request) string {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		host = h
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return "unknown"
	}
	if s.peerTrusted(addr) {
		if forwarded := r.Header.Get("X-Forwarded-For"); forwarded != "" {
			first, _, _ := strings.Cut(forwarded, ",")
			if parsed, parseErr := netip.ParseAddr(strings.TrimSpace(first)); parseErr == nil {
				addr = parsed
			}
		}
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}
	raw := addr.As16()
	for i := 8; i < 16; i++ {
		raw[i] = 0
	}
	return netip.AddrFrom16(raw).String()
}

func (s *Server) peerTrusted(addr netip.Addr) bool {
	if addr.IsLoopback() {
		return true
	}
	peer := addr.Unmap()
	for _, proxy := range s.cfg.TrustedProxies {
		if proxy.Contains(peer) {
			return true
		}
	}
	return false
}
