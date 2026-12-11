package server

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/portemon-nitro/portemon-server/internal/store"
	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

func snapshotSvc(t *testing.T, h *svcHandle, snapDir string) {
	t.Helper()
	dbPath := filepath.Join(h.dir, "portemon.db")
	if err := store.Snapshot(context.Background(), dbPath, snapDir, "testcommit"); err != nil {
		t.Fatal(err)
	}
}

// restoreSvc stops the service, restores the snapshot under the
// service and maintenance locks the way the CLI does, and returns
// the restore result plus a freshly started service.
func restoreSvc(t *testing.T, h *svcHandle, snapDir string) (store.RestoreResult, *svcHandle) {
	t.Helper()
	h.stop()
	serviceLock, err := store.AcquireServiceLock(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer mustClose(t, serviceLock)
	maintenanceLock, err := store.AcquireMaintenanceLock(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer mustClose(t, maintenanceLock)
	result, err := store.Restore(context.Background(), h.dir, snapDir, h.serviceID, false)
	if err != nil {
		t.Fatal(err)
	}
	return result, startSvc(t, h.dir, h.logger)
}

func setTradeHead(t *testing.T, h *svcHandle, accountID, playthroughID string, seq int64, activeTradeID *string) {
	t.Helper()
	// One SQL transaction standing in for the trade owner's own
	// reserved writes to the shared playthrough head.
	err := store.Write(context.Background(), h.db, func(tx *sql.Tx) error {
		var active any
		if activeTradeID != nil {
			active = *activeTradeID
		}
		_, execErr := tx.ExecContext(context.Background(),
			"UPDATE playthroughs SET trade_seq = ?, active_trade_id = ? WHERE account_id = ? AND playthrough_id = ?",
			seq, active, accountID, playthroughID)
		return execErr
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestFreshDatabaseHasAccountsSavesSchema(t *testing.T) {
	db := initDBAt(t, t.TempDir())
	defer mustClose(t, db)
	meta, err := store.ReadMeta(context.Background(), db, true)
	if err != nil {
		t.Fatal(err)
	}
	if meta.SchemaVersion != 10 {
		t.Fatalf("schema version = %d, want 10 with account moderation, gift receipt, exchange, terminal, tower, and attempt-generation migrations", meta.SchemaVersion)
	}
}

func TestRestoreEpochInvalidatesTokensAndGuardsTrades(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "Alice", "alice-phone")
	saveID := uuidpkg.New().String()
	payloadOne := []byte("pre-disaster-revision")
	resp := mustPutSave(t, h, alice, saveID, uuidpkg.New().String(), saveBody(t, "0", "0", payloadOne))
	if resp.Revision != "1" {
		t.Fatalf("revision = %q, want 1", resp.Revision)
	}

	// One pairing approved before the snapshot and one created
	// after it; restore treats them differently.
	status, data, prePairing := createPairingRaw(t, h, "pre-disaster-device")
	expectStatus(t, "create pre-disaster pairing", status, http.StatusCreated, data)
	status, data = approvePairing(t, h, alice, prePairing.Code)
	expectStatus(t, "approve pre-disaster pairing", status, http.StatusOK, data)

	snapDir := filepath.Join(t.TempDir(), "snap")
	snapshotSvc(t, h, snapDir)
	oldEpoch := h.epoch
	oldServiceID := h.serviceID

	// Life moves on after the snapshot: revision 2 lands, a pairing
	// is created, and the original device is revoked by recovery.
	payloadTwo := []byte("post-snapshot-revision")
	resp = mustPutSave(t, h, alice, saveID, uuidpkg.New().String(), saveBody(t, "1", "0", payloadTwo))
	if resp.Revision != "2" {
		t.Fatalf("revision = %q, want 2", resp.Revision)
	}
	status, data, postPairing := createPairingRaw(t, h, "post-disaster-device")
	expectStatus(t, "create post-disaster pairing", status, http.StatusCreated, data)
	recoverBody, err := json.Marshal(map[string]string{
		"account_id": alice.AccountID, "recovery_key": alice.RecoveryKey, "device_name": "alice-renewed",
	})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data = h.do(t, http.MethodPost, "/v1/accounts/recover", recoverBody, nil)
	expectStatus(t, "recover before disaster", status, http.StatusOK, data)
	var renewed accountResponse
	decodeInto(t, data, &renewed)

	result, h2 := restoreSvc(t, h, snapDir)
	if result.ServiceID != oldServiceID {
		t.Fatalf("restored service_id = %q, want stable %q", result.ServiceID, oldServiceID)
	}
	if result.RecoveryEpoch == oldEpoch || result.RecoveryEpoch != h2.epoch {
		t.Fatalf("restored epoch = %q (server %q), want one fresh epoch != %q", result.RecoveryEpoch, h2.epoch, oldEpoch)
	}
	if result.SourceEpoch != oldEpoch {
		t.Fatalf("source epoch = %q, want snapshot epoch %q", result.SourceEpoch, oldEpoch)
	}

	// Every credential issued under the old epoch is dead: the
	// original token, the renewal token (created after the
	// snapshot, so absent), and the pre-disaster claim.
	for name, tok := range map[string]string{"original": alice.DeviceToken, "renewed": renewed.DeviceToken} {
		st, _, _ := h2.getAccount(t, tok)
		if st != http.StatusUnauthorized {
			t.Errorf("%s token after restore = %d, want 401", name, st)
		}
	}
	status, _, data = h2.do(t, http.MethodGet, "/v1/device-pairings/"+prePairing.PairingID, nil,
		map[string]string{"Authorization": "Pairing " + prePairing.ClaimToken})
	if status >= 200 && status < 300 {
		t.Fatalf("pre-disaster pairing readable after restore: %d (body: %s)", status, data)
	}
	status, _, _ = claimPairing(t, h2, prePairing.PairingID, prePairing.ClaimToken)
	if status >= 200 && status < 300 {
		t.Fatal("pre-disaster pairing claim minted a device after restore")
	}
	status, _, data = h2.do(t, http.MethodGet, "/v1/device-pairings/"+postPairing.PairingID, nil,
		map[string]string{"Authorization": "Pairing " + postPairing.ClaimToken})
	if status >= 200 && status < 300 {
		t.Fatalf("post-disaster pairing survived restore: %d (body: %s)", status, data)
	}

	// Identity is stable and recovery works under the new epoch.
	status, _, data = h2.do(t, http.MethodPost, "/v1/accounts/recover", recoverBody, nil)
	expectStatus(t, "recover after restore", status, http.StatusOK, data)
	var recovered accountResponse
	decodeInto(t, data, &recovered)
	assertCredentialShape(t, recovered, h2.epoch)
	if recovered.AccountID != alice.AccountID || recovered.FriendCode != alice.FriendCode {
		t.Fatalf("recovered identity = %+v, want the snapshot identity", recovered)
	}

	// The restored head is revision 1 with the pre-disaster bytes.
	view := mustGetSave(t, h2, recovered.DeviceToken, saveID, "")
	if view.Revision != "1" {
		t.Fatalf("restored head revision = %q, want 1", view.Revision)
	}
	assertPayload(t, view, payloadOne)

	// A write carrying the stale epoch is refused before anything
	// else, and the current epoch is advertised back.
	staleBody := saveBody(t, "1", "0", []byte("stale-epoch-write"))
	status, _, data = putSaveDo(t, h2, recovered.DeviceToken, saveID, uuidpkg.New().String(), staleBody,
		saveHeaders(recovered.DeviceToken, oldEpoch, uuidpkg.New().String()))
	expectStatus(t, "stale epoch put", status, http.StatusConflict, data)
	if code := errorBodyOf(t, data).Code; code != "recovery_epoch_changed" {
		t.Errorf("stale epoch code = %q, want recovery_epoch_changed", code)
	}
	if !strings.Contains(string(data), h2.epoch) {
		t.Errorf("stale epoch refusal does not carry the current epoch: %s", data)
	}
	// A write against the lost post-snapshot revision loses the CAS.
	status, _, data = putSaveDo(t, h2, recovered.DeviceToken, saveID, uuidpkg.New().String(), saveBody(t, "2", "0", []byte("lost-revision")), nil)
	if status != http.StatusConflict {
		t.Fatalf("lost revision put = %d, want 409 (body: %s)", status, data)
	}
	view = mustGetSave(t, h2, recovered.DeviceToken, saveID, "")
	if view.Revision != "1" {
		t.Fatalf("head revision after refused writes = %q, want 1", view.Revision)
	}
	assertPayload(t, view, payloadOne)

	// The restored history accepts the next honest revision.
	resp = mustPutSave(t, h2, recovered, saveID, uuidpkg.New().String(), saveBody(t, "1", "0", []byte("restored-next")))
	if resp.Revision != "2" {
		t.Fatalf("restored-next revision = %q, want 2", resp.Revision)
	}

	// Trade head ahead of the save: a write stamped with the old
	// trade sequence cannot silently overwrite it.
	setTradeHead(t, h2, recovered.AccountID, saveID, 5, nil)
	status, _, data = putSaveDo(t, h2, recovered.DeviceToken, saveID, uuidpkg.New().String(), saveBody(t, "2", "0", []byte("behind-trades")), nil)
	if status != http.StatusConflict {
		t.Fatalf("put behind trade head = %d, want 409 (body: %s)", status, data)
	}
	view = mustGetSave(t, h2, recovered.DeviceToken, saveID, "")
	if view.Revision != "2" {
		t.Fatalf("head revision after trade-guarded refusal = %q, want 2", view.Revision)
	}
	// A write stamped with the current head lands and records it.
	resp = mustPutSave(t, h2, recovered, saveID, uuidpkg.New().String(), saveBody(t, "2", "5", []byte("trade-aware")))
	if resp.Revision != "3" || resp.TradeSeq != "5" {
		t.Fatalf("trade-aware put = %+v, want revision 3 trade_seq 5", resp)
	}
	view = mustGetSave(t, h2, recovered.DeviceToken, saveID, "")
	if view.TradeSeq != "5" || view.OnlineState == nil || view.OnlineState.TradeSeq != "5" {
		t.Fatalf("trade-aware view = %+v online=%+v", view.saveRecordView, view.OnlineState)
	}

	// An active trade blocks cloud writes entirely.
	activeID := uuidpkg.New().String()
	setTradeHead(t, h2, recovered.AccountID, saveID, 5, &activeID)
	status, _, data = putSaveDo(t, h2, recovered.DeviceToken, saveID, uuidpkg.New().String(), saveBody(t, "3", "5", []byte("during-trade")), nil)
	expectStatus(t, "put during active trade", status, http.StatusConflict, data)
	if code := errorBodyOf(t, data).Code; code != "trade_pending" {
		t.Errorf("put during trade code = %q, want trade_pending", code)
	}
	status, data = deleteSaveDo(t, h2, recovered.DeviceToken, saveID, uuidpkg.New().String(), deleteBody(t, "3", "5"))
	expectStatus(t, "delete during active trade", status, http.StatusConflict, data)
	if code := errorBodyOf(t, data).Code; code != "trade_pending" {
		t.Errorf("delete during trade code = %q, want trade_pending", code)
	}
	status, _, data = h2.do(t, http.MethodGet, "/v1/playthroughs/"+saveID+"/online-state", nil, authHeaders(recovered.DeviceToken, ""))
	expectStatus(t, "read online state during trade", status, http.StatusOK, data)
	var online onlineStateView
	decodeInto(t, data, &online)
	if online.TradeSeq != "5" || online.ActiveTradeID == nil || *online.ActiveTradeID != activeID || online.RecoveryEpoch != h2.epoch {
		t.Fatalf("online state = %+v, want trade 5 active %s epoch %s", online, activeID, h2.epoch)
	}

	// Clearing the active trade reopens writes; the head never
	// moved during the block.
	setTradeHead(t, h2, recovered.AccountID, saveID, 5, nil)
	view = mustGetSave(t, h2, recovered.DeviceToken, saveID, "")
	if view.Revision != "3" {
		t.Fatalf("head revision during trade block = %q, want 3", view.Revision)
	}
	resp = mustPutSave(t, h2, recovered, saveID, uuidpkg.New().String(), saveBody(t, "3", "5", []byte("after-trade")))
	if resp.Revision != "4" {
		t.Fatalf("after-trade revision = %q, want 4", resp.Revision)
	}
}
