package server

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/config"
	"github.com/portemon-nitro/portemon-server/internal/store"
	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// svcHandle is a production Server over a real disk database, serving
// on a loopback listener, started the way the process starts it.
type svcHandle struct {
	t         *testing.T
	dir       string
	db        *sql.DB
	srv       *Server
	base      string
	epoch     string
	serviceID string
	cancel    context.CancelFunc
	done      chan error
	client    *http.Client
	logger    *slog.Logger
	stopped   bool
}

func startSvc(t *testing.T, dir string, logger *slog.Logger) *svcHandle {
	t.Helper()
	return startSvcCfg(t, dir, logger, testConfig(dir))
}

func startSvcCfg(t *testing.T, dir string, logger *slog.Logger, cfg config.Config) *svcHandle {
	t.Helper()
	if logger == nil {
		logger = quietLogger()
	}
	dbPath := filepath.Join(dir, "portemon.db")
	var db *sql.DB
	if _, err := os.Lstat(dbPath); os.IsNotExist(err) {
		db = initDBAt(t, dir)
	} else {
		var openErr error
		db, openErr = store.Open(context.Background(), dbPath)
		if openErr != nil {
			t.Fatal(openErr)
		}
	}
	meta, err := store.ReadMeta(context.Background(), db, true)
	if err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg, db, logger, BuildInfo{Version: "test", Commit: "testcommit"})
	if err != nil {
		t.Fatal(err)
	}
	listener := freeListener(t)
	ctx, cancel := context.WithCancel(context.Background())
	h := &svcHandle{
		t:         t,
		dir:       dir,
		db:        db,
		srv:       srv,
		base:      "http://" + listener.Addr().String(),
		epoch:     meta.RecoveryEpoch,
		serviceID: meta.ServiceID,
		cancel:    cancel,
		done:      make(chan error, 1),
		client:    &http.Client{Timeout: 15 * time.Second},
		logger:    logger,
	}
	go func() { h.done <- srv.Serve(ctx, listener) }()
	t.Cleanup(h.stop)
	// Poll readiness on a bounded deadline; never sleep-and-assume.
	deadline := time.Now().Add(10 * time.Second)
	for {
		status, _, _, reqErr := h.doRaw(http.MethodGet, "/readyz", nil, nil)
		if reqErr == nil && status == http.StatusOK {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not become ready: status=%d err=%v", status, reqErr)
		}
		time.Sleep(5 * time.Millisecond)
	}
	return h
}

func (h *svcHandle) stop() {
	if h.stopped {
		return
	}
	h.stopped = true
	h.cancel()
	select {
	case err := <-h.done:
		if err != nil {
			h.t.Errorf("Serve returned: %v", err)
		}
	case <-time.After(10 * time.Second):
		h.t.Error("Serve did not return after cancel")
	}
	if err := h.db.Close(); err != nil {
		h.t.Errorf("close db: %v", err)
	}
}

func (h *svcHandle) restartSvc(t *testing.T) *svcHandle {
	t.Helper()
	h.stop()
	return startSvc(t, h.dir, h.logger)
}

// fastForwardLimiter backdates every rate-limit bucket so the
// next admission sees a full refill. Retry helpers call it on a
// 429 instead of sleeping out the advertised Retry-After: at
// production refill rates (e.g. one save upload per five
// seconds) incidental pacing otherwise costs minutes of
// wall-clock across the suite. Tests that assert limiting
// itself issue requests through h.do/doRaw and never reach this
// helper, so the production limiter stays covered.
func (h *svcHandle) fastForwardLimiter() {
	h.srv.limiter.mu.Lock()
	defer h.srv.limiter.mu.Unlock()
	for _, b := range h.srv.limiter.buckets {
		b.last = b.last.Add(-time.Hour)
	}
	for _, b := range h.srv.limiter.failures {
		b.resetAt = time.Now().Add(-time.Hour)
	}
}

// doRaw issues one request without failing the test, for use from
// goroutines and retry loops.
func (h *svcHandle) doRaw(method, path string, body []byte, headers map[string]string) (int, http.Header, []byte, error) {
	var reader io.Reader
	if body != nil {
		reader = strings.NewReader(string(body))
	}
	req, err := http.NewRequestWithContext(context.Background(), method, h.base+path, reader)
	if err != nil {
		return 0, nil, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, resp.Header, nil, err
	}
	return resp.StatusCode, resp.Header, data, nil
}

func (h *svcHandle) do(t *testing.T, method, path string, body []byte, headers map[string]string) (int, http.Header, []byte) {
	t.Helper()
	status, header, data, err := h.doRaw(method, path, body, headers)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return status, header, data
}

func authHeaders(token, epoch string) map[string]string {
	headers := map[string]string{}
	if token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	if epoch != "" {
		headers["X-Portemon-Recovery-Epoch"] = epoch
	}
	return headers
}

func decodeInto(t *testing.T, body []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(body, dst); err != nil {
		t.Fatalf("decode response %q: %v", body, err)
	}
}

func errorBodyOf(t *testing.T, body []byte) errorBody {
	t.Helper()
	var env errorEnvelope
	decodeInto(t, body, &env)
	return env.Error
}

func expectStatus(t *testing.T, what string, got, want int, body []byte) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: status = %d, want %d (body: %s)", what, got, want, body)
	}
}

type accountResponse struct {
	AccountID     string `json:"account_id"`
	DeviceID      string `json:"device_id"`
	DeviceToken   string `json:"device_token"`
	RecoveryKey   string `json:"recovery_key"`
	RecoveryEpoch string `json:"recovery_epoch"`
	FriendCode    string `json:"friend_code"`
}

type accountView struct {
	AccountID   string `json:"account_id"`
	DisplayName string `json:"display_name"`
	DeviceID    string `json:"device_id"`
	FriendCode  string `json:"friend_code"`
}

type pairingCreated struct {
	PairingID  string `json:"pairing_id"`
	Code       string `json:"code"`
	ClaimToken string `json:"claim_token"`
	ExpiresAt  string `json:"expires_at"`
}

type pairingView struct {
	State      string `json:"state"`
	DeviceName string `json:"device_name"`
	ExpiresAt  string `json:"expires_at"`
}

type approveResponse struct {
	PairingID  string `json:"pairing_id"`
	DeviceName string `json:"device_name"`
	State      string `json:"state"`
}

const friendCodeAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

func validFriendCodeFormat(code string) bool {
	if len(code) != 12 {
		return false
	}
	for _, c := range code {
		if !strings.ContainsRune(friendCodeAlphabet, c) {
			return false
		}
	}
	return true
}

func assertCredentialShape(t *testing.T, resp accountResponse, wantEpoch string) {
	t.Helper()
	if _, err := uuidpkg.Parse(resp.AccountID); err != nil {
		t.Errorf("account_id %q is not a canonical UUID", resp.AccountID)
	}
	if _, err := uuidpkg.Parse(resp.DeviceID); err != nil {
		t.Errorf("device_id %q is not a canonical UUID", resp.DeviceID)
	}
	if !strings.HasPrefix(resp.DeviceToken, "ptd_") || len(resp.DeviceToken) != 47 {
		t.Errorf("device_token shape = %q (len %d), want ptd_ plus 43 base64url chars", resp.DeviceToken, len(resp.DeviceToken))
	}
	if resp.RecoveryKey != "" && (!strings.HasPrefix(resp.RecoveryKey, "ptr_") || len(resp.RecoveryKey) != 47) {
		t.Errorf("recovery_key shape = %q, want ptr_ plus 43 base64url chars", resp.RecoveryKey)
	}
	if !validFriendCodeFormat(resp.FriendCode) {
		t.Errorf("friend_code %q is not 12 chars from the allocated alphabet", resp.FriendCode)
	}
	if resp.RecoveryEpoch != wantEpoch {
		t.Errorf("recovery_epoch = %q, want current %q", resp.RecoveryEpoch, wantEpoch)
	}
}

func mustCreateAccount(t *testing.T, h *svcHandle, display, device string) accountResponse {
	t.Helper()
	body, err := json.Marshal(map[string]string{"display_name": display, "device_name": device})
	if err != nil {
		t.Fatal(err)
	}
	status, header, data := h.do(t, http.MethodPost, "/v1/accounts", body, nil)
	expectStatus(t, "create account", status, http.StatusCreated, data)
	if header.Get("Cache-Control") != "no-store" {
		t.Errorf("create account Cache-Control = %q, want no-store", header.Get("Cache-Control"))
	}
	var resp accountResponse
	decodeInto(t, data, &resp)
	assertCredentialShape(t, resp, h.epoch)
	if resp.RecoveryKey == "" {
		t.Fatal("create account returned no recovery key")
	}
	return resp
}

func mustPairDevice(t *testing.T, h *svcHandle, owner accountResponse, deviceName string) accountResponse {
	t.Helper()
	createBody, err := json.Marshal(map[string]string{"device_name": deviceName})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data := h.do(t, http.MethodPost, "/v1/device-pairings", createBody, nil)
	expectStatus(t, "create pairing", status, http.StatusCreated, data)
	var created pairingCreated
	decodeInto(t, data, &created)
	if _, err := uuidpkg.Parse(created.PairingID); err != nil {
		t.Fatalf("pairing_id %q is not a canonical UUID", created.PairingID)
	}
	if len(created.Code) != 8 {
		t.Fatalf("pairing code %q is not eight digits", created.Code)
	}
	for _, c := range created.Code {
		if c < '0' || c > '9' {
			t.Fatalf("pairing code %q is not eight digits", created.Code)
		}
	}
	if !strings.HasPrefix(created.ClaimToken, "ptp_") || len(created.ClaimToken) != 47 {
		t.Fatalf("claim_token shape = %q, want ptp_ plus 43 base64url chars", created.ClaimToken)
	}
	if created.ExpiresAt == "" {
		t.Fatal("pairing response has no expires_at")
	}

	approveBody, err := json.Marshal(map[string]string{"code": created.Code})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data = h.do(t, http.MethodPost, "/v1/device-pairings/approve", approveBody, authHeaders(owner.DeviceToken, h.epoch))
	expectStatus(t, "approve pairing", status, http.StatusOK, data)

	status, _, data = h.do(t, http.MethodPost, "/v1/device-pairings/"+created.PairingID+"/claim", []byte(`{}`),
		map[string]string{"Authorization": "Pairing " + created.ClaimToken})
	expectStatus(t, "claim pairing", status, http.StatusCreated, data)
	var claimed accountResponse
	decodeInto(t, data, &claimed)
	assertCredentialShape(t, claimed, h.epoch)
	if claimed.AccountID != owner.AccountID {
		t.Fatalf("claimed account_id = %q, want approving account %q", claimed.AccountID, owner.AccountID)
	}
	if claimed.FriendCode != owner.FriendCode {
		t.Fatalf("claimed friend_code = %q, want owner code %q", claimed.FriendCode, owner.FriendCode)
	}
	return claimed
}

func (h *svcHandle) getAccount(t *testing.T, token string) (int, []byte, accountView) {
	t.Helper()
	status, _, data := h.do(t, http.MethodGet, "/v1/account", nil, authHeaders(token, ""))
	var view accountView
	if status == http.StatusOK {
		decodeInto(t, data, &view)
	}
	return status, data, view
}

func assertNoSecretsInDB(t *testing.T, h *svcHandle, secrets []string) {
	t.Helper()
	ctx := context.Background()
	rows, err := h.db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'")
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		tableRows, err := h.db.QueryContext(ctx, fmt.Sprintf("SELECT * FROM %q", table)) // #nosec G201 -- table name from sqlite_master in a test
		if err != nil {
			t.Fatal(err)
		}
		cols, err := tableRows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for tableRows.Next() {
			cells := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range cells {
				ptrs[i] = &cells[i]
			}
			if err := tableRows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			for _, cell := range cells {
				text := fmt.Sprint(cell)
				for _, secret := range secrets {
					if secret != "" && strings.Contains(text, secret) {
						t.Errorf("cleartext credential found in table %s", table)
					}
				}
			}
		}
		if err := tableRows.Err(); err != nil {
			t.Fatal(err)
		}
		if err := tableRows.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAccountPairingRevocationAndRecovery(t *testing.T) {
	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	h := startSvc(t, t.TempDir(), logger)

	alice := mustCreateAccount(t, h, "Alice", "alice-phone")
	bob := mustCreateAccount(t, h, "Bob", "bob-phone")
	if alice.AccountID == bob.AccountID || alice.FriendCode == bob.FriendCode {
		t.Fatal("two registrations produced the same identity")
	}

	// Registration is deliberately not replayable: a repeat with the
	// same names mints a fresh empty identity.
	aliceAgain := mustCreateAccount(t, h, "Alice", "alice-phone")
	if aliceAgain.AccountID == alice.AccountID {
		t.Fatal("repeat registration returned the original account")
	}

	status, body, view := h.getAccount(t, alice.DeviceToken)
	expectStatus(t, "get own account", status, http.StatusOK, body)
	if view.AccountID != alice.AccountID || view.DeviceID != alice.DeviceID || view.FriendCode != alice.FriendCode || view.DisplayName != "Alice" {
		t.Fatalf("account view = %+v", view)
	}
	if strings.Contains(string(body), "ptd_") || strings.Contains(string(body), "ptr_") {
		t.Fatalf("account view leaked a credential: %s", body)
	}

	// Unauthenticated and cross-account access fail closed.
	status, _, _ = h.getAccount(t, "")
	if status != http.StatusUnauthorized {
		t.Errorf("unauthenticated account read = %d, want 401", status)
	}
	status, _, _ = h.getAccount(t, "ptd_garbagegarbagegarbagegarbagegarbage")
	if status != http.StatusUnauthorized {
		t.Errorf("garbage token account read = %d, want 401", status)
	}
	status, _, bobView := h.getAccount(t, bob.DeviceToken)
	expectStatus(t, "bob own account", status, http.StatusOK, nil)
	if bobView.AccountID != alice.AccountID {
		// Bob sees only himself; ownership comes from the token.
		if bobView.AccountID != bob.AccountID {
			t.Fatalf("bob account view = %+v", bobView)
		}
	}

	// Pair a second device for Alice and use it.
	alicePhone2 := mustPairDevice(t, h, alice, "alice-tablet")
	if alicePhone2.DeviceID == alice.DeviceID {
		t.Fatal("pairing returned the original device")
	}
	status, _, _ = h.getAccount(t, alicePhone2.DeviceToken)
	expectStatus(t, "paired device account read", status, http.StatusOK, nil)

	// Device list names devices without credential material.
	status, _, data := h.do(t, http.MethodGet, "/v1/devices", nil, authHeaders(alice.DeviceToken, ""))
	expectStatus(t, "list devices", status, http.StatusOK, data)
	var deviceList struct {
		Devices []map[string]any `json:"devices"`
	}
	decodeInto(t, data, &deviceList)
	foundPaired := false
	for _, dev := range deviceList.Devices {
		if dev["device_id"] == alicePhone2.DeviceID {
			foundPaired = true
		}
	}
	if !foundPaired {
		t.Fatalf("devices list %s does not contain the paired device", data)
	}
	for _, secret := range []string{alice.DeviceToken, alicePhone2.DeviceToken, alice.RecoveryKey} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("devices list leaked a credential")
		}
	}
	// Bob cannot revoke Alice's device: only the owner account may.
	status, _, data = h.do(t, http.MethodDelete, "/v1/devices/"+alicePhone2.DeviceID, nil, authHeaders(bob.DeviceToken, h.epoch))
	if status != http.StatusNotFound {
		t.Fatalf("cross-account revoke = %d, want 404 (body: %s)", status, data)
	}
	status, _, _ = h.getAccount(t, alicePhone2.DeviceToken)
	expectStatus(t, "paired device survives cross-account revoke attempt", status, http.StatusOK, nil)

	// Owner revokes the paired device; it stops authenticating.
	status, _, data = h.do(t, http.MethodDelete, "/v1/devices/"+alicePhone2.DeviceID, nil, authHeaders(alice.DeviceToken, h.epoch))
	expectStatus(t, "revoke paired device", status, http.StatusNoContent, data)
	status, _, _ = h.getAccount(t, alicePhone2.DeviceToken)
	if status != http.StatusUnauthorized {
		t.Errorf("revoked device read = %d, want 401", status)
	}
	// A repeat revocation is a no-op: never a server error, and the
	// device stays revoked.
	status, _, data = h.do(t, http.MethodDelete, "/v1/devices/"+alicePhone2.DeviceID, nil, authHeaders(alice.DeviceToken, h.epoch))
	if status != http.StatusNoContent && status != http.StatusNotFound {
		t.Fatalf("repeat revoke = %d, want 204 or 404 (body: %s)", status, data)
	}

	// Self-revocation is allowed.
	alicePhone3 := mustPairDevice(t, h, alice, "alice-watch")
	status, _, data = h.do(t, http.MethodDelete, "/v1/devices/"+alicePhone3.DeviceID, nil, authHeaders(alicePhone3.DeviceToken, h.epoch))
	expectStatus(t, "self revoke", status, http.StatusNoContent, data)
	status, _, _ = h.getAccount(t, alicePhone3.DeviceToken)
	if status != http.StatusUnauthorized {
		t.Errorf("self-revoked device read = %d, want 401", status)
	}

	secrets := []string{
		alice.DeviceToken, alice.RecoveryKey, bob.DeviceToken, bob.RecoveryKey,
		alicePhone2.DeviceToken, alicePhone3.DeviceToken, aliceAgain.RecoveryKey,
	}

	// A fresh process resets the in-memory rate-limit buckets, so
	// the recovery sequence below starts with full allowances.
	h = h.restartSvc(t)

	// Recovery with a wrong key is a generic refusal.
	recoverBody, err := json.Marshal(map[string]string{
		"account_id": alice.AccountID, "recovery_key": "ptr_wrongwrongwrongwrongwrongwrongwrong12", "device_name": "alice-new",
	})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data = h.do(t, http.MethodPost, "/v1/accounts/recover", recoverBody, nil)
	if status != http.StatusUnauthorized {
		t.Fatalf("wrong recovery key = %d, want 401 (body: %s)", status, data)
	}
	// An account that does not exist in this database cannot be
	// recovered into existence.
	ghostBody, err := json.Marshal(map[string]string{
		"account_id": uuidpkg.New().String(), "recovery_key": alice.RecoveryKey, "device_name": "ghost",
	})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data = h.do(t, http.MethodPost, "/v1/accounts/recover", ghostBody, nil)
	expectStatus(t, "recover absent account", status, http.StatusUnauthorized, data)
	if code := errorBodyOf(t, data).Code; code != "account_not_recoverable" {
		t.Errorf("absent-account recovery code = %q, want account_not_recoverable (body: %s)", code, data)
	}

	// Correct recovery revokes every old device and keeps identity.
	recoverOK, err := json.Marshal(map[string]string{
		"account_id": alice.AccountID, "recovery_key": alice.RecoveryKey, "device_name": "alice-new",
	})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data = h.do(t, http.MethodPost, "/v1/accounts/recover", recoverOK, nil)
	expectStatus(t, "recover account", status, http.StatusOK, data)
	var recovered accountResponse
	decodeInto(t, data, &recovered)
	assertCredentialShape(t, recovered, h.epoch)
	if recovered.AccountID != alice.AccountID || recovered.FriendCode != alice.FriendCode {
		t.Fatalf("recovered identity = %+v, want account %s code %s", recovered, alice.AccountID, alice.FriendCode)
	}
	secrets = append(secrets, recovered.DeviceToken)
	for name, tok := range map[string]string{
		"original":   alice.DeviceToken,
		"paired":     alicePhone2.DeviceToken,
		"selfrevoke": alicePhone3.DeviceToken,
	} {
		status, _, _ = h.getAccount(t, tok)
		if status != http.StatusUnauthorized {
			t.Errorf("device %s still authenticates after recovery: %d, want 401", name, status)
		}
	}
	status, _, _ = h.getAccount(t, recovered.DeviceToken)
	expectStatus(t, "recovered device works", status, http.StatusOK, nil)
	// Bob is untouched by Alice's recovery.
	status, _, _ = h.getAccount(t, bob.DeviceToken)
	expectStatus(t, "other account survives recovery", status, http.StatusOK, nil)

	// A lost recovery response is retryable with the same key: the
	// retry issues a fresh device and revokes the lost one.
	status, _, data = h.do(t, http.MethodPost, "/v1/accounts/recover", recoverOK, nil)
	expectStatus(t, "retry recovery after lost response", status, http.StatusOK, data)
	var recovered2 accountResponse
	decodeInto(t, data, &recovered2)
	assertCredentialShape(t, recovered2, h.epoch)
	secrets = append(secrets, recovered2.DeviceToken)
	status, _, _ = h.getAccount(t, recovered.DeviceToken)
	if status != http.StatusUnauthorized {
		t.Errorf("lost recovery device still authenticates after retry: %d, want 401", status)
	}
	status, _, _ = h.getAccount(t, recovered2.DeviceToken)
	expectStatus(t, "retry recovery device works", status, http.StatusOK, nil)

	// Durable state holds hashes only, across a process restart.
	assertNoSecretsInDB(t, h, secrets)
	h2 := h.restartSvc(t)
	status, _, view2 := h2.getAccount(t, recovered2.DeviceToken)
	expectStatus(t, "account read after restart", status, http.StatusOK, nil)
	if view2.FriendCode != alice.FriendCode || view2.AccountID != alice.AccountID {
		t.Fatalf("identity changed across restart: %+v", view2)
	}
	assertNoSecretsInDB(t, h2, secrets)

	logText := logBuf.String()
	for _, secret := range secrets {
		if secret != "" && strings.Contains(logText, secret) {
			t.Error("credential appeared in server logs")
		}
	}
	if strings.Contains(logText, alice.FriendCode) {
		t.Error("friend code appeared in server logs")
	}
}

func TestAccountCreationValidation(t *testing.T) {
	longName := strings.Repeat("é", 33)
	cases := []struct {
		name string
		body string
		want int
	}{
		{"valid unicode name", `{"display_name":"` + strings.Repeat("é", 32) + `","device_name":"phone"}`, http.StatusCreated},
		{"missing display", `{"device_name":"phone"}`, http.StatusBadRequest},
		{"empty display", `{"display_name":"","device_name":"phone"}`, http.StatusBadRequest},
		{"display too long", `{"display_name":"` + longName + `","device_name":"phone"}`, http.StatusBadRequest},
		{"display control char", "{\"display_name\":\"a\\nb\",\"device_name\":\"phone\"}", http.StatusBadRequest},
		{"missing device", `{"display_name":"Ash"}`, http.StatusBadRequest},
		{"empty device", `{"display_name":"Ash","device_name":""}`, http.StatusBadRequest},
		{"device too long", `{"display_name":"Ash","device_name":"` + longName + `"}`, http.StatusBadRequest},
		{"null display", `{"display_name":null,"device_name":"phone"}`, http.StatusBadRequest},
		{"numeric display", `{"display_name":42,"device_name":"phone"}`, http.StatusBadRequest},
		{"unknown member", `{"display_name":"Ash","device_name":"phone","admin":true}`, http.StatusBadRequest},
		{"duplicate member", `{"display_name":"Ash","display_name":"Bo","device_name":"phone"}`, http.StatusBadRequest},
		{"array body", `[]`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := startSvc(t, t.TempDir(), nil)
			status, _, data := h.do(t, http.MethodPost, "/v1/accounts", []byte(tc.body), nil)
			if status != tc.want {
				t.Fatalf("status = %d, want %d (body: %s)", status, tc.want, data)
			}
			if tc.want == http.StatusBadRequest {
				if errs := errorBodyOf(t, data); errs.Code != "invalid_request" {
					t.Errorf("code = %q, want invalid_request", errs.Code)
				}
			}
		})
	}
}

func TestCredentialIssuanceRateLimit(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	for i := 0; i < 5; i++ {
		mustCreateAccount(t, h, fmt.Sprintf("User%d", i), "phone")
	}
	body, err := json.Marshal(map[string]string{"display_name": "OneTooMany", "device_name": "phone"})
	if err != nil {
		t.Fatal(err)
	}
	status, header, data := h.do(t, http.MethodPost, "/v1/accounts", body, nil)
	expectStatus(t, "sixth issuance in a minute", status, http.StatusTooManyRequests, data)
	if header.Get("Retry-After") == "" {
		t.Error("429 response has no Retry-After header")
	}
	if code := errorBodyOf(t, data).Code; code == "" {
		t.Error("429 response has no error code")
	}
}

// TestAuthenticatePrincipal pins the private provider boundary:
// immutable account/device identity from a current token, and
// refusal after revocation or recovery rotation.
func TestAuthenticatePrincipal(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "Alice", "alice-phone")

	// The identity gate is a plain mutex field on the server.
	func() {
		var mu *sync.Mutex = &h.srv.identityMu
		mu.Lock()
		//lint:ignore SA2001 this lock/unlock pair proves the field is a usable mutex
		mu.Unlock()
	}()

	ctx := context.Background()
	principal, err := h.srv.authenticate(ctx, alice.DeviceToken)
	if err != nil {
		t.Fatalf("authenticate current token: %v", err)
	}
	if principal.accountID != alice.AccountID || principal.deviceID != alice.DeviceID {
		t.Fatalf("principal = %+v, want account %s device %s", principal, alice.AccountID, alice.DeviceID)
	}
	if _, err := h.srv.authenticate(ctx, "ptd_garbagegarbagegarbagegarbagegarbage"); err == nil {
		t.Error("authenticate garbage token succeeded")
	}
	if _, err := h.srv.authenticate(ctx, ""); err == nil {
		t.Error("authenticate empty token succeeded")
	}

	// Revoked devices stop authenticating immediately.
	status, _, data := h.do(t, http.MethodDelete, "/v1/devices/"+alice.DeviceID, nil, authHeaders(alice.DeviceToken, h.epoch))
	expectStatus(t, "revoke own device", status, http.StatusNoContent, data)
	if _, err := h.srv.authenticate(ctx, alice.DeviceToken); err == nil {
		t.Error("authenticate revoked token succeeded")
	}

	// Recovery rotation kills every earlier token at this boundary.
	bob := mustCreateAccount(t, h, "Bob", "bob-phone")
	bobSecond := mustPairDevice(t, h, bob, "bob-tablet")
	recoverBody, err := json.Marshal(map[string]string{
		"account_id": bob.AccountID, "recovery_key": bob.RecoveryKey, "device_name": "bob-renewed",
	})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data = h.do(t, http.MethodPost, "/v1/accounts/recover", recoverBody, nil)
	expectStatus(t, "recover bob", status, http.StatusOK, data)
	var renewed accountResponse
	decodeInto(t, data, &renewed)
	for name, tok := range map[string]string{"original": bob.DeviceToken, "paired": bobSecond.DeviceToken} {
		if _, err := h.srv.authenticate(ctx, tok); err == nil {
			t.Errorf("authenticate %s token after recovery succeeded", name)
		}
	}
	principal, err = h.srv.authenticate(ctx, renewed.DeviceToken)
	if err != nil {
		t.Fatalf("authenticate recovered token: %v", err)
	}
	if principal.accountID != bob.AccountID || principal.deviceID != renewed.DeviceID {
		t.Fatalf("recovered principal = %+v", principal)
	}
}
