package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/config"
	"github.com/portemon-nitro/portemon-server/internal/store"
	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

type saveMetadata struct {
	Title           string `json:"title"`
	PlayerName      string `json:"player_name"`
	PlayTimeSeconds string `json:"play_time_seconds"`
}

type saveEnvelopeRequest struct {
	BaseRevision         string       `json:"base_revision"`
	TradeSeq             string       `json:"trade_seq"`
	GameID               string       `json:"game_id"`
	SaveSchema           string       `json:"save_schema"`
	PayloadCodec         string       `json:"payload_codec"`
	PayloadBase64        string       `json:"payload_base64"`
	SHA256               string       `json:"sha256"`
	Metadata             saveMetadata `json:"metadata"`
	RequiredCapabilities []string     `json:"required_capabilities"`
}

type savePutResponse struct {
	SaveID   string `json:"save_id"`
	Revision string `json:"revision"`
	SHA256   string `json:"sha256"`
	TradeSeq string `json:"trade_seq"`
	Deleted  bool   `json:"deleted"`
}

type onlineStateView struct {
	PlaythroughID string  `json:"playthrough_id"`
	TradeSeq      string  `json:"trade_seq"`
	ActiveTradeID *string `json:"active_trade_id"`
	RecoveryEpoch string  `json:"recovery_epoch"`
}

type saveRecordView struct {
	SaveID       string       `json:"save_id"`
	Revision     string       `json:"revision"`
	Deleted      bool         `json:"deleted"`
	GameID       string       `json:"game_id"`
	SaveSchema   string       `json:"save_schema"`
	PayloadCodec string       `json:"payload_codec"`
	SHA256       string       `json:"sha256"`
	Metadata     saveMetadata `json:"metadata"`
	TradeSeq     string       `json:"trade_seq"`
	UpdatedAt    string       `json:"updated_at"`
	DeviceID     string       `json:"device_id"`
}

type saveView struct {
	saveRecordView
	PayloadBase64 string           `json:"payload_base64"`
	OnlineState   *onlineStateView `json:"online_state"`
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func saveBody(t *testing.T, baseRevision, tradeSeq string, payload []byte) []byte {
	t.Helper()
	body, err := json.Marshal(saveEnvelopeRequest{
		BaseRevision:         baseRevision,
		TradeSeq:             tradeSeq,
		GameID:               "test-game",
		SaveSchema:           "test-save-schema",
		PayloadCodec:         "test-codec",
		PayloadBase64:        base64.StdEncoding.EncodeToString(payload),
		SHA256:               sha256Hex(payload),
		Metadata:             saveMetadata{Title: "Synthetic", PlayerName: "Tester", PlayTimeSeconds: "12"},
		RequiredCapabilities: []string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func saveHeaders(token, epoch, key string) map[string]string {
	headers := authHeaders(token, epoch)
	if key != "" {
		headers["Idempotency-Key"] = key
	}
	return headers
}

// putSaveDo issues one save mutation and retries only rate limiting,
// which never mutates: the same key and body are safe to resend.
func putSaveDo(t *testing.T, h *svcHandle, token, saveID, key string, body []byte, headers map[string]string) (int, http.Header, []byte) {
	t.Helper()
	if headers == nil {
		headers = saveHeaders(token, h.epoch, key)
	}
	for attempt := 0; attempt < 20; attempt++ {
		status, header, data, err := h.doRaw(http.MethodPut, "/v1/saves/"+saveID, body, headers)
		if err != nil {
			t.Fatalf("put save: %v", err)
		}
		if status != http.StatusTooManyRequests {
			return status, header, data
		}
		// Incidental pacing only: refill the buckets instead of
		// sleeping out the advertised delay. See fastForwardLimiter.
		h.fastForwardLimiter()
	}
	t.Fatal("save upload still rate limited after retries")
	return 0, nil, nil
}

func mustPutSave(t *testing.T, h *svcHandle, account accountResponse, saveID, key string, body []byte) savePutResponse {
	t.Helper()
	status, _, data := putSaveDo(t, h, account.DeviceToken, saveID, key, body, nil)
	expectStatus(t, "put save", status, http.StatusOK, data)
	var resp savePutResponse
	decodeInto(t, data, &resp)
	if resp.SaveID != saveID {
		t.Fatalf("put response save_id = %q, want %q", resp.SaveID, saveID)
	}
	return resp
}

func getSave(t *testing.T, h *svcHandle, token, saveID, revision string) (int, []byte, saveView) {
	t.Helper()
	path := "/v1/saves/" + saveID
	if revision != "" {
		path += "?revision=" + url.QueryEscape(revision)
	}
	status, _, data := h.do(t, http.MethodGet, path, nil, authHeaders(token, ""))
	var view saveView
	if status == http.StatusOK {
		decodeInto(t, data, &view)
	}
	return status, data, view
}

func mustGetSave(t *testing.T, h *svcHandle, token, saveID, revision string) saveView {
	t.Helper()
	status, data, view := getSave(t, h, token, saveID, revision)
	expectStatus(t, "get save", status, http.StatusOK, data)
	return view
}

func assertPayload(t *testing.T, view saveView, want []byte) {
	t.Helper()
	got, err := base64.StdEncoding.DecodeString(view.PayloadBase64)
	if err != nil {
		t.Fatalf("saved payload_base64 does not decode: %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("payload round-trip mismatch: got %d bytes, want %d bytes", len(got), len(want))
	}
	if view.SHA256 != sha256Hex(want) {
		t.Fatalf("saved sha256 = %q, want %q", view.SHA256, sha256Hex(want))
	}
}

func deleteSaveDo(t *testing.T, h *svcHandle, token, saveID, key string, body []byte) (int, []byte) {
	t.Helper()
	for attempt := 0; attempt < 20; attempt++ {
		status, _, data, err := h.doRaw(http.MethodDelete, "/v1/saves/"+saveID, body, saveHeaders(token, h.epoch, key))
		if err != nil {
			t.Fatalf("delete save: %v", err)
		}
		if status != http.StatusTooManyRequests {
			return status, data
		}
		// Incidental pacing only: refill the buckets instead of
		// sleeping out the advertised delay. See fastForwardLimiter.
		h.fastForwardLimiter()
	}
	t.Fatal("save delete still rate limited after retries")
	return 0, nil
}

func deleteBody(t *testing.T, baseRevision, tradeSeq string) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]string{"base_revision": baseRevision, "trade_seq": tradeSeq})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestSaveCASAndLostResponseReplay(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	account := mustCreateAccount(t, h, "Saver", "saver-phone")
	saveID := uuidpkg.New().String()

	payloadA := []byte("save-revision-one")
	resp := mustPutSave(t, h, account, saveID, uuidpkg.New().String(), saveBody(t, "0", "0", payloadA))
	if resp.Revision != "1" || resp.SHA256 != sha256Hex(payloadA) || resp.TradeSeq != "0" {
		t.Fatalf("first put response = %+v", resp)
	}
	view := mustGetSave(t, h, account.DeviceToken, saveID, "")
	assertPayload(t, view, payloadA)
	if view.Revision != "1" || view.DeviceID != account.DeviceID {
		t.Fatalf("head view = %+v", view.saveRecordView)
	}
	if view.OnlineState == nil || view.OnlineState.TradeSeq != "0" {
		t.Fatalf("head online_state = %+v, want trade_seq 0", view.OnlineState)
	}

	// Two competing writes at the same base revision: exactly one
	// winner lands at revision 2.
	payloadB := []byte("contender-b")
	payloadC := []byte("contender-c")
	type raceResult struct {
		payload []byte
		status  int
		body    []byte
	}
	results := make(chan raceResult, 2)
	var wg sync.WaitGroup
	for _, payload := range [][]byte{payloadB, payloadC} {
		wg.Add(1)
		go func(payload []byte) {
			defer wg.Done()
			body := saveBody(t, "1", "0", payload)
			headers := saveHeaders(account.DeviceToken, h.epoch, uuidpkg.New().String())
			for attempt := 0; attempt < 20; attempt++ {
				status, _, data, err := h.doRaw(http.MethodPut, "/v1/saves/"+saveID, body, headers)
				if err != nil {
					results <- raceResult{payload: payload, status: -1, body: []byte(err.Error())}
					return
				}
				if status == http.StatusTooManyRequests {
					time.Sleep(time.Second)
					continue
				}
				results <- raceResult{payload: payload, status: status, body: data}
				return
			}
			results <- raceResult{payload: payload, status: http.StatusTooManyRequests}
		}(payload)
	}
	wg.Wait()
	close(results)
	winner := []byte(nil)
	wins, conflicts := 0, 0
	for result := range results {
		switch result.status {
		case http.StatusOK:
			wins++
			winner = result.payload
			var putResp savePutResponse
			decodeInto(t, result.body, &putResp)
			if putResp.Revision != "2" {
				t.Errorf("winner revision = %q, want 2", putResp.Revision)
			}
		case http.StatusConflict:
			conflicts++
		default:
			t.Errorf("race status = %d, want one 200 and one 409 (body: %s)", result.status, result.body)
		}
	}
	if wins != 1 || conflicts != 1 {
		t.Fatalf("race outcome wins=%d conflicts=%d, want 1 and 1", wins, conflicts)
	}
	view = mustGetSave(t, h, account.DeviceToken, saveID, "")
	if view.Revision != "2" {
		t.Fatalf("head revision after race = %q, want 2", view.Revision)
	}
	assertPayload(t, view, winner)

	// A response lost after commit replays from the receipt: same
	// key and body return the original revision, never a new one,
	// even after a restart.
	payloadD := []byte("after-the-race")
	lostKey := uuidpkg.New().String()
	lostBody := saveBody(t, "2", "0", payloadD)
	resp = mustPutSave(t, h, account, saveID, lostKey, lostBody)
	if resp.Revision != "3" {
		t.Fatalf("third revision = %q, want 3", resp.Revision)
	}
	// The first response is dropped here on purpose.
	resp = mustPutSave(t, h, account, saveID, lostKey, lostBody)
	if resp.Revision != "3" {
		t.Fatalf("replayed revision = %q, want original 3", resp.Revision)
	}
	h = h.restartSvc(t)
	resp = mustPutSave(t, h, account, saveID, lostKey, lostBody)
	if resp.Revision != "3" {
		t.Fatalf("replayed-after-restart revision = %q, want original 3", resp.Revision)
	}
	view = mustGetSave(t, h, account.DeviceToken, saveID, "")
	assertPayload(t, view, payloadD)

	var versions struct {
		Versions []saveRecordView `json:"versions"`
	}
	status, _, data := h.do(t, http.MethodGet, "/v1/saves/"+saveID+"/versions", nil, authHeaders(account.DeviceToken, ""))
	expectStatus(t, "list versions", status, http.StatusOK, data)
	decodeInto(t, data, &versions)
	if len(versions.Versions) != 3 {
		t.Fatalf("versions = %d, want 3 (no replay allocated a revision)", len(versions.Versions))
	}

	// The same key with different bytes is a conflict, and a stale
	// base revision loses without touching the head.
	status, _, data = putSaveDo(t, h, account.DeviceToken, saveID, lostKey, saveBody(t, "3", "0", []byte("different-bytes")), nil)
	if status != http.StatusConflict {
		t.Fatalf("same key different body = %d, want 409 (body: %s)", status, data)
	}
	status, _, data = putSaveDo(t, h, account.DeviceToken, saveID, uuidpkg.New().String(), saveBody(t, "1", "0", []byte("stale")), nil)
	if status != http.StatusConflict {
		t.Fatalf("stale base revision = %d, want 409 (body: %s)", status, data)
	}

	// Idempotency keys are mandatory UUIDs on writes.
	status, _, data = putSaveDo(t, h, account.DeviceToken, saveID, "", saveBody(t, "3", "0", payloadD), saveHeaders(account.DeviceToken, h.epoch, ""))
	if status != http.StatusBadRequest {
		t.Fatalf("missing idempotency key = %d, want 400 (body: %s)", status, data)
	}
	status, _, data = putSaveDo(t, h, account.DeviceToken, saveID, "not-a-uuid", saveBody(t, "3", "0", payloadD), nil)
	if status != http.StatusBadRequest {
		t.Fatalf("non-UUID idempotency key = %d, want 400 (body: %s)", status, data)
	}

	// An injected storage failure mid-write rolls back: the old head
	// and its payload survive untouched.
	ctx := context.Background()
	if _, err := h.db.ExecContext(ctx, "ALTER TABLE save_versions RENAME TO save_versions_hidden"); err != nil {
		t.Fatal(err)
	}
	status, _, data = putSaveDo(t, h, account.DeviceToken, saveID, uuidpkg.New().String(), saveBody(t, "3", "0", []byte("doomed")), nil)
	if _, err := h.db.ExecContext(ctx, "ALTER TABLE save_versions_hidden RENAME TO save_versions"); err != nil {
		t.Fatal(err)
	}
	if status < 500 {
		t.Fatalf("put during injected storage failure = %d, want 5xx (body: %s)", status, data)
	}
	view = mustGetSave(t, h, account.DeviceToken, saveID, "")
	if view.Revision != "3" {
		t.Fatalf("head revision after failed write = %q, want 3", view.Revision)
	}
	assertPayload(t, view, payloadD)
}

func TestSaveQuotasDeletionAndOpaqueBytes(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	account := mustCreateAccount(t, h, "Saver", "saver-phone")

	// Opaque bytes: every byte value, invalid UTF-8, and text that
	// looks like executable save code all round-trip untouched.
	opaque := make([]byte, 0, 1024)
	for i := 0; i < 4; i++ {
		for b := 0; b < 256; b++ {
			opaque = append(opaque, byte(b))
		}
	}
	opaque = append(opaque, []byte(`loadstring("never run this")`)...)
	opaqueID := uuidpkg.New().String()
	resp := mustPutSave(t, h, account, opaqueID, uuidpkg.New().String(), saveBody(t, "0", "0", opaque))
	if resp.Revision != "1" {
		t.Fatalf("opaque put revision = %q, want 1", resp.Revision)
	}
	view := mustGetSave(t, h, account.DeviceToken, opaqueID, "")
	assertPayload(t, view, opaque)

	// A supplied hash that does not match the payload is refused
	// and creates nothing.
	mismatchID := uuidpkg.New().String()
	bad := saveEnvelopeRequest{
		BaseRevision: "0", TradeSeq: "0", GameID: "test-game", SaveSchema: "test-save-schema",
		PayloadCodec: "test-codec", PayloadBase64: base64.StdEncoding.EncodeToString([]byte("x")),
		SHA256:               sha256Hex([]byte("something else")),
		Metadata:             saveMetadata{Title: "Synthetic", PlayerName: "Tester", PlayTimeSeconds: "1"},
		RequiredCapabilities: []string{},
	}
	badBody, err := json.Marshal(bad)
	if err != nil {
		t.Fatal(err)
	}
	status, _, data := putSaveDo(t, h, account.DeviceToken, mismatchID, uuidpkg.New().String(), badBody, nil)
	expectStatus(t, "hash mismatch put", status, http.StatusUnprocessableEntity, data)
	status, _, _ = getSave(t, h, account.DeviceToken, mismatchID, "")
	if status != http.StatusNotFound {
		t.Fatalf("save after hash mismatch = %d, want 404", status)
	}

	// Non-canonical base64 (unpadded, or with embedded whitespace)
	// is rejected rather than normalized.
	rawPayload := []byte("unpadded-payload!")
	unpadded := strings.TrimRight(base64.StdEncoding.EncodeToString(rawPayload), "=")
	for name, encoded := range map[string]string{
		"unpadded":   unpadded,
		"whitespace": base64.StdEncoding.EncodeToString(rawPayload)[:4] + "\n" + base64.StdEncoding.EncodeToString(rawPayload)[4:],
	} {
		env := saveEnvelopeRequest{
			BaseRevision: "0", TradeSeq: "0", GameID: "test-game", SaveSchema: "test-save-schema",
			PayloadCodec: "test-codec", PayloadBase64: encoded, SHA256: sha256Hex(rawPayload),
			Metadata:             saveMetadata{Title: "Synthetic", PlayerName: "Tester", PlayTimeSeconds: "1"},
			RequiredCapabilities: []string{},
		}
		envBody, marshalErr := json.Marshal(env)
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		st, _, body := putSaveDo(t, h, account.DeviceToken, uuidpkg.New().String(), uuidpkg.New().String(), envBody, nil)
		if st != http.StatusBadRequest {
			t.Errorf("%s base64 put = %d, want 400 (body: %s)", name, st, body)
		}
	}

	// Decoded payloads are capped at 8 MiB: one byte over is
	// refused; exactly the cap is accepted.
	over := make([]byte, (8<<20)+1)
	status, _, data = putSaveDo(t, h, account.DeviceToken, uuidpkg.New().String(), uuidpkg.New().String(), saveBody(t, "0", "0", over), nil)
	expectStatus(t, "oversized payload put", status, http.StatusRequestEntityTooLarge, data)
	exact := make([]byte, 8<<20)
	for i := range exact {
		exact[i] = byte(i)
	}
	resp = mustPutSave(t, h, account, uuidpkg.New().String(), uuidpkg.New().String(), saveBody(t, "0", "0", exact))
	if resp.Revision != "1" {
		t.Fatalf("exact-cap put revision = %q, want 1", resp.Revision)
	}
}

func TestSaveHistoryDeletionAndListing(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	account := mustCreateAccount(t, h, "Saver", "saver-phone")
	livePayload := []byte("listing-live-save")
	opaqueID := uuidpkg.New().String()
	mustPutSave(t, h, account, opaqueID, uuidpkg.New().String(), saveBody(t, "0", "0", livePayload))

	// History retention: seven revisions keep the newest five.
	historyID := uuidpkg.New().String()
	payloads := make([][]byte, 0, 7)
	for rev := 1; rev <= 7; rev++ {
		payload := []byte(fmt.Sprintf("history-v%d", rev))
		payloads = append(payloads, payload)
		base := strconv.Itoa(rev - 1)
		r := mustPutSave(t, h, account, historyID, uuidpkg.New().String(), saveBody(t, base, "0", payload))
		if r.Revision != strconv.Itoa(rev) {
			t.Fatalf("history put revision = %q, want %d", r.Revision, rev)
		}
	}
	status, _, data := h.do(t, http.MethodGet, "/v1/saves/"+historyID+"/versions", nil, authHeaders(account.DeviceToken, ""))
	expectStatus(t, "list history versions", status, http.StatusOK, data)
	var versions struct {
		Versions []saveRecordView `json:"versions"`
	}
	decodeInto(t, data, &versions)
	wantRevs := []string{"7", "6", "5", "4", "3"}
	if len(versions.Versions) != len(wantRevs) {
		t.Fatalf("retained versions = %d, want %d (%s)", len(versions.Versions), len(wantRevs), data)
	}
	for i, record := range versions.Versions {
		if record.Revision != wantRevs[i] {
			t.Fatalf("versions[%d].revision = %q, want %q (newest first)", i, record.Revision, wantRevs[i])
		}
	}
	status, _, _ = getSave(t, h, account.DeviceToken, historyID, "2")
	if status != http.StatusNotFound {
		t.Fatalf("pruned revision fetch = %d, want 404", status)
	}
	view := mustGetSave(t, h, account.DeviceToken, historyID, "3")
	assertPayload(t, view, payloads[2])

	// Deletion advances into a permanent tombstone: payload access
	// ends, the tombstone stays listable, and the ID cannot be
	// reused.
	deleteKey := uuidpkg.New().String()
	delBody := deleteBody(t, "7", "0")
	status, data = deleteSaveDo(t, h, account.DeviceToken, historyID, deleteKey, delBody)
	expectStatus(t, "delete save", status, http.StatusOK, data)
	var delResp savePutResponse
	decodeInto(t, data, &delResp)
	if delResp.Revision != "8" || !delResp.Deleted {
		t.Fatalf("delete response = %+v, want revision 8 deleted", delResp)
	}
	status, data, _ = getSave(t, h, account.DeviceToken, historyID, "")
	expectStatus(t, "get tombstoned head", status, http.StatusGone, data)
	if code := errorBodyOf(t, data).Code; code != "save_deleted" {
		t.Errorf("tombstone get code = %q, want save_deleted", code)
	}
	status, data, _ = getSave(t, h, account.DeviceToken, historyID, "7")
	expectStatus(t, "get historical payload after delete", status, http.StatusGone, data)

	status, data = deleteSaveDo(t, h, account.DeviceToken, historyID, deleteKey, delBody)
	expectStatus(t, "replayed delete", status, http.StatusOK, data)
	decodeInto(t, data, &delResp)
	if delResp.Revision != "8" {
		t.Fatalf("replayed delete revision = %q, want 8", delResp.Revision)
	}
	status, data = deleteSaveDo(t, h, account.DeviceToken, historyID, uuidpkg.New().String(), deleteBody(t, "7", "0"))
	if status != http.StatusConflict {
		t.Fatalf("delete at stale base = %d, want 409 (body: %s)", status, data)
	}
	status, _, data = putSaveDo(t, h, account.DeviceToken, historyID, uuidpkg.New().String(), saveBody(t, "0", "0", []byte("zombie")), nil)
	if status != http.StatusConflict {
		t.Fatalf("tombstone reuse put = %d, want 409 (body: %s)", status, data)
	}

	// A fuller list now: the tombstone appears with only its
	// identity fields, pages follow lexical order without repeats,
	// and bad paging arguments are refused.
	for i := 0; i < 3; i++ {
		mustPutSave(t, h, account, uuidpkg.New().String(), uuidpkg.New().String(), saveBody(t, "0", "0", []byte("page-filler")))
	}
	var listedIDs []string
	after := ""
	for page := 0; page < 10; page++ {
		path := "/v1/saves?limit=2"
		if after != "" {
			path += "&after=" + after
		}
		status, _, data = h.do(t, http.MethodGet, path, nil, authHeaders(account.DeviceToken, ""))
		expectStatus(t, "list saves page", status, http.StatusOK, data)
		var list struct {
			Saves         []map[string]any `json:"saves"`
			NextAfter     *string          `json:"next_after"`
			RecoveryEpoch string           `json:"recovery_epoch"`
		}
		decodeInto(t, data, &list)
		if list.RecoveryEpoch != h.epoch {
			t.Fatalf("list recovery_epoch = %q, want %q", list.RecoveryEpoch, h.epoch)
		}
		for _, record := range list.Saves {
			id, _ := record["save_id"].(string)
			listedIDs = append(listedIDs, id)
			if id == historyID {
				if record["deleted"] != true || record["revision"] != "8" {
					t.Fatalf("tombstone list record = %v", record)
				}
				for _, leaked := range []string{"game_id", "payload_base64", "metadata", "sha256"} {
					if _, present := record[leaked]; present {
						t.Fatalf("tombstone record exposes %s: %v", leaked, record)
					}
				}
			}
		}
		if list.NextAfter == nil {
			break
		}
		after = *list.NextAfter
		if page == 9 {
			t.Fatal("pagination did not terminate")
		}
	}
	if !slices.IsSorted(listedIDs) {
		t.Fatalf("list order is not lexical: %v", listedIDs)
	}
	seen := map[string]bool{}
	for _, id := range listedIDs {
		if seen[id] {
			t.Fatalf("pagination repeated save %s", id)
		}
		seen[id] = true
	}
	if !seen[historyID] || !seen[opaqueID] {
		t.Fatalf("paginated list missing expected saves: %v", listedIDs)
	}
	for _, badPath := range []string{"/v1/saves?limit=0", "/v1/saves?limit=101", "/v1/saves?after=not-a-uuid"} {
		status, _, data = h.do(t, http.MethodGet, badPath, nil, authHeaders(account.DeviceToken, ""))
		if status != http.StatusBadRequest {
			t.Errorf("GET %s = %d, want 400 (body: %s)", badPath, status, data)
		}
	}

	// Foreign accounts probe and find nothing; the same save UUID
	// in their own namespace is a separate save.
	other := mustCreateAccount(t, h, "Other", "other-phone")
	status, _, _ = getSave(t, h, other.DeviceToken, opaqueID, "")
	if status != http.StatusNotFound {
		t.Fatalf("cross-account save read = %d, want 404", status)
	}
	status, _, data = h.do(t, http.MethodGet, "/v1/saves/"+opaqueID+"/versions", nil, authHeaders(other.DeviceToken, ""))
	if status != http.StatusNotFound {
		t.Fatalf("cross-account versions read = %d, want 404 (body: %s)", status, data)
	}
	status, _, data = h.do(t, http.MethodGet, "/v1/playthroughs/"+opaqueID+"/online-state", nil, authHeaders(other.DeviceToken, ""))
	if status != http.StatusNotFound {
		t.Fatalf("cross-account online-state read = %d, want 404 (body: %s)", status, data)
	}
	status, data = deleteSaveDo(t, h, other.DeviceToken, opaqueID, uuidpkg.New().String(), deleteBody(t, "1", "0"))
	if status != http.StatusNotFound {
		t.Fatalf("cross-account delete = %d, want 404 (body: %s)", status, data)
	}
	ownPayload := []byte("other-account-save")
	resp := mustPutSave(t, h, other, opaqueID, uuidpkg.New().String(), saveBody(t, "0", "0", ownPayload))
	if resp.Revision != "1" {
		t.Fatalf("other account same-UUID put revision = %q, want 1", resp.Revision)
	}
	view = mustGetSave(t, h, account.DeviceToken, opaqueID, "")
	assertPayload(t, view, livePayload)
}

func TestSaveEnvelopeValidation(t *testing.T) {
	validEnvelope := func() map[string]any {
		payload := []byte("validation-payload")
		return map[string]any{
			"base_revision":         "0",
			"trade_seq":             "0",
			"game_id":               "test-game",
			"save_schema":           "test-save-schema",
			"payload_codec":         "test-codec",
			"payload_base64":        base64.StdEncoding.EncodeToString(payload),
			"sha256":                sha256Hex(payload),
			"metadata":              map[string]any{"title": "Synthetic", "player_name": "Tester", "play_time_seconds": "12"},
			"required_capabilities": []string{},
			"_raw_sha_target":       sha256Hex(payload),
		}
	}
	set := func(env map[string]any, key string, value any) map[string]any {
		env[key] = value
		return env
	}
	setMeta := func(env map[string]any, key string, value any) map[string]any {
		env["metadata"].(map[string]any)[key] = value
		return env
	}
	drop := func(env map[string]any, key string) map[string]any {
		delete(env, key)
		return env
	}
	cases := []struct {
		name string
		body func() []byte
	}{
		{"base revision leading zeros", func() []byte { return mustMarshal(t, set(validEnvelope(), "base_revision", "007")) }},
		{"base revision empty", func() []byte { return mustMarshal(t, set(validEnvelope(), "base_revision", "")) }},
		{"base revision negative", func() []byte { return mustMarshal(t, set(validEnvelope(), "base_revision", "-1")) }},
		{"base revision overflow", func() []byte { return mustMarshal(t, set(validEnvelope(), "base_revision", "9223372036854775808")) }},
		{"base revision float text", func() []byte { return mustMarshal(t, set(validEnvelope(), "base_revision", "1.0")) }},
		{"trade seq leading zeros", func() []byte { return mustMarshal(t, set(validEnvelope(), "trade_seq", "00")) }},
		{"play time negative", func() []byte { return mustMarshal(t, setMeta(validEnvelope(), "play_time_seconds", "-5")) }},
		{"play time leading zeros", func() []byte { return mustMarshal(t, setMeta(validEnvelope(), "play_time_seconds", "007")) }},
		{"play time overflow", func() []byte {
			return mustMarshal(t, setMeta(validEnvelope(), "play_time_seconds", "9223372036854775808"))
		}},
		{"missing metadata", func() []byte { return mustMarshal(t, drop(validEnvelope(), "metadata")) }},
		{"metadata extra member", func() []byte { return mustMarshal(t, setMeta(validEnvelope(), "publisher", "x")) }},
		{"title too long", func() []byte { return mustMarshal(t, setMeta(validEnvelope(), "title", strings.Repeat("t", 65))) }},
		{"player name too long", func() []byte { return mustMarshal(t, setMeta(validEnvelope(), "player_name", strings.Repeat("p", 33))) }},
		{"game id uppercase", func() []byte { return mustMarshal(t, set(validEnvelope(), "game_id", "Test-Game")) }},
		{"game id leading symbol", func() []byte { return mustMarshal(t, set(validEnvelope(), "game_id", "-test-game")) }},
		{"game id too long", func() []byte { return mustMarshal(t, set(validEnvelope(), "game_id", strings.Repeat("g", 97))) }},
		{"game id empty", func() []byte { return mustMarshal(t, set(validEnvelope(), "game_id", "")) }},
		{"save schema space", func() []byte { return mustMarshal(t, set(validEnvelope(), "save_schema", "bad schema")) }},
		{"codec uppercase hex sha", func() []byte {
			return mustMarshal(t, set(validEnvelope(), "sha256", strings.ToUpper(validEnvelope()["_raw_sha_target"].(string))))
		}},
		{"missing payload", func() []byte { return mustMarshal(t, drop(validEnvelope(), "payload_base64")) }},
		{"null sha", func() []byte { return mustMarshal(t, set(validEnvelope(), "sha256", nil)) }},
		{"unknown member", func() []byte { return mustMarshal(t, set(validEnvelope(), "surprise", true)) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := startSvc(t, t.TempDir(), nil)
			account := mustCreateAccount(t, h, "Validator", "validator-phone")
			env := validEnvelope()
			for key := range env {
				if strings.HasPrefix(key, "_") {
					delete(env, key)
				}
			}
			_ = env
			body := tc.body()
			// The helper field never goes on the wire.
			body = stripHelperField(t, body)
			status, _, data := putSaveDo(t, h, account.DeviceToken, uuidpkg.New().String(), uuidpkg.New().String(), body, nil)
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body: %s)", status, data)
			}
			if code := errorBodyOf(t, data).Code; code != "invalid_request" {
				t.Errorf("code = %q, want invalid_request", code)
			}
		})
	}
}

func stripHelperField(t *testing.T, body []byte) []byte {
	t.Helper()
	var env map[string]any
	decodeInto(t, body, &env)
	delete(env, "_raw_sha_target")
	out, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func mustMarshal(t *testing.T, v any) []byte {
	t.Helper()
	body, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestSavePathAndRevisionCanonicalization(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	account := mustCreateAccount(t, h, "Saver", "saver-phone")
	saveID := uuidpkg.New().String()
	mustPutSave(t, h, account, saveID, uuidpkg.New().String(), saveBody(t, "0", "0", []byte("canonical")))

	for _, badID := range []string{strings.ToUpper(saveID), "not-a-uuid", "00000000-0000-0000-0000-000000000000", saveID + "x"} {
		status, _, data := h.do(t, http.MethodGet, "/v1/saves/"+badID, nil, authHeaders(account.DeviceToken, ""))
		if status != http.StatusBadRequest {
			t.Errorf("GET save id %q = %d, want 400 (body: %s)", badID, status, data)
		}
	}
	for _, badRevision := range []string{"007", "abc", "-1", "9223372036854775808", "1.0"} {
		status, data, _ := getSave(t, h, account.DeviceToken, saveID, badRevision)
		if status != http.StatusBadRequest {
			t.Errorf("GET revision %q = %d, want 400 (body: %s)", badRevision, status, data)
		}
	}
	// An explicitly empty revision value is malformed, unlike an
	// absent revision parameter (which fetches the head).
	status, _, data := h.do(t, http.MethodGet, "/v1/saves/"+saveID+"?revision=", nil, authHeaders(account.DeviceToken, ""))
	if status != http.StatusBadRequest {
		t.Errorf("GET empty revision = %d, want 400 (body: %s)", status, data)
	}
	// A well-formed but absent revision is a plain 404.
	status, _, _ = getSave(t, h, account.DeviceToken, saveID, "99")
	if status != http.StatusNotFound {
		t.Fatalf("absent revision fetch = %d, want 404", status)
	}
}

func TestSaveReceiptExpiryAfterCASAdvances(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	account := mustCreateAccount(t, h, "Saver", "saver-phone")
	saveID := uuidpkg.New().String()
	mustPutSave(t, h, account, saveID, uuidpkg.New().String(), saveBody(t, "0", "0", []byte("one")))
	key := uuidpkg.New().String()
	body := saveBody(t, "1", "0", []byte("two"))
	resp := mustPutSave(t, h, account, saveID, key, body)
	if resp.Revision != "2" {
		t.Fatalf("revision = %q, want 2", resp.Revision)
	}
	// Age the receipt past its retention window; replaying it must
	// not resurrect revision 2 as a fresh success.
	ctx := context.Background()
	err := store.Write(ctx, h.db, func(tx *sql.Tx) error {
		_, execErr := tx.ExecContext(ctx,
			"UPDATE mutation_receipts SET created_at = created_at - ? WHERE account_id = ? AND \"key\" = ?",
			30*24*3600, account.AccountID, key)
		return execErr
	})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data := putSaveDo(t, h, account.DeviceToken, saveID, key, body, nil)
	if status != http.StatusConflict {
		t.Fatalf("expired receipt replay = %d, want 409 from CAS (body: %s)", status, data)
	}
	view := mustGetSave(t, h, account.DeviceToken, saveID, "")
	if view.Revision != "2" {
		t.Fatalf("head revision = %q, want 2", view.Revision)
	}
}

// seedSaveHead writes one live save head with a single version in
// the locked migration layout, standing in for two dozen uploads
// that the per-device upload limiter would take minutes to admit.
func seedSaveHead(t *testing.T, h *svcHandle, account accountResponse, saveID string) {
	t.Helper()
	payload := []byte("seeded-head-payload")
	sum := sha256.Sum256(payload)
	now := time.Now().Unix()
	ctx := context.Background()
	err := store.Write(ctx, h.db, func(tx *sql.Tx) error {
		if _, execErr := tx.ExecContext(ctx,
			"INSERT INTO playthroughs (account_id, playthrough_id, trade_seq, active_trade_id) VALUES (?, ?, 0, NULL)",
			account.AccountID, saveID); execErr != nil {
			return execErr
		}
		if _, execErr := tx.ExecContext(ctx,
			"INSERT INTO save_heads (account_id, save_id, revision, deleted, updated_at) VALUES (?, ?, 1, 0, ?)",
			account.AccountID, saveID, now); execErr != nil {
			return execErr
		}
		_, execErr := tx.ExecContext(ctx,
			"INSERT INTO save_versions (account_id, save_id, revision, payload, sha256, game_id, save_schema, payload_codec, metadata_json, trade_seq, device_id, created_at) VALUES (?, ?, 1, ?, ?, 'test-game', 'test-save-schema', 'test-codec', ?, 0, ?, ?)",
			account.AccountID, saveID, payload, sum[:], `{"title":"Seeded","player_name":"Seed","play_time_seconds":"0"}`, account.DeviceID, now)
		return execErr
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSaveHeadCapRejectsNewIdentities(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	account := mustCreateAccount(t, h, "Saver", "saver-phone")
	for i := 0; i < 19; i++ {
		seedSaveHead(t, h, account, uuidpkg.New().String())
	}
	resp := mustPutSave(t, h, account, uuidpkg.New().String(), uuidpkg.New().String(), saveBody(t, "0", "0", []byte("twentieth")))
	if resp.Revision != "1" {
		t.Fatalf("twentieth head revision = %q, want 1", resp.Revision)
	}
	rejectedID := uuidpkg.New().String()
	status, _, data := putSaveDo(t, h, account.DeviceToken, rejectedID, uuidpkg.New().String(), saveBody(t, "0", "0", []byte("twenty-first")), nil)
	if status != http.StatusConflict && status != http.StatusRequestEntityTooLarge {
		t.Fatalf("21st head = %d, want quota refusal 409 or 413 (body: %s)", status, data)
	}
	if code := errorBodyOf(t, data).Code; code == "" {
		t.Error("quota refusal has no error code")
	}
	status, _, _ = getSave(t, h, account.DeviceToken, rejectedID, "")
	if status != http.StatusNotFound {
		t.Fatalf("rejected head exists: GET = %d, want 404", status)
	}
}

func TestSaveStorageBudgetRejectsGrowth(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PORTEMON_MODE", "development")
	t.Setenv("PORTEMON_DATA_DIR", dir)
	// The budget covers the save version (one item) plus the
	// mutation receipt its put commits (one item), so the
	// first put fits exactly and the next growth is refused.
	t.Setenv("PORTEMON_STORAGE_BUDGET_ITEMS", "2")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	h := startSvcCfg(t, dir, nil, cfg)
	account := mustCreateAccount(t, h, "Saver", "saver-phone")

	resp := mustPutSave(t, h, account, uuidpkg.New().String(), uuidpkg.New().String(), saveBody(t, "0", "0", make([]byte, 512)))
	if resp.Revision != "1" {
		t.Fatalf("under-budget put revision = %q, want 1", resp.Revision)
	}
	bigID := uuidpkg.New().String()
	status, _, data := putSaveDo(t, h, account.DeviceToken, bigID, uuidpkg.New().String(), saveBody(t, "0", "0", make([]byte, 16384)), nil)
	if status != http.StatusConflict && status != http.StatusRequestEntityTooLarge {
		t.Fatalf("over-budget put = %d, want quota refusal 409 or 413 (body: %s)", status, data)
	}
	status, _, _ = getSave(t, h, account.DeviceToken, bigID, "")
	if status != http.StatusNotFound {
		t.Fatalf("over-budget save exists: GET = %d, want 404", status)
	}
}

func FuzzSaveUploadEnvelope(f *testing.F) {
	dir := f.TempDir()
	dbPath := filepath.Join(dir, "portemon.db")
	file, err := os.OpenFile(dbPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		f.Fatal(err)
	}
	if err := file.Close(); err != nil {
		f.Fatal(err)
	}
	ctx := context.Background()
	db, err := store.Open(ctx, dbPath)
	if err != nil {
		f.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := store.Init(ctx, db); err != nil {
		f.Fatal(err)
	}
	meta, err := store.ReadMeta(ctx, db, true)
	if err != nil {
		f.Fatal(err)
	}
	srv, err := New(testConfig(dir), db, quietLogger(), BuildInfo{Version: "fuzz", Commit: "fuzz"})
	if err != nil {
		f.Fatal(err)
	}
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		f.Fatal(err)
	}
	serveCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- srv.Serve(serveCtx, listener) }()
	defer func() {
		cancel()
		if serveErr := <-done; serveErr != nil {
			f.Errorf("fuzz server failed: %v", serveErr)
		}
	}()
	base := "http://" + listener.Addr().String()
	client := &http.Client{Timeout: 10 * time.Second}
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, reqErr := client.Get(base + "/readyz") // #nosec G107 -- loopback test server
		if reqErr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			f.Fatalf("fuzz server did not become ready: %v", reqErr)
		}
		time.Sleep(5 * time.Millisecond)
	}
	createBody := []byte(`{"display_name":"Fuzz","device_name":"fuzz-phone"}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/accounts", strings.NewReader(string(createBody)))
	if err != nil {
		f.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		f.Fatal(err)
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		f.Fatal(err)
	}
	if resp.StatusCode != http.StatusCreated {
		f.Fatalf("fuzz account creation = %d (%s)", resp.StatusCode, data)
	}
	var account accountResponse
	if err := json.Unmarshal(data, &account); err != nil {
		f.Fatal(err)
	}
	saveID := "22222222-2222-4222-8222-222222222222"
	idemKey := uuidpkg.New().String()

	validPayload := []byte("fuzz-seed")
	validBody, err := json.Marshal(saveEnvelopeRequest{
		BaseRevision: "0", TradeSeq: "0", GameID: "test-game", SaveSchema: "test-save-schema",
		PayloadCodec: "test-codec", PayloadBase64: base64.StdEncoding.EncodeToString(validPayload),
		SHA256: sha256Hex(validPayload), Metadata: saveMetadata{Title: "Fuzz", PlayerName: "Fuzz", PlayTimeSeconds: "1"},
		RequiredCapabilities: []string{},
	})
	if err != nil {
		f.Fatal(err)
	}
	capabilityBody, err := json.Marshal(saveEnvelopeRequest{
		BaseRevision: "0", TradeSeq: "0", GameID: "test-game", SaveSchema: "test-save-schema",
		PayloadCodec: "test-codec", PayloadBase64: base64.StdEncoding.EncodeToString(validPayload),
		SHA256: sha256Hex(validPayload), Metadata: saveMetadata{Title: "Fuzz", PlayerName: "Fuzz", PlayTimeSeconds: "1"},
		RequiredCapabilities: []string{"species.gen5@1"},
	})
	if err != nil {
		f.Fatal(err)
	}
	for _, seed := range []string{string(validBody), string(capabilityBody), `{}`, `{"base_revision":"0"}`, `null`, ``, `{"x":`} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, input string) {
		req, reqErr := http.NewRequestWithContext(context.Background(), http.MethodPut, base+"/v1/saves/"+saveID, strings.NewReader(input))
		if reqErr != nil {
			t.Fatalf("request build: %v", reqErr)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+account.DeviceToken)
		req.Header.Set("X-Portemon-Recovery-Epoch", meta.RecoveryEpoch)
		req.Header.Set("Idempotency-Key", idemKey)
		resp, reqErr := client.Do(req)
		if reqErr != nil {
			t.Fatalf("request: %v", reqErr)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusInternalServerError {
			t.Fatalf("upload fuzz produced 500 for input %q", input)
		}
		if resp.StatusCode != http.StatusOK {
			return
		}
		// A successful upload must be readable back byte-exactly
		// with a matching digest.
		getReq, getErr := http.NewRequestWithContext(context.Background(), http.MethodGet, base+"/v1/saves/"+saveID, nil)
		if getErr != nil {
			t.Fatal(getErr)
		}
		getReq.Header.Set("Authorization", "Bearer "+account.DeviceToken)
		getResp, getErr := client.Do(getReq)
		if getErr != nil {
			t.Fatal(getErr)
		}
		getData, readErr := io.ReadAll(getResp.Body)
		_ = getResp.Body.Close()
		if readErr != nil {
			t.Fatal(readErr)
		}
		if getResp.StatusCode != http.StatusOK {
			t.Fatalf("after successful fuzz put, GET = %d (%s)", getResp.StatusCode, getData)
		}
		var view saveView
		if err := json.Unmarshal(getData, &view); err != nil {
			t.Fatalf("decode saved view: %v", err)
		}
		decoded, decErr := base64.StdEncoding.DecodeString(view.PayloadBase64)
		if decErr != nil {
			t.Fatalf("stored payload does not decode: %v", decErr)
		}
		if sha256Hex(decoded) != view.SHA256 {
			t.Fatal("stored payload digest does not match its bytes")
		}
	})
}

// TestSaveCapabilityRequirementsPerRevision proves per-revision
// capability metadata round-trips over HTTP through a restart
// without changing payload bytes, revision identity, exact-replay
// behaviour, or tombstone shape.
func TestSaveCapabilityRequirementsPerRevision(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	account := mustCreateAccount(t, h, "Saver", "saver-phone")
	paired := mustPairDevice(t, h, account, "saver-second-phone")
	saveID := uuidpkg.New().String()
	payload := []byte("capability-revision-payload")

	baseEnvelope := func() map[string]any {
		return map[string]any{
			"base_revision":         "0",
			"trade_seq":             "0",
			"game_id":               "test-game",
			"save_schema":           "test-save-schema",
			"payload_codec":         "test-codec",
			"payload_base64":        base64.StdEncoding.EncodeToString(payload),
			"sha256":                sha256Hex(payload),
			"metadata":              map[string]any{"title": "Synthetic", "player_name": "Tester", "play_time_seconds": "12"},
			"required_capabilities": []string{},
		}
	}
	withCaps := func(baseRevision string, caps any) []byte {
		env := baseEnvelope()
		env["base_revision"] = baseRevision
		env["required_capabilities"] = caps
		return mustMarshal(t, env)
	}
	putExpect := func(what string, hh *svcHandle, key string, body []byte, want int) []byte {
		t.Helper()
		status, _, data := putSaveDo(t, hh, account.DeviceToken, saveID, key, body, nil)
		if status != want {
			t.Fatalf("%s: status = %d, want %d (body: %s)", what, status, want, data)
		}
		return data
	}

	baseCaps := []string{}
	contentCaps := []string{"species.aurora@1", "species.gen5@1"}

	rev1Key := uuidpkg.New().String()
	rev1Body := withCaps("0", baseCaps)
	data := putExpect("base revision put", h, rev1Key, rev1Body, http.StatusOK)
	var resp savePutResponse
	decodeInto(t, data, &resp)
	if resp.Revision != "1" || resp.SHA256 != sha256Hex(payload) {
		t.Fatalf("base revision response = %+v", resp)
	}

	rev2Key := uuidpkg.New().String()
	rev2Body := withCaps("1", contentCaps)
	data = putExpect("content revision put", h, rev2Key, rev2Body, http.StatusOK)
	decodeInto(t, data, &resp)
	if resp.Revision != "2" || resp.SHA256 != sha256Hex(payload) {
		t.Fatalf("content revision response = %+v, want same digest at revision 2", resp)
	}

	// Exact replay returns the original revision, never a new one.
	data = putExpect("exact replay put", h, rev2Key, rev2Body, http.StatusOK)
	decodeInto(t, data, &resp)
	if resp.Revision != "2" {
		t.Fatalf("exact replay revision = %q, want 2", resp.Revision)
	}

	h = h.restartSvc(t)

	// The durable receipt still replays exactly after restart.
	data = putExpect("exact replay after restart", h, rev2Key, rev2Body, http.StatusOK)
	decodeInto(t, data, &resp)
	if resp.Revision != "2" {
		t.Fatalf("replay after restart revision = %q, want 2", resp.Revision)
	}

	capsOf := func(record map[string]any) []string {
		t.Helper()
		raw, present := record["required_capabilities"]
		if !present {
			t.Fatalf("record omits required_capabilities: %v", record)
		}
		list, ok := raw.([]any)
		if !ok {
			t.Fatalf("required_capabilities = %#v, want a JSON array ([] for base-only)", raw)
		}
		caps := make([]string, 0, len(list))
		for _, item := range list {
			text, ok := item.(string)
			if !ok {
				t.Fatalf("required_capabilities entry = %#v, want string", item)
			}
			caps = append(caps, text)
		}
		return caps
	}
	wantCaps := func(record map[string]any, want []string) {
		t.Helper()
		if got := capsOf(record); !slices.Equal(got, want) {
			t.Fatalf("required_capabilities = %v, want %v (record: %v)", got, want, record)
		}
	}
	readRecord := func(path string) map[string]any {
		t.Helper()
		status, _, body := h.do(t, http.MethodGet, path, nil, authHeaders(paired.DeviceToken, ""))
		expectStatus(t, "get "+path, status, http.StatusOK, body)
		var record map[string]any
		decodeInto(t, body, &record)
		return record
	}

	// Head detail (read through the paired device): revision 2
	// requirements, identical payload bytes and digest.
	head := readRecord("/v1/saves/" + saveID)
	if head["revision"] != "2" {
		t.Fatalf("head revision = %v, want 2", head["revision"])
	}
	wantCaps(head, contentCaps)
	view := mustGetSave(t, h, paired.DeviceToken, saveID, "")
	assertPayload(t, view, payload)

	// Revision 1 detail keeps its own empty requirement list,
	// rendered as an explicit [] rather than omitted or null.
	first := readRecord("/v1/saves/" + saveID + "?revision=1")
	wantCaps(first, baseCaps)

	// List and versions projections carry each revision's own list.
	status, _, body := h.do(t, http.MethodGet, "/v1/saves", nil, authHeaders(paired.DeviceToken, ""))
	expectStatus(t, "list saves", status, http.StatusOK, body)
	var listed struct {
		Saves []map[string]any `json:"saves"`
	}
	decodeInto(t, body, &listed)
	if len(listed.Saves) != 1 || listed.Saves[0]["save_id"] != saveID {
		t.Fatalf("listed saves = %v, want the one saved revision head", listed.Saves)
	}
	wantCaps(listed.Saves[0], contentCaps)

	status, _, body = h.do(t, http.MethodGet, "/v1/saves/"+saveID+"/versions", nil, authHeaders(paired.DeviceToken, ""))
	expectStatus(t, "list versions", status, http.StatusOK, body)
	var versions struct {
		Versions []map[string]any `json:"versions"`
	}
	decodeInto(t, body, &versions)
	if len(versions.Versions) != 2 {
		t.Fatalf("versions = %d, want 2 (body: %s)", len(versions.Versions), body)
	}
	if versions.Versions[0]["revision"] != "2" || versions.Versions[1]["revision"] != "1" {
		t.Fatalf("versions order = %v, want newest first", versions.Versions)
	}
	wantCaps(versions.Versions[0], contentCaps)
	wantCaps(versions.Versions[1], baseCaps)

	// Malformed requirement declarations are refused before any
	// mutation: omitted, null, unsorted, duplicated, explicit
	// base label, malformed tokens, and over-bound sets.
	tooMany := make([]string, 129)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("cap%03d", i)
	}
	tooLong := make([]string, 50)
	for i := range tooLong {
		tooLong[i] = fmt.Sprintf("c%02d", i) + strings.Repeat("a", 90)
	}
	omittedEnv := baseEnvelope()
	omittedEnv["base_revision"] = "2"
	delete(omittedEnv, "required_capabilities")
	malformed := []struct {
		name string
		body []byte
	}{
		{"omitted", mustMarshal(t, omittedEnv)},
		{"null", withCaps("2", nil)},
		{"unsorted", withCaps("2", []string{"species.gen5@1", "species.aurora@1"})},
		{"duplicate", withCaps("2", []string{"species.aurora@1", "species.aurora@1"})},
		{"explicit base label", withCaps("2", []string{"gen4"})},
		{"empty token", withCaps("2", []string{""})},
		{"token with space", withCaps("2", []string{"bad cap"})},
		{"too many entries", withCaps("2", tooMany)},
		{"too many canonical bytes", withCaps("2", tooLong)},
	}
	for _, tc := range malformed {
		t.Run("malformed/"+tc.name, func(t *testing.T) {
			data := putExpect("malformed put", h, uuidpkg.New().String(), tc.body, http.StatusBadRequest)
			if code := errorBodyOf(t, data).Code; code != "invalid_request" {
				t.Fatalf("malformed put code = %q, want invalid_request (body: %s)", code, data)
			}
		})
	}
	if got := readRecord("/v1/saves/" + saveID); got["revision"] != "2" {
		t.Fatalf("head revision after malformed puts = %v, want 2", got["revision"])
	}

	// A stale base revision loses and changes nothing.
	staleBody := withCaps("1", baseCaps)
	putExpect("stale put", h, uuidpkg.New().String(), staleBody, http.StatusConflict)
	head = readRecord("/v1/saves/" + saveID)
	if head["revision"] != "2" {
		t.Fatalf("head revision after stale put = %v, want 2", head["revision"])
	}
	wantCaps(head, contentCaps)

	// Deletion tombstones the save: the listed tombstone record
	// omits required_capabilities entirely.
	status, data = deleteSaveDo(t, h, account.DeviceToken, saveID, uuidpkg.New().String(), deleteBody(t, "2", "0"))
	expectStatus(t, "delete save", status, http.StatusOK, data)
	var delResp savePutResponse
	decodeInto(t, data, &delResp)
	if delResp.Revision != "3" || !delResp.Deleted {
		t.Fatalf("delete response = %+v, want revision 3 deleted", delResp)
	}
	status, _, body = h.do(t, http.MethodGet, "/v1/saves", nil, authHeaders(paired.DeviceToken, ""))
	expectStatus(t, "list saves after delete", status, http.StatusOK, body)
	decodeInto(t, body, &listed)
	if len(listed.Saves) != 1 {
		t.Fatalf("listed saves after delete = %d, want the tombstone", len(listed.Saves))
	}
	tombstone := listed.Saves[0]
	if tombstone["deleted"] != true || tombstone["revision"] != "3" {
		t.Fatalf("tombstone record = %v", tombstone)
	}
	if _, present := tombstone["required_capabilities"]; present {
		t.Fatalf("tombstone record exposes required_capabilities: %v", tombstone)
	}
}
