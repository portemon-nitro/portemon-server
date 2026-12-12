package server

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// TestProtocolFixturesSyntheticClients drives the documented
// two-device example entirely from the secret-free fixture files:
// create an account, pair a second device, publish the fixture
// save, read it back byte-identically from the other device, and
// lose a competing write at the same base revision.
func TestProtocolFixturesSyntheticClients(t *testing.T) {
	fixtureDir := filepath.Join("..", "..", "testdata", "protocol", "saves")
	readFixture := func(name string) []byte {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(fixtureDir, name)) // #nosec G304 -- test-only fixture path
		if err != nil {
			t.Fatal(err)
		}
		for _, prefix := range []string{"ptd_", "ptr_", "ptp_"} {
			if strings.Contains(string(data), prefix) {
				t.Fatalf("fixture %s contains credential-shaped material", name)
			}
		}
		return data
	}

	h := startSvc(t, t.TempDir(), nil)

	// Device one: account creation from the fixture body.
	status, _, data := h.do(t, http.MethodPost, "/v1/accounts", readFixture("account-create.request.json"), nil)
	expectStatus(t, "fixture account create", status, http.StatusCreated, data)
	var first accountResponse
	decodeInto(t, data, &first)
	assertCredentialShape(t, first, h.epoch)

	// Pair device two through the fixture pairing body.
	status, _, data = h.do(t, http.MethodPost, "/v1/device-pairings", readFixture("pairing-create.request.json"), nil)
	expectStatus(t, "fixture pairing create", status, http.StatusCreated, data)
	var created pairingCreated
	decodeInto(t, data, &created)
	status, data = approvePairing(t, h, first, created.Code)
	expectStatus(t, "fixture pairing approve", status, http.StatusOK, data)
	status, data, _ = claimPairing(t, h, created.PairingID, created.ClaimToken)
	expectStatus(t, "fixture pairing claim", status, http.StatusCreated, data)
	var second accountResponse
	decodeInto(t, data, &second)
	if second.AccountID != first.AccountID {
		t.Fatalf("paired fixture device account = %q, want %q", second.AccountID, first.AccountID)
	}

	// Publish the fixture save exactly as written. The fixture is
	// self-anchoring: its digest must match its payload bytes.
	var fixture struct {
		SaveID  string              `json:"save_id"`
		Request saveEnvelopeRequest `json:"request"`
	}
	decodeInto(t, readFixture("save-put-first.request.json"), &fixture)
	payload, err := base64.StdEncoding.DecodeString(fixture.Request.PayloadBase64)
	if err != nil {
		t.Fatalf("fixture payload_base64 does not decode: %v", err)
	}
	sum := sha256.Sum256(payload)
	if hex.EncodeToString(sum[:]) != fixture.Request.SHA256 {
		t.Fatal("fixture sha256 does not match fixture payload")
	}
	fixtureBody, err := json.Marshal(fixture.Request)
	if err != nil {
		t.Fatal(err)
	}
	resp := mustPutSave(t, h, first, fixture.SaveID, randomKey(t), fixtureBody)
	if resp.Revision != "1" {
		t.Fatalf("fixture put revision = %q, want 1", resp.Revision)
	}

	// Device two downloads the identical bytes.
	view := mustGetSave(t, h, second.DeviceToken, fixture.SaveID, "")
	assertPayload(t, view, payload)

	// Device two now tries to overwrite at the same base: conflict,
	// and device one's bytes remain authoritative.
	status, _, data = putSaveDo(t, h, second.DeviceToken, fixture.SaveID, randomKey(t), saveBody(t, "0", "0", []byte("fixture-rival")), nil)
	if status != http.StatusConflict {
		t.Fatalf("second device stale put = %d, want 409 (body: %s)", status, data)
	}
	view = mustGetSave(t, h, second.DeviceToken, fixture.SaveID, "")
	assertPayload(t, view, payload)

	// The shipped presence-join example is likewise secret-free
	// and accepted once its playthrough and trainer are bound to
	// a real player.
	presenceData, err := os.ReadFile(filepath.Join("..", "..", "testdata", "protocol", "online", "presence-join.request.json")) // #nosec G304 -- test-only fixture path
	if err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{"ptd_", "ptr_", "ptp_"} {
		if strings.Contains(string(presenceData), prefix) {
			t.Fatal("presence fixture contains credential-shaped material")
		}
	}
	var presenceFixture map[string]any
	decodeInto(t, presenceData, &presenceFixture)
	if presenceFixture["facility"] != "union_room" || presenceFixture["trade_seq"] != "0" {
		t.Fatalf("presence fixture shape = %v", presenceFixture)
	}
	alice := newOnlinePlayer(t, h, "Alice", "alice-phone", "Ally")
	presenceFixture["playthrough_id"] = alice.playthrough
	presenceFixture["profile"].(map[string]any)["trainer_name"] = alice.trainer
	joinBody, err := json.Marshal(presenceFixture)
	if err != nil {
		t.Fatal(err)
	}
	status, _, data = onlineDo(t, h, http.MethodPost, "/v1/presences", joinBody, mutationHeaders(alice.acct.DeviceToken, h.epoch, randomKey(t)))
	expectStatus(t, "fixture-shaped join", status, http.StatusCreated, data)
}

func randomKey(t *testing.T) string {
	t.Helper()
	return uuidpkg.New().String()
}
