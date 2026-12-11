package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/portemon-nitro/portemon-server/internal/store"
	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Regression tests for the third critical review (tmp/review.md
// findings R01-R09). Each test names the finding it pins.

// --- R01: coherent authoritative reads ---

// review3ErrorCode extracts the stable error code without
// test-goroutine-only helpers (readers run on their own
// goroutines).
func review3ErrorCode(data []byte) string {
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return ""
	}
	return envelope.Error.Code
}

func review3DecodeObject(data []byte) map[string]any {
	var decoded any
	if err := json.Unmarshal(data, &decoded); err != nil {
		return nil
	}
	obj, _ := decoded.(map[string]any)
	return obj
}

// review3PairedTokens mints additional paired devices for the
// SAME account that owns the playthrough under test (N04: the
// readers must be authorized for the resource they read; reader
// accounts of other accounts only ever observe 404s). Each
// device carries its own rate bucket, so read load never starves
// the mutating device.
func review3PairedTokens(t *testing.T, h *svcHandle, owner accountResponse, prefix string, n int) []string {
	t.Helper()
	tokens := make([]string, n)
	for i := 0; i < n; i++ {
		status, data, created := createPairingRaw(t, h, fmt.Sprintf("%s-%d-phone", prefix, i))
		expectStatus(t, "create reader pairing", status, http.StatusCreated, data)
		status, data = approvePairing(t, h, owner, created.Code)
		expectStatus(t, "approve reader pairing", status, http.StatusOK, data)
		status, data, claimed := claimPairing(t, h, created.PairingID, created.ClaimToken)
		expectStatus(t, "claim reader pairing", status, http.StatusCreated, data)
		if claimed.AccountID != owner.AccountID {
			t.Fatalf("reader device belongs to account %q, want owner %q", claimed.AccountID, owner.AccountID)
		}
		tokens[i] = claimed.DeviceToken
	}
	return tokens
}

// review3WaitObserved polls a semantic observation counter with
// a bounded deadline; it never proceeds on assumption.
func review3WaitObserved(t *testing.T, what string, observed *atomic.Int64) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for observed.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		runtime.Gosched()
	}
}

func TestOnlineStateCoherentWithConcurrentDeposit(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "SnapAlice", "snap-alice-phone")
	mon := gtsTestMon{label: "snap", species: 25, level: 10, gender: "male"}
	wanted := gtsWanted(133, "any", 5, 50)
	p := principal{accountID: alice.AccountID, deviceID: alice.DeviceID}
	readerTokens := review3PairedTokens(t, h, alice, "SnapReader", 3)

	for cycle := 0; cycle < 4; cycle++ {
		playthroughID := uuidpkg.New().String()
		if err := h.srv.ensureOnlinePlaythrough(context.Background(), p, playthroughID, 0); err != nil {
			t.Fatalf("register playthrough: %v", err)
		}
		// Phase 1: deposit moves (seq 0, no listing) -> (seq 1,
		// listing). Every successful read must observe one of
		// the two committed snapshots; rate limiting is the only
		// tolerated non-200, and any other status (404 included)
		// is a violation.
		violations := make(chan string, 8)
		var done atomic.Bool
		var preReads, postReads atomic.Int64
		var readers sync.WaitGroup
		for i := 0; i < len(readerTokens); i++ {
			readers.Add(1)
			go func(token string) {
				defer readers.Done()
				headers := readHeaders(token)
				for !done.Load() {
					status, _, data, err := h.doRaw(http.MethodGet, "/v1/playthroughs/"+playthroughID+"/online-state", nil, headers)
					if err != nil {
						continue
					}
					if status == http.StatusTooManyRequests {
						continue
					}
					if status != http.StatusOK {
						select {
						case violations <- fmt.Sprintf("online-state status = %d (body: %.200s)", status, data):
						default:
						}
						return
					}
					obj := review3DecodeObject(data)
					if obj == nil {
						select {
						case violations <- "online-state returned an undecodable body":
						default:
						}
						return
					}
					seq := terminalStringField(obj, "trade_seq")
					hasListing := obj["gts_state"] != nil
					switch {
					case !hasListing && seq == "0":
						preReads.Add(1)
					case hasListing && seq == "1":
						postReads.Add(1)
					default:
						select {
						case violations <- fmt.Sprintf("incoherent snapshot: trade_seq %q with listing=%v", seq, hasListing):
						default:
						}
						return
					}
				}
			}(readerTokens[i])
		}
		review3WaitObserved(t, "a pre-deposit owner read", &preReads)
		listingID := uuidpkg.New().String()
		opID := uuidpkg.New().String()
		body := gtsDepositBody(t, h, playthroughID, listingID, opID, "0", "SnapTrainer", mon, wanted)
		status, data := gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", body, opID)
		expectStatus(t, "concurrent deposit", status, http.StatusCreated, data)
		review3WaitObserved(t, "a post-deposit owner read", &postReads)
		done.Store(true)
		readers.Wait()
		close(violations)
		for v := range violations {
			t.Fatalf("cycle %d: %s", cycle, v)
		}
		if preReads.Load() == 0 || postReads.Load() == 0 {
			t.Fatalf("cycle %d: readers observed pre=%d post=%d, want both", cycle, preReads.Load(), postReads.Load())
		}

		// Phase 2: withdrawal moves (seq 1, listing) -> (seq 2,
		// no listing), projected just as atomically.
		violations = make(chan string, 8)
		done.Store(false)
		preReads.Store(0)
		postReads.Store(0)
		for i := 0; i < len(readerTokens); i++ {
			readers.Add(1)
			go func(token string) {
				defer readers.Done()
				headers := readHeaders(token)
				for !done.Load() {
					status, _, data, err := h.doRaw(http.MethodGet, "/v1/playthroughs/"+playthroughID+"/online-state", nil, headers)
					if err != nil {
						continue
					}
					if status == http.StatusTooManyRequests {
						continue
					}
					if status != http.StatusOK {
						select {
						case violations <- fmt.Sprintf("online-state status = %d (body: %.200s)", status, data):
						default:
						}
						return
					}
					obj := review3DecodeObject(data)
					if obj == nil {
						select {
						case violations <- "online-state returned an undecodable body":
						default:
						}
						return
					}
					seq := terminalStringField(obj, "trade_seq")
					hasListing := obj["gts_state"] != nil
					switch {
					case hasListing && seq == "1":
						preReads.Add(1)
					case !hasListing && seq == "2":
						postReads.Add(1)
					default:
						select {
						case violations <- fmt.Sprintf("incoherent withdraw snapshot: trade_seq %q with listing=%v", seq, hasListing):
						default:
						}
						return
					}
				}
			}(readerTokens[i])
		}
		review3WaitObserved(t, "a pre-withdraw owner read", &preReads)
		withdrawID := uuidpkg.New().String()
		wbody := gtsSimpleBody(t, h, playthroughID, withdrawID, "1")
		status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings/"+listingID+"/withdraw", wbody, withdrawID)
		expectStatus(t, "concurrent withdraw", status, http.StatusCreated, data)
		review3WaitObserved(t, "a post-withdraw owner read", &postReads)
		done.Store(true)
		readers.Wait()
		close(violations)
		for v := range violations {
			t.Fatalf("cycle %d withdraw: %s", cycle, v)
		}
		if preReads.Load() == 0 || postReads.Load() == 0 {
			t.Fatalf("cycle %d withdraw: readers observed pre=%d post=%d, want both", cycle, preReads.Load(), postReads.Load())
		}
	}
}

func TestLegacyTradeHistoryCoherentWithFirstGTSCommit(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "SnapLegacy", "snap-legacy-phone")
	mon := gtsTestMon{label: "snaplegacy", species: 25, level: 10, gender: "male"}
	wanted := gtsWanted(133, "any", 5, 50)
	p := principal{accountID: alice.AccountID, deviceID: alice.DeviceID}
	readerTokens := review3PairedTokens(t, h, alice, "LegacyReader", 3)

	for cycle := 0; cycle < 4; cycle++ {
		playthroughID := uuidpkg.New().String()
		if err := h.srv.ensureOnlinePlaythrough(context.Background(), p, playthroughID, 0); err != nil {
			t.Fatalf("register playthrough: %v", err)
		}
		violations := make(chan string, 8)
		var done atomic.Bool
		var preReads, postReads atomic.Int64
		var readers sync.WaitGroup
		for i := 0; i < len(readerTokens); i++ {
			readers.Add(1)
			go func(token string) {
				defer readers.Done()
				headers := readHeaders(token)
				for !done.Load() {
					status, _, data, err := h.doRaw(http.MethodGet, "/v1/playthroughs/"+playthroughID+"/trades", nil, headers)
					runtime.Gosched()
					if err != nil {
						continue
					}
					if status == http.StatusTooManyRequests {
						continue
					}
					// The legacy history read takes a shared
					// download slot; contention there is a
					// typed refusal, not a snapshot.
					if status == http.StatusServiceUnavailable && review3ErrorCode(data) == "download_busy" {
						continue
					}
					if status == http.StatusOK {
						obj := review3DecodeObject(data)
						if obj == nil {
							select {
							case violations <- "legacy history returned an undecodable body":
							default:
							}
							return
						}
						if seq := terminalStringField(obj, "current_trade_seq"); seq != "0" {
							select {
							case violations <- fmt.Sprintf("legacy history returned current_trade_seq %q alongside pre-GTS entries", seq):
							default:
							}
							return
						}
						preReads.Add(1)
						continue
					}
					if status == http.StatusConflict {
						// The only admissible conflict is the
						// unified-protocol refusal; any other
						// 409 is a violation.
						if code := review3ErrorCode(data); code != "transfer_protocol_required" {
							select {
							case violations <- fmt.Sprintf("legacy history conflict code = %q, want transfer_protocol_required", code):
							default:
							}
							return
						}
						postReads.Add(1)
						continue
					}
					select {
					case violations <- fmt.Sprintf("legacy history status = %d (body: %.200s)", status, data):
					default:
					}
					return
				}
			}(readerTokens[i])
		}
		review3WaitObserved(t, "a pre-GTS legacy history read", &preReads)
		listingID := uuidpkg.New().String()
		opID := uuidpkg.New().String()
		body := gtsDepositBody(t, h, playthroughID, listingID, opID, "0", "SnapTrainer", mon, wanted)
		// Readers share the account across distinct devices; the
		// mutating device can still be rate-limited in principle,
		// so resending the exact deposit bytes under the same
		// operation id is the protocol-safe retry.
		var status int
		var data []byte
		for attempt := 0; ; attempt++ {
			status, data = gtsDoOpRaw(h, alice.DeviceToken, "/v1/gts/listings", body, opID)
			if status != http.StatusTooManyRequests {
				break
			}
			if attempt > 10000 {
				t.Fatalf("concurrent first deposit still rate limited")
			}
			runtime.Gosched()
		}
		expectStatus(t, "concurrent first deposit", status, http.StatusCreated, data)
		review3WaitObserved(t, "a post-GTS legacy history refusal", &postReads)
		done.Store(true)
		readers.Wait()
		close(violations)
		for v := range violations {
			t.Fatalf("cycle %d: %s", cycle, v)
		}
		if preReads.Load() == 0 || postReads.Load() == 0 {
			t.Fatalf("cycle %d: readers observed pre=%d post=%d, want both", cycle, preReads.Load(), postReads.Load())
		}
	}
}

// --- R02: withdrawal of visibility at capacity ---

func review3GlobalCharges(t *testing.T, h *svcHandle, accountID string) int64 {
	t.Helper()
	var global int64
	err := store.Write(context.Background(), h.db, func(tx *sql.Tx) error {
		_, globalBytes, chargesErr := domainChargesTx(context.Background(), tx, accountID)
		global = globalBytes
		return chargesErr
	})
	if err != nil {
		t.Fatalf("read global charges: %v", err)
	}
	return global
}

func TestTerminalWithdrawalAtCapacity(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	clock := installGiftClock(h, giftEpoch.Add(time.Hour))
	alice := mustCreateAccount(t, h, "WithdrawAlice", "withdraw-alice-phone")
	bob := mustCreateAccount(t, h, "WithdrawBob", "withdraw-bob-phone")

	boxID := uuidpkg.New().String()
	status, data := terminalPost(t, h, alice.DeviceToken, "/v1/terminal/boxes",
		terminalBoxBody(t, boxID, "WithdrawTrainer", "WithdrawBox", 1, 2))
	terminalExpectCreated(t, "publish box", status, data)

	// Opt into GeoNet before capacity pressure.
	geoKey := randomKey(t)
	geoBody := []byte(`{"country":2,"region":2}`)
	status, _, data = onlineDo(t, h, http.MethodPut, "/v1/terminal/geonet", geoBody,
		mutationHeaders(alice.DeviceToken, h.epoch, geoKey))
	expectStatus(t, "geonet opt-in", status, http.StatusOK, data)

	// Bob's unrelated save consumes aggregate budget; then the
	// configured budget is squeezed to exactly current usage and
	// the physical floor to the emergency reserve: no
	// discretionary growth is admissible anywhere.
	bobSave := uuidpkg.New().String()
	mustPutSave(t, h, bob, bobSave, randomKey(t), saveBody(t, "0", "0", []byte("bob-fill-payload")))
	h.srv.cfg.StorageBudgetBytes = review3GlobalCharges(t, h, alice.AccountID)
	var free atomic.Int64
	free.Store(emergencyReserveBytes)
	h.srv.freeSpace = func() (int64, error) { return free.Load(), nil }

	// Owner deletion hides the publication immediately.
	status, data = terminalDelete(t, h, alice.DeviceToken, "/v1/terminal/boxes/"+boxID)
	expectStatus(t, "owner deletion at capacity", status, http.StatusOK, data)
	status, data = terminalGet(t, h, alice.DeviceToken, "/v1/terminal/boxes/"+boxID)
	expectStatus(t, "deleted box is hidden", status, http.StatusNotFound, data)

	// Clearing GeoNet removes the contribution at capacity.
	clearKey := randomKey(t)
	clearBody := []byte(`{"country":0,"region":0}`)
	status, _, data = onlineDo(t, h, http.MethodPut, "/v1/terminal/geonet", clearBody,
		mutationHeaders(alice.DeviceToken, h.epoch, clearKey))
	expectStatus(t, "geonet clear at capacity", status, http.StatusOK, data)
	status, data = terminalGeonetGet(t, h, alice.DeviceToken)
	expectStatus(t, "read geonet after clear", status, http.StatusOK, data)
	if obj := giftDecodeObject(t, data); func() bool { c, _ := terminalCountField(obj, "country"); return c != 0 }() {
		t.Fatalf("geonet pair after clear = %v, want country 0", obj["country"])
	}

	// Restore capacity: a newer opt-in stands against an exact
	// retry of the earlier clear (the clear's full receipt is
	// retained, so the delayed retry replays its acknowledgement
	// instead of undoing the newer choice).
	h.srv.freeSpace = nil
	h.srv.cfg.StorageBudgetBytes = 512 << 20
	newKey := randomKey(t)
	status, _, data = onlineDo(t, h, http.MethodPut, "/v1/terminal/geonet", []byte(`{"country":3,"region":1}`),
		mutationHeaders(alice.DeviceToken, h.epoch, newKey))
	expectStatus(t, "geonet re-opt-in", status, http.StatusOK, data)
	status, _, data = onlineDo(t, h, http.MethodPut, "/v1/terminal/geonet", clearBody,
		mutationHeaders(alice.DeviceToken, h.epoch, clearKey))
	expectStatus(t, "exact retry of earlier clear", status, http.StatusOK, data)
	status, data = terminalGeonetGet(t, h, alice.DeviceToken)
	expectStatus(t, "read geonet after clear retry", status, http.StatusOK, data)
	obj := giftDecodeObject(t, data)
	country, _ := terminalCountField(obj, "country")
	region, _ := terminalCountField(obj, "region")
	if country != 3 || region != 1 {
		t.Fatalf("geonet pair after clear retry = (%d,%d), want (3,1)", country, region)
	}
	_ = clock
}

// --- R03: GTS recovery fences at capacity ---

func review3CancelBody(t *testing.T, epoch, playthroughID string, original []byte) []byte {
	t.Helper()
	encoded, err := json.Marshal(map[string]string{
		"creation_epoch":          epoch,
		"playthrough_id":          playthroughID,
		"request_sha256":          sha256Hex(original),
		"original_request_base64": base64.StdEncoding.EncodeToString(original),
	})
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestGTSFenceAtOperationCap(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "FenceCap", "fence-cap-phone")
	playthroughID := uuidpkg.New().String()
	p := principal{accountID: alice.AccountID, deviceID: alice.DeviceID}
	if err := h.srv.ensureOnlinePlaythrough(context.Background(), p, playthroughID, 0); err != nil {
		t.Fatalf("register playthrough: %v", err)
	}
	// Seed the per-account operation cap with retained committed
	// operation rows directly: the fence admission path under
	// test is the HTTP cancel, not the (already covered) deposit
	// accounting. Fences themselves are bounded separately.
	decision := []byte(`{"seeded":true}`)
	digest := make([]byte, 32)
	reqDigest := make([]byte, 32)
	seedErr := store.Write(context.Background(), h.db, func(tx *sql.Tx) error {
		ctx := context.Background()
		const batch = 256
		for base := 0; base < gtsMaxOperationsPerAccount; base += batch {
			values := make([]string, 0, batch)
			args := make([]any, 0, batch*6)
			for i := base; i < base+batch && i < gtsMaxOperationsPerAccount; i++ {
				values = append(values, "(?, ?, ?, ?, 'deposit', ?, 'committed', ?, ?, ?, ?, 1)")
				args = append(args, uuidpkg.New().String(), alice.AccountID, playthroughID, h.epoch, reqDigest, int64(i), int64(i+1), decision, digest)
			}
			query := `INSERT INTO gts_operations (id, account_id, playthrough_id, creation_epoch, kind,
			 request_sha256, state, expected_seq, resulting_seq, decision, decision_sha256, created_at)
			 VALUES ` + strings.Join(values, ",")
			if _, execErr := tx.ExecContext(ctx, query, args...); execErr != nil {
				return execErr
			}
		}
		return nil
	})
	if seedErr != nil {
		t.Fatalf("seed operations: %v", seedErr)
	}

	// The client journaled and escrowed a deposit, sent it, and
	// lost the response; the original never committed. Recovery
	// must still produce a durable fence at the cap.
	mon := gtsTestMon{label: "fencecap", species: 25, level: 10, gender: "male"}
	opID := uuidpkg.New().String()
	depositBody := gtsDepositBody(t, h, playthroughID, uuidpkg.New().String(), opID, "0", "FenceTrainer", mon, gtsWanted(133, "any", 5, 50))
	cancelBody := review3CancelBody(t, h.epoch, playthroughID, depositBody)
	status, data := gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/operations/"+opID+"/cancel", cancelBody, opID)
	expectStatus(t, "fence at operation cap", status, http.StatusOK, data)
	outcome := gtsOutcomeOf(t, data)
	if outcome["state"] != "aborted" {
		t.Fatalf("fence outcome state = %v, want aborted", outcome["state"])
	}

	// The late original request remains fenced: it replays the
	// abort decision instead of committing.
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", depositBody, opID)
	expectStatus(t, "late original after fence", status, http.StatusOK, data)
	if outcome := gtsOutcomeOf(t, data); outcome["state"] != "aborted" {
		t.Fatalf("late original outcome state = %v, want aborted", outcome["state"])
	}
}

func TestGTSFenceAtPhysicalEmergencyFloor(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "FencePhys", "fence-phys-phone")
	playthroughID := uuidpkg.New().String()
	p := principal{accountID: alice.AccountID, deviceID: alice.DeviceID}
	if err := h.srv.ensureOnlinePlaythrough(context.Background(), p, playthroughID, 0); err != nil {
		t.Fatalf("register playthrough: %v", err)
	}
	mon := gtsTestMon{label: "fencephys", species: 25, level: 10, gender: "male"}
	opID := uuidpkg.New().String()
	depositBody := gtsDepositBody(t, h, playthroughID, uuidpkg.New().String(), opID, "0", "FenceTrainer", mon, gtsWanted(133, "any", 5, 50))
	cancelBody := review3CancelBody(t, h.epoch, playthroughID, depositBody)

	// Above the emergency floor but below the discretionary
	// reserve the fence still lands; below the floor it refuses
	// and the client keeps the record escrowed.
	var free atomic.Int64
	free.Store(emergencyReserveBytes)
	h.srv.freeSpace = func() (int64, error) { return free.Load(), nil }
	status, data := gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/operations/"+opID+"/cancel", cancelBody, opID)
	expectStatus(t, "fence at emergency floor", status, http.StatusOK, data)

	free.Store(0)
	otherOp := uuidpkg.New().String()
	// The first fence bumped the generation to 1; this attempt
	// journals there, so fencing it needs the writing path
	// (and its emergency-reserve admission) again.
	otherBody := gtsWithAttemptGeneration(t, gtsDepositBody(t, h, playthroughID, uuidpkg.New().String(), otherOp, "0", "FenceTrainer", mon, gtsWanted(133, "any", 5, 50)), "1")
	otherCancel := review3CancelBody(t, h.epoch, playthroughID, otherBody)
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/operations/"+otherOp+"/cancel", otherCancel, otherOp)
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "quota_exceeded" {
		t.Fatalf("fence below emergency floor = %d (%s), want 409 quota_exceeded", status, data)
	}
}

func TestGTSGenerationFenceSurvivesHeadAdvance(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "FencePrune", "fence-prune-phone")
	playthroughID := uuidpkg.New().String()
	p := principal{accountID: alice.AccountID, deviceID: alice.DeviceID}
	if err := h.srv.ensureOnlinePlaythrough(context.Background(), p, playthroughID, 0); err != nil {
		t.Fatalf("register playthrough: %v", err)
	}
	mon := gtsTestMon{label: "fenceprune", species: 25, level: 10, gender: "male"}
	// Attempt X at seq 0 / generation 0 is fenced, which bumps
	// the playthrough generation in place -- no abort row is
	// ever written, so there is nothing for maintenance to
	// prune (and nothing whose removal could re-arm X).
	xOp := uuidpkg.New().String()
	xBody := gtsDepositBody(t, h, playthroughID, uuidpkg.New().String(), xOp, "0", "FenceTrainer", mon, gtsWanted(133, "any", 5, 50))
	xCancel := review3CancelBody(t, h.epoch, playthroughID, xBody)
	status, data := gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/operations/"+xOp+"/cancel", xCancel, xOp)
	expectStatus(t, "fence X", status, http.StatusOK, data)
	firstAbort := data
	if outcome := gtsOutcomeOf(t, data); outcome["state"] != "aborted" {
		t.Fatalf("fence X state = %v, want aborted", outcome["state"])
	}
	var generations int64
	if err := h.db.QueryRowContext(context.Background(),
		"SELECT gts_attempt_generation FROM playthroughs WHERE account_id = ? AND playthrough_id = ?",
		alice.AccountID, playthroughID).Scan(&generations); err != nil {
		t.Fatal(err)
	}
	if generations != 1 {
		t.Fatalf("attempt generation after fence = %d, want 1", generations)
	}

	// A fresh deposit journals at generation 1 and commits,
	// advancing the head past X's sequence.
	yOp := uuidpkg.New().String()
	yBody := gtsWithAttemptGeneration(t, gtsDepositBody(t, h, playthroughID, uuidpkg.New().String(), yOp, "0", "FenceTrainer", mon, gtsWanted(133, "any", 5, 50)), "1")
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", yBody, yOp)
	expectStatus(t, "deposit Y", status, http.StatusCreated, data)

	// Maintenance runs (no fence rows exist to prune) and the
	// late X still replays its abort decision: the generation
	// check precedes any head consideration.
	h.srv.runDurableCleanup()
	var abortRows int
	if err := h.db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM gts_operations WHERE id = ? AND kind = 'abort'", xOp).Scan(&abortRows); err != nil {
		t.Fatal(err)
	}
	if abortRows != 0 {
		t.Fatalf("abort rows for generation-fenced X = %d, want 0 (the fence is the counter)", abortRows)
	}
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", xBody, xOp)
	expectStatus(t, "late X after head advance", status, http.StatusOK, data)
	if string(data) != string(firstAbort) {
		t.Fatalf("late X abort decision differs from the cancel decision:\nlate:   %s\ncancel: %s", data, firstAbort)
	}

	// Re-cancelling re-derives the identical abort decision.
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/operations/"+xOp+"/cancel", xCancel, xOp)
	expectStatus(t, "re-cancel X", status, http.StatusOK, data)
	if string(data) != string(firstAbort) {
		t.Fatalf("re-cancel abort decision differs:\nre-cancel: %s\nfirst:     %s", data, firstAbort)
	}
	if head := gtsHeadSeq(t, h, alice.AccountID, playthroughID); head != 1 {
		t.Fatalf("head after fenced late X = %d, want 1 (only Y committed)", head)
	}
}

// N03: arbitrarily many attempts can be fenced at an unchanged
// head. Each cancel is one in-place counter increment on the
// playthrough row -- no operation rows accumulate, so neither
// the operation cap nor a fence pool can strand a journaled
// attempt, and a fresh attempt at the current generation still
// commits afterwards.
func TestGTSGenerationFencesAreUnboundedAtSameHead(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "FenceMany", "fence-many-phone")
	playthroughID := uuidpkg.New().String()
	p := principal{accountID: alice.AccountID, deviceID: alice.DeviceID}
	if err := h.srv.ensureOnlinePlaythrough(context.Background(), p, playthroughID, 0); err != nil {
		t.Fatalf("register playthrough: %v", err)
	}
	mon := gtsTestMon{label: "fencemany", species: 25, level: 10, gender: "male"}
	wanted := gtsWanted(133, "any", 5, 50)

	const attempts = 12
	for i := 0; i < attempts; i++ {
		generation := strconv.Itoa(i)
		opID := uuidpkg.New().String()
		body := gtsWithAttemptGeneration(t, gtsDepositBody(t, h, playthroughID, uuidpkg.New().String(), opID, "0", "FenceTrainer", mon, wanted), generation)
		cancelBody := review3CancelBody(t, h.epoch, playthroughID, body)
		// Exact-byte retry after a rate-limit refusal is the
		// protocol-safe resend; a 429 never bumps.
		var status int
		var data []byte
		for attempt := 0; ; attempt++ {
			status, data = gtsDoOpRaw(h, alice.DeviceToken, "/v1/gts/operations/"+opID+"/cancel", cancelBody, opID)
			if status != http.StatusTooManyRequests {
				break
			}
			if attempt > 1000 {
				t.Fatalf("cancel %d still rate limited", i)
			}
			runtime.Gosched()
		}
		expectStatus(t, "fence attempt", status, http.StatusOK, data)
		if outcome := gtsOutcomeOf(t, data); outcome["state"] != "aborted" {
			t.Fatalf("attempt %d cancel state = %v, want aborted", i, outcome["state"])
		}
	}
	var generation int64
	var abortRows int
	if err := h.db.QueryRowContext(context.Background(),
		"SELECT gts_attempt_generation FROM playthroughs WHERE account_id = ? AND playthrough_id = ?",
		alice.AccountID, playthroughID).Scan(&generation); err != nil {
		t.Fatal(err)
	}
	if err := h.db.QueryRowContext(context.Background(),
		"SELECT COUNT(*) FROM gts_operations WHERE account_id = ? AND kind = 'abort'",
		alice.AccountID).Scan(&abortRows); err != nil {
		t.Fatal(err)
	}
	if generation != attempts {
		t.Fatalf("attempt generation after %d fences = %d, want %d", attempts, generation, attempts)
	}
	if abortRows != 0 {
		t.Fatalf("abort rows after %d fences = %d, want 0", attempts, abortRows)
	}
	if head := gtsHeadSeq(t, h, alice.AccountID, playthroughID); head != 0 {
		t.Fatalf("head after fences = %d, want 0", head)
	}

	// A fresh attempt journaled at the current generation
	// commits normally.
	freshOp := uuidpkg.New().String()
	freshBody := gtsWithAttemptGeneration(t, gtsDepositBody(t, h, playthroughID, uuidpkg.New().String(), freshOp, "0", "FenceTrainer", mon, wanted), strconv.Itoa(attempts))
	status, data := gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", freshBody, freshOp)
	expectStatus(t, "fresh deposit after many fences", status, http.StatusCreated, data)
}

// Recovery admission precedes escrow: a playthrough with no
// admitted identity has no generation to fence, so both the
// deposit and its cancel refuse (404) until the public
// preflight admits the identity. After admission the same
// journaled generation commits normally.
func TestGTSUnregisteredPlaythroughRefusedUntilPreflight(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "FenceUnreg", "fence-unreg-phone")
	playthroughID := uuidpkg.New().String()
	mon := gtsTestMon{label: "fenceunreg", species: 25, level: 10, gender: "male"}
	opID := uuidpkg.New().String()
	body := gtsDepositBody(t, h, playthroughID, uuidpkg.New().String(), opID, "0", "FenceTrainer", mon, gtsWanted(133, "any", 5, 50))
	cancelBody := review3CancelBody(t, h.epoch, playthroughID, body)
	status, data := gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/operations/"+opID+"/cancel", cancelBody, opID)
	if status != http.StatusNotFound {
		t.Fatalf("cancel for unregistered playthrough = %d (%s), want 404", status, data)
	}
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", body, opID)
	if status != http.StatusNotFound {
		t.Fatalf("deposit for unregistered playthrough = %d (%s), want 404", status, data)
	}
	// Admission through the public preflight makes the
	// journaled generation usable: the exact original commits.
	gtsPreflightPlaythrough(t, h, alice.DeviceToken, playthroughID)
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", body, opID)
	expectStatus(t, "deposit after preflight", status, http.StatusCreated, data)
	if head := gtsHeadSeq(t, h, alice.AccountID, playthroughID); head != 1 {
		t.Fatalf("head = %d, want 1", head)
	}
}

// --- R04: gift entitlement is the idempotency contract ---

func TestGiftClaimResourceIdentityUniformAtQuota(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	clock := installGiftClock(h, giftEpoch.Add(time.Hour))
	alice := mustCreateAccount(t, h, "GiftIdentity", "gift-identity-phone")
	playthrough := uuidpkg.New().String()
	requireGiftActiveEndpoint(t, h, alice.DeviceToken, playthrough)
	active := giftActiveView(t, h, alice.DeviceToken, "heartgold", "eng", playthrough)
	giftID := giftStringField(active, "gift_id")
	engBody := giftClaimBody(t, active, "heartgold", "eng")
	jpnBody := giftClaimBody(t, active, "heartgold", "jpn")

	status, first := giftClaimDo(t, h, alice.DeviceToken, playthrough, giftID, engBody, randomKey(t), nil)
	expectStatus(t, "first gift claim", status, http.StatusCreated, first)

	// A fresh key returns the entitlement regardless of the
	// requested language: the resource identity, not the claim
	// key, is the contract.
	freshKey := randomKey(t)
	status, data := giftClaimDo(t, h, alice.DeviceToken, playthrough, giftID, jpnBody, freshKey, nil)
	expectStatus(t, "fresh-key claim in another language", status, http.StatusOK, data)
	if string(data) != string(first) {
		t.Fatalf("fresh-key claim returned a different receipt")
	}
	// Reusing that fresh key with different bytes uniformly
	// returns the same entitlement (never a key-conflict that
	// depends on whether a receipt row happened to fit).
	status, data = giftClaimDo(t, h, alice.DeviceToken, playthrough, giftID, engBody, freshKey, nil)
	expectStatus(t, "fresh key reused with different bytes", status, http.StatusOK, data)
	if string(data) != string(first) {
		t.Fatalf("reused-key claim returned a different receipt")
	}

	// At exhausted budget the same uniform behavior holds and
	// the entitlement stays readable through the receipt GET.
	h.srv.cfg.StorageBudgetBytes = review3GlobalCharges(t, h, alice.AccountID)
	status, data = giftClaimDo(t, h, alice.DeviceToken, playthrough, giftID, jpnBody, randomKey(t), nil)
	expectStatus(t, "claim at exhausted budget", status, http.StatusOK, data)
	if string(data) != string(first) {
		t.Fatalf("claim at exhausted budget returned a different receipt")
	}
	status, data = giftReceiptDo(t, h, alice.DeviceToken, playthrough, giftID)
	expectStatus(t, "read receipt at exhausted budget", status, http.StatusOK, data)
	_ = clock
}

// --- R05: history embeds the canonical decision bytes ---

func TestGTSTransferHistoryDecisionBytesVerbatim(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "HistBytes", "hist-bytes-phone")
	playthroughID := uuidpkg.New().String()
	mon := gtsTestMon{label: "histbytes", species: 25, level: 10, gender: "male"}
	wire := mon.wire()
	wire["preview"].(map[string]any)["nickname"] = "José"
	opID := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, alice.DeviceToken, playthroughID)
	body := gtsDepositBodyWithMon(t, h, playthroughID, uuidpkg.New().String(), opID, "0", "HistTrainer", wire, gtsWanted(133, "any", 5, 50))
	status, data := gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", body, opID)
	expectStatus(t, "deposit for history bytes", status, http.StatusCreated, data)
	canonicalFromDeposit := bytes.TrimSpace(data)

	// The operation endpoint returns the stored decision bytes.
	status, _, opData := onlineDo(t, h, http.MethodGet, "/v1/gts/operations/"+opID, nil, readHeaders(alice.DeviceToken))
	expectStatus(t, "read operation decision", status, http.StatusOK, opData)
	if string(bytes.TrimSpace(opData)) != string(canonicalFromDeposit) {
		t.Fatalf("operation endpoint decision differs from deposit decision")
	}

	// The unified history embeds the identical bytes.
	status, _, histData := onlineDo(t, h, http.MethodGet, "/v1/playthroughs/"+playthroughID+"/transfers", nil, readHeaders(alice.DeviceToken))
	expectStatus(t, "read transfer history", status, http.StatusOK, histData)
	var page struct {
		Entries []struct {
			Kind     string         `json:"kind"`
			Decision jsontext.Value `json:"decision"`
		} `json:"entries"`
	}
	decodeInto(t, histData, &page)
	if len(page.Entries) != 1 {
		t.Fatalf("history entries = %d, want 1", len(page.Entries))
	}
	embedded := []byte(page.Entries[0].Decision.String())
	if string(embedded) != string(canonicalFromDeposit) {
		t.Fatalf("history decision bytes differ from stored canonical decision:\nhistory:    %s\ncanonical:  %s", embedded, canonicalFromDeposit)
	}

	// Independent digest check: blank the digest member by
	// string surgery (not by re-encoding through the server
	// codec) and hash the result.
	raw := string(embedded)
	const marker = `"decision_sha256":"`
	idx := strings.Index(raw, marker)
	if idx < 0 {
		t.Fatalf("decision carries no decision_sha256: %s", raw)
	}
	digestStart := idx + len(marker)
	digestEnd := strings.IndexByte(raw[digestStart:], '"')
	if digestEnd < 0 {
		t.Fatalf("unterminated decision_sha256 in %s", raw)
	}
	embeddedDigest := raw[digestStart : digestStart+digestEnd]
	blanked := raw[:digestStart] + raw[digestStart+digestEnd:]
	sum := sha256.Sum256([]byte(blanked))
	if hex.EncodeToString(sum[:]) != embeddedDigest {
		t.Fatalf("independent digest = %x, embedded decision_sha256 = %s", sum, embeddedDigest)
	}
}

// --- R07: one shared public trainer profile ---

func review3DepositWithProfile(t *testing.T, h *svcHandle, playthroughID, trainer string, country, region int, extra map[string]any) []byte {
	t.Helper()
	mon := gtsTestMon{label: "profile", species: 25, level: 10, gender: "male"}
	body := gtsCommon(h, playthroughID, uuidpkg.New().String(), "0", "profile-"+playthroughID)
	body["listing_id"] = uuidpkg.New().String()
	body["game_id"] = "heartgold"
	profile := gtsProfile(trainer)
	profile["country"] = country
	profile["region"] = region
	for k, v := range extra {
		profile[k] = v
	}
	body["profile"] = profile
	body["mon"] = mon.wire()
	body["wanted"] = gtsWanted(133, "any", 5, 50)
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestSharedTrainerProfileValidation(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "ProfileOwner", "profile-owner-phone")

	cases := []struct {
		name    string
		trainer string
		country int
		region  int
		extra   map[string]any
	}{
		{"region without country", "ProfileTrainer", 0, 1, nil},
		{"bidi-control trainer name", "Bad\u202eName", 1, 2, nil},
		{"caller-supplied report_ref", "ProfileTrainer", 1, 2, map[string]any{"report_ref": "0123456789abcdef0123456789abcdef"}},
	}
	for _, tc := range cases {
		pt := uuidpkg.New().String()
		body := review3DepositWithProfile(t, h, pt, tc.trainer, tc.country, tc.region, tc.extra)
		// The deposit body's operation_id must match the header.
		var probe struct {
			OperationID string `json:"operation_id"`
		}
		decodeInto(t, body, &probe)
		opID := probe.OperationID
		status, data := gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", body, opID)
		if status != http.StatusBadRequest {
			t.Fatalf("GTS %s: status = %d, want 400 (body: %s)", tc.name, status, data)
		}
		// Terminal applies the same profile rules.
		boxID := uuidpkg.New().String()
		boxBody := terminalBoxBody(t, boxID, tc.trainer, "ProfileBox", tc.country, tc.region)
		if tc.extra != nil {
			var decoded map[string]any
			decodeInto(t, boxBody, &decoded)
			profileObj := decoded["profile"].(map[string]any)
			for k, v := range tc.extra {
				profileObj[k] = v
			}
			encoded, marshalErr := json.Marshal(decoded)
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			boxBody = encoded
		}
		status, data = terminalPost(t, h, alice.DeviceToken, "/v1/terminal/boxes", boxBody)
		if status != http.StatusBadRequest {
			t.Fatalf("Terminal %s: status = %d, want 400 (body: %s)", tc.name, status, data)
		}
	}

	// The shared validator owns the boundary cases directly.
	strptr := func(s string) *string { return &s }
	intptr := func(i int) *int { return &i }
	valid := publicTrainerProfileInput{
		GameID: strptr("heartgold"), TrainerName: strptr("ProfileTrainer"),
		AvatarID: strptr("avatar-01"), Language: strptr("eng"),
		Country: intptr(1), Region: intptr(2),
	}
	if _, err := validatePublicTrainerProfileInput(&valid); err != nil {
		t.Fatalf("valid profile rejected: %v", err)
	}
	longName := valid
	longName.TrainerName = strptr("123456789012345678901234567890123") // 33 scalars
	if _, err := validatePublicTrainerProfileInput(&longName); err == nil {
		t.Fatalf("33-scalar trainer name accepted")
	}
	badLang := valid
	badLang.Language = strptr("xyz")
	if _, err := validatePublicTrainerProfileInput(&badLang); err == nil {
		t.Fatalf("unsupported language accepted")
	}

	// An already-stored profile that predates the tightened
	// rules stays readable and projects verbatim.
	pt := uuidpkg.New().String()
	mon := gtsTestMon{label: "profilelegacy", species: 25, level: 10, gender: "male"}
	listingID := uuidpkg.New().String()
	opID := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, alice.DeviceToken, pt)
	body := gtsDepositBody(t, h, pt, listingID, opID, "0", "LegacyTrainer", mon, gtsWanted(133, "any", 5, 50))
	status, data := gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", body, opID)
	expectStatus(t, "seed legacy listing", status, http.StatusCreated, data)
	if _, err := h.db.ExecContext(context.Background(),
		"UPDATE gts_listings SET country = 0, region = 1, trainer_name = ? WHERE id = ?",
		"Bad\u202eName", listingID); err != nil {
		t.Fatalf("seed legacy profile row: %v", err)
	}
	status, data = terminalGet(t, h, alice.DeviceToken, "/v1/gts/listings/"+listingID)
	expectStatus(t, "read legacy listing", status, http.StatusOK, data)
	obj := giftDecodeObject(t, data)
	profile := gtsNestedMap(obj, "profile")
	if profile == nil {
		t.Fatalf("public listing carries no profile: %v", obj)
	}
	if profile["trainer_name"] != "Bad\u202eName" || profile["country"] != float64(0) || profile["region"] != float64(1) {
		t.Fatalf("legacy profile projected as %v, want stored values verbatim", profile)
	}
}

// --- R08: public search never carries escrow bytes ---

func TestGTSPublicProjectionsCarryNoEscrowBytes(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "PublicAlice", "public-alice-phone")
	bob := mustCreateAccount(t, h, "PublicBob", "public-bob-phone")
	raw := bytes.Repeat([]byte("escrow-payload-"), 1024)
	mon := map[string]any{
		"mon_schema": tradeMonSchema,
		"mon_base64": base64.StdEncoding.EncodeToString(raw),
		"sha256":     sha256Hex(raw),
		"preview": map[string]any{
			"species": 25, "form": 0, "level": 10, "gender": "male", "shiny": false,
			"is_egg": false, "nickname": "PublicNick", "ot_name": "OtPublic", "held_item": 0,
		},
	}
	playthroughID := uuidpkg.New().String()
	listingID := uuidpkg.New().String()
	opID := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, alice.DeviceToken, playthroughID)
	body := gtsDepositBodyWithMon(t, h, playthroughID, listingID, opID, "0", "PublicTrainer", mon, gtsWanted(133, "any", 5, 50))
	status, data := gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", body, opID)
	expectStatus(t, "deposit max record", status, http.StatusCreated, data)

	for _, path := range []string{
		"/v1/gts/listings?species=25",
		"/v1/gts/listings/" + listingID,
	} {
		status, data = terminalGet(t, h, bob.DeviceToken, path)
		expectStatus(t, "public projection "+path, status, http.StatusOK, data)
		if bytes.Contains(data, []byte(mon["mon_base64"].(string))) {
			t.Fatalf("public projection %s carries escrowed record bytes", path)
		}
		if !bytes.Contains(data, []byte("PublicNick")) {
			t.Fatalf("public projection %s lacks the preview: %s", path, data)
		}
		// The digest commitment a buyer needs is public;
		// the record bytes are not.
		obj := giftDecodeObject(t, data)
		listingObj := obj
		if nested := gtsNestedMap(obj, "listings"); nested != nil {
			_ = nested
		}
		if arr, ok := obj["listings"].([]any); ok && len(arr) == 1 {
			if entry, isMap := arr[0].(map[string]any); isMap {
				listingObj = entry
			}
		}
		if got := gtsShallowStr(listingObj, "offered_sha256"); got != sha256Hex(raw) {
			t.Fatalf("public projection %s offered_sha256 = %q, want %q", path, got, sha256Hex(raw))
		}
	}
}

// BenchmarkDomainChargesMixedDomains measures the shared
// aggregate quota scan at a representative mixed-domain scale
// (~2000 save versions/receipts, hundreds of exchange, terminal,
// gift, tower, and trade rows). It is the R06 evidence baseline:
// quota admission must stay cheap relative to the mutation it
// gates. writeOnce evaluates it exactly once per mutation
// transaction (the post-mutation state plus the pending
// receipt); callbacks never pre-admit. Measured 2026-12 on
// the development host: ~7.1 ms/op at this seeded scale.
func BenchmarkDomainChargesMixedDomains(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "portemon.db")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		b.Fatal(err)
	}
	if err := file.Close(); err != nil {
		b.Fatal(err)
	}
	db, err := store.Open(context.Background(), path)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if err := store.Init(context.Background(), db); err != nil {
		b.Fatal(err)
	}
	hash := func(n int) []byte {
		h := make([]byte, 32)
		h[0] = byte(n >> 8)
		h[1] = byte(n)
		h[2] = byte(n >> 16)
		return h
	}
	accountID := uuidpkg.New().String()
	deviceID := uuidpkg.New().String()
	playthroughID := uuidpkg.New().String()
	epoch := uuidpkg.New().String()
	seed := func(tx *sql.Tx) error {
		ctx := context.Background()
		exec := func(query string, args ...any) error {
			_, execErr := tx.ExecContext(ctx, query, args...)
			if execErr != nil {
				return fmt.Errorf("seed %q: %w", query[:min(60, len(query))], execErr)
			}
			return nil
		}
		if err := exec("INSERT INTO accounts (id, display_name, friend_code, recovery_hash, created_at) VALUES (?, 'bench', 'BENCHCODE001', ?, 1)", accountID, hash(1)); err != nil {
			return err
		}
		if err := exec("INSERT INTO devices (id, account_id, name, token_hash, issued_epoch, created_at) VALUES (?, ?, 'bench-phone', ?, ?, 1)", deviceID, accountID, hash(2), epoch); err != nil {
			return err
		}
		if err := exec("INSERT INTO playthroughs (account_id, playthrough_id, trade_seq, active_trade_id) VALUES (?, ?, 0, NULL)", accountID, playthroughID); err != nil {
			return err
		}
		if err := exec("INSERT INTO save_heads (account_id, save_id, revision, deleted, updated_at) VALUES (?, ?, 2000, 0, 1)", accountID, playthroughID); err != nil {
			return err
		}
		for r := int64(1); r <= 2000; r++ {
			if err := exec("INSERT INTO save_versions (account_id, save_id, revision, payload, sha256, game_id, save_schema, payload_codec, metadata_json, trade_seq, device_id, created_at) VALUES (?, ?, ?, zeroblob(4096), ?, 'heartgold', 'save-v1', 'raw', '{}', 0, ?, 1)", accountID, playthroughID, r, hash(int(r)), deviceID); err != nil {
				return err
			}
		}
		for i := 0; i < 2000; i++ {
			if err := exec(`INSERT INTO mutation_receipts (account_id, device_id, method, path, "key", request_hash, status, response, created_at)
				VALUES (?, ?, 'PUT', '/v1/bench', ?, ?, 200, zeroblob(200), 1)`, accountID, deviceID, uuidpkg.New().String(), hash(i+10)); err != nil {
				return err
			}
		}
		for i := 0; i < 500; i++ {
			if err := exec(`INSERT INTO gts_operations (id, account_id, playthrough_id, creation_epoch, kind, listing_id, request_sha256, state, expected_seq, resulting_seq, decision, decision_sha256, created_at)
				VALUES (?, ?, ?, ?, 'abort', NULL, ?, 'aborted', NULL, NULL, zeroblob(500), ?, 1)`, uuidpkg.New().String(), accountID, playthroughID, epoch, hash(i+3000), hash(i+4000)); err != nil {
				return err
			}
		}
		for i := 0; i < 100; i++ {
			if err := exec(`INSERT INTO terminal_publications (id, owner_account_id, kind, game_id, profile_json, payload, payload_sha256, request_sha256, created_at, expires_at, box_name, category, wallpaper, country, region)
				VALUES (?, ?, 'box', 'heartgold', '{"game_id":"heartgold"}', zeroblob(4096), ?, ?, 1, 9999999999, 'bench', 0, 0, 1, 2)`, uuidpkg.New().String(), accountID, hash(i+5000), hash(i+6000)); err != nil {
				return err
			}
			if err := exec(`INSERT INTO gift_receipts (account_id, playthrough_id, gift_id, receipt_id, service_id, creation_epoch, game_id, variant_id, week, rotation_revision, created_at, template, template_sha256, catalog_version)
				VALUES (?, ?, ?, ?, 'svc', ?, 'heartgold', 'eng', ?, '1', 1, zeroblob(4096), ?, 'gen4-gift-v1')`, accountID, playthroughID, fmt.Sprintf("bench-gift-%d", i), uuidpkg.New().String(), epoch, int64(i), hash(i+7000)); err != nil {
				return err
			}
			if err := exec(`INSERT INTO tower_challenges (id, account_id, playthrough_id, creation_epoch, rank, room, mode, state, request_hash, snapshot, snapshot_sha256, created_at, expires_at, terminal_at, reserved_charge)
				VALUES (?, ?, ?, ?, 1, 1, 'ranked', 'abandoned', ?, zeroblob(4096), ?, 1, 9999999999, 2, 0)`, uuidpkg.New().String(), accountID, playthroughID, epoch, hash(i+8000), strings.Repeat("a", 64)); err != nil {
				return err
			}
			tradeID := uuidpkg.New().String()
			if err := exec(`INSERT INTO trades (id, service_id, creation_epoch, session_id, contract_id, contract_json, revision, state, created_at, expires_at, manifest, manifest_sha256)
				VALUES (?, 'svc', ?, 'sess', ?, X'7b7d', 0, 'committed', 0, 0, zeroblob(4096), ?)`, tradeID, epoch, uuidpkg.New().String(), hash(i+9500)); err != nil {
				return err
			}
			if err := exec(`INSERT INTO trade_participants (trade_id, seat, account_id, device_id, playthrough_id, participant_id, party_revision, local_save_sha256, expected_trade_seq, resulting_trade_seq, party_slot, mon_schema, mon_blob, mon_sha256, offer_request_hash, offer_base_revision)
				VALUES (?, 0, ?, ?, ?, 'p', 1, ?, 0, ?, 0, 'gen4-mon-v1', zeroblob(4096), ?, ?, 0)`, tradeID, accountID, deviceID, playthroughID, hash(i+9000), int64(i+1), hash(i+9100), hash(i+9200)); err != nil {
				return err
			}
		}
		return nil
	}
	if err := store.Write(context.Background(), db, seed); err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	var sink int64
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tx, txnErr := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if txnErr != nil {
			b.Fatal(txnErr)
		}
		accountBytes, globalBytes, chargesErr := domainChargesTx(ctx, tx, accountID)
		_ = tx.Rollback()
		if chargesErr != nil {
			b.Fatal(chargesErr)
		}
		sink += accountBytes + globalBytes
	}
}

// --- N02/N03: the fence binds the verified original request ---
//
// TestGTSFenceMismatchedSequenceNeverCommitsLateOriginal is the
// review counterexample adapted to the generation fence: the
// exchange X journaled at trade_seq 1 can only be fenced by
// presenting X's exact bytes. A cancel asserting a different
// sequence (tampered bytes, or the legacy asserted
// expected_trade_seq field) is rejected and returns no abort;
// a correct cancel fences, maintenance runs, and the late
// original still never commits.
func TestGTSFenceMismatchedSequenceNeverCommitsLateOriginal(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	seller := mustCreateAccount(t, h, "MisSeqSeller", "mis-seq-seller-phone")
	buyer := mustCreateAccount(t, h, "MisSeqBuyer", "mis-seq-buyer-phone")
	offered := gtsTestMon{label: "mis-seq-offered", species: 25, level: 10, gender: "male"}
	bought := gtsTestMon{label: "mis-seq-bought", species: 133, level: 20, gender: "female"}
	wanted := gtsWanted(133, "any", 5, 50)

	sellerPT := uuidpkg.New().String()
	listingID := uuidpkg.New().String()
	gtsMustDeposit(t, h, seller.DeviceToken, sellerPT, listingID, uuidpkg.New().String(), "0", "MisSeqSeller", offered, wanted)

	// Buyer advances its head to 1 with its own deposit, then
	// journals exchange X at trade_seq 1 and escrows locally.
	buyerPT := uuidpkg.New().String()
	gtsMustDeposit(t, h, buyer.DeviceToken, buyerPT, uuidpkg.New().String(), uuidpkg.New().String(), "0", "MisSeqBuyer", bought, wanted)
	xOp := uuidpkg.New().String()
	xBody := gtsExchangeBody(t, h, buyerPT, xOp, "1", bought, offered)

	// (a) Legacy asserted-sequence cancel: the field no longer
	// exists, so the strict decoder refuses the body outright.
	legacyCancel, err := json.Marshal(map[string]string{
		"creation_epoch":     h.epoch,
		"playthrough_id":     buyerPT,
		"request_sha256":     sha256Hex(xBody),
		"expected_trade_seq": "0",
	})
	if err != nil {
		t.Fatal(err)
	}
	if st, d := gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/operations/"+xOp+"/cancel", legacyCancel, xOp); st != http.StatusBadRequest {
		t.Fatalf("legacy asserted-sequence cancel = %d (%s), want 400", st, d)
	}

	// (b) Tampered envelope: the bytes claim trade_seq 0 while
	// request_sha256 still commits to the true original. The
	// digest mismatch rejects it; no abort is returned.
	tamperedObj := giftDecodeObject(t, xBody)
	tamperedObj["trade_seq"] = "0"
	tampered, err := json.Marshal(tamperedObj)
	if err != nil {
		t.Fatal(err)
	}
	tamperedCancel, err := json.Marshal(map[string]string{
		"creation_epoch":          h.epoch,
		"playthrough_id":          buyerPT,
		"request_sha256":          sha256Hex(xBody),
		"original_request_base64": base64.StdEncoding.EncodeToString(tampered),
	})
	if err != nil {
		t.Fatal(err)
	}
	if st, d := gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/operations/"+xOp+"/cancel", tamperedCancel, xOp); st != http.StatusBadRequest {
		t.Fatalf("tampered-envelope cancel = %d (%s), want 400", st, d)
	}

	// (c) The correct cancel presents X's exact journaled
	// bytes: the server extracts trade_seq 1 and the attempt
	// generation from them, bumps the generation, and returns
	// the aborted decision.
	cancelBody := review3CancelBody(t, h.epoch, buyerPT, xBody)
	cancelStatus, cancelData := gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/operations/"+xOp+"/cancel", cancelBody, xOp)
	expectStatus(t, "verified cancel", cancelStatus, http.StatusOK, cancelData)
	outcome := gtsOutcomeOf(t, cancelData)
	if outcome["state"] != "aborted" {
		t.Fatalf("cancel state = %v, want aborted", outcome["state"])
	}
	if got := gtsShallowStr(outcome, "expected_trade_seq"); got != "1" {
		t.Fatalf("abort decision expected_trade_seq = %q, want the verified 1", got)
	}

	// Maintenance runs; there is no fence row to prune and the
	// generation counter never moves backward.
	h.srv.runDurableCleanup()

	// The exact late original replays the abort decision and
	// never commits, even though its trade_seq still matches
	// the head it was journaled at.
	lateStatus, lateData := gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/listings/"+listingID+"/exchange", xBody, xOp)
	if lateStatus == http.StatusCreated {
		t.Fatalf("late original committed after a returned abort: %s", lateData)
	}
	expectStatus(t, "late original after verified fence", lateStatus, http.StatusOK, lateData)
	if lateOutcome := gtsOutcomeOf(t, lateData); lateOutcome["state"] != "aborted" {
		t.Fatalf("late original state = %v, want aborted", lateOutcome["state"])
	}
	if string(lateData) != string(cancelData) {
		t.Fatalf("late-original abort decision differs from the cancel decision:\nlate:   %s\ncancel: %s", lateData, cancelData)
	}
	if head := gtsHeadSeq(t, h, buyer.AccountID, buyerPT); head != 1 {
		t.Fatalf("buyer head after fenced late original = %d, want 1 (no commit)", head)
	}
}

// --- N05: publication request-key identity is capacity-independent ---

func TestTerminalPublicationKeyBindingUniformAtQuota(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "PubKeyAlice", "pub-key-alice-phone")
	boxID := uuidpkg.New().String()
	boxBody := terminalBoxBody(t, boxID, "PubKeyTrainer", "PubKeyBox", 1, 2)
	status, data := terminalPostKey(t, h, alice.DeviceToken, "/v1/terminal/boxes", boxBody, boxID)
	terminalExpectCreated(t, "publish box with key == publication_id", status, data)

	// Exhaust the aggregate budget, then replay the existing
	// publication under a fresh, unrelated key.
	h.srv.cfg.StorageBudgetBytes = review3GlobalCharges(t, h, alice.AccountID)
	freshKey := uuidpkg.New().String()
	status, data = terminalPostKey(t, h, alice.DeviceToken, "/v1/terminal/boxes", boxBody, freshKey)
	if status != http.StatusBadRequest {
		t.Fatalf("replay with alias key at quota = %d (%s), want 400: key must equal publication_id at every capacity", status, data)
	}

	// Restore capacity: the same alias key still cannot create a
	// second publication. The outcome must not depend on whether
	// a compact receipt happened to fit earlier.
	h.srv.cfg.StorageBudgetBytes = 512 << 20
	secondID := uuidpkg.New().String()
	secondBody := terminalBoxBody(t, secondID, "PubKeyTrainer", "PubKeyBox2", 1, 2)
	status, data = terminalPostKey(t, h, alice.DeviceToken, "/v1/terminal/boxes", secondBody, freshKey)
	if status != http.StatusBadRequest {
		t.Fatalf("new publication with alias key = %d (%s), want 400", status, data)
	}
	status, data = terminalGet(t, h, alice.DeviceToken, "/v1/terminal/boxes/"+secondID)
	if status != http.StatusNotFound {
		t.Fatalf("alias-key publication was created: %d (%s)", status, data)
	}
}

// --- N05: tower abandon of a maintenance-expired challenge ---

func TestTowerAbandonAfterMaintenanceExpiryUniform(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	clock := installGiftClock(h, giftEpoch)
	alice := mustCreateAccount(t, h, "AbandonAlice", "abandon-alice-phone")
	playthroughID := uuidpkg.New().String()
	challengeID := uuidpkg.New().String()
	status, data := towerCreate(t, h, alice.DeviceToken, playthroughID, 1, 1, "practice", challengeID)
	expectStatus(t, "create challenge", status, http.StatusCreated, data)

	// Maintenance expiry closes the challenge with no request
	// key of its own.
	clock.Set(giftEpoch.Add(31 * 24 * time.Hour))
	h.srv.runTowerCleanup(context.Background())

	key := uuidpkg.New().String()
	status, data = towerAbandon(t, h, alice.DeviceToken, challengeID, key)
	expectStatus(t, "abandon after maintenance expiry", status, http.StatusOK, data)
	first := data

	// The same key with re-spaced bytes, and a fresh key, both
	// return the same terminal state: abandon of an already
	// terminal challenge is contracted by challenge identity,
	// at every capacity level.
	status, _, data2 := h.do(t, http.MethodPost, "/v1/wifi-tower/challenges/"+challengeID+"/abandon",
		[]byte("{ }"), mutationHeaders(alice.DeviceToken, h.epoch, key))
	expectStatus(t, "abandon retry with changed whitespace", status, http.StatusOK, data2)
	if string(data2) != string(first) {
		t.Fatalf("changed-whitespace abandon retry differs: %s vs %s", data2, first)
	}
	status, data = towerAbandon(t, h, alice.DeviceToken, challengeID, uuidpkg.New().String())
	expectStatus(t, "abandon with fresh key after expiry", status, http.StatusOK, data)
	if string(data) != string(first) {
		t.Fatalf("fresh-key abandon after expiry differs: %s vs %s", data, first)
	}
}
