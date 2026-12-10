package server

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

type battleReportParticipantView struct {
	Seat        int `json:"seat"`
	Diagnostics any `json:"diagnostics"`
}

type battleMismatchReportView struct {
	Seat        int    `json:"seat"`
	StateSHA256 string `json:"state_sha256"`
	RNGCalls    string `json:"rng_calls"`
	Next        any    `json:"next"`
}

type battleMismatchView struct {
	Boundary        string                     `json:"boundary"`
	DifferingFields []string                   `json:"differing_fields"`
	Reports         []battleMismatchReportView `json:"reports"`
}

type battleTruncationView struct {
	Boundaries      bool `json:"boundaries"`
	ReleasedChoices bool `json:"released_choices"`
}

type battleReportView struct {
	BattleID        string                        `json:"battle_id"`
	SessionID       string                        `json:"session_id"`
	BootID          string                        `json:"boot_id"`
	Contract        sessionContractView           `json:"contract"`
	Participants    []battleReportParticipantView `json:"participants"`
	RNG             *battleRNGView                `json:"rng"`
	Result          *battleResultView             `json:"result"`
	Mismatch        *battleMismatchView           `json:"mismatch"`
	Boundaries      []any                         `json:"boundaries"`
	ReleasedChoices []any                         `json:"released_choices"`
	Truncation      battleTruncationView          `json:"truncation"`
}

func battleReportGet(t *testing.T, h *svcHandle, p *onlinePlayer, battleID string) (int, []byte, battleReportView) {
	t.Helper()
	status, data := battleDo(t, h, http.MethodGet, "/v1/battles/"+battleID+"/report", nil, p.acct.DeviceToken)
	var report battleReportView
	if status == http.StatusOK {
		decodeInto(t, data, &report)
	}
	return status, data, report
}

// No read path -- snapshot, team fetch, event replay, live or
// terminal report, or error body -- reveals a pending team or
// choice, and an abort discards the pending input while keeping
// the already-released history.
func TestBattleSealedInputsAbsentFromDiagnostics(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "diag-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "diag-bob-phone", "Bobby")
	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "union_room", defaultBattleAdvertisement())
	frozen := startFrozenPair(t, h, alice, bob, "union_room", "battle", "single", "private")
	players := []*onlinePlayer{alice, bob}

	battleID := uuidpkg.New().String()
	mustBattleCreate(t, h, alice, frozen, battleID)
	team0, team1 := loadBattleTeam(t, 0), loadBattleTeam(t, 1)

	assertClean := func(what string, data []byte, secrets ...string) {
		t.Helper()
		assertAbsentFromBytes(t, what, data, secrets...)
	}

	// One setup in: the live report and every other read path are
	// clean of that team's bytes and digest, and the RNG is still
	// unreleased there.
	mustBattleSetup(t, h, alice, battleID, 0)
	status, reportData, report := battleReportGet(t, h, bob, battleID)
	expectStatus(t, "live report before setup barrier", status, http.StatusOK, reportData)
	assertClean("live report before setup barrier", reportData, team0.TeamBase64, team0.SHA256, team1.TeamBase64, team1.SHA256)
	if report.RNG != nil {
		t.Fatalf("live report rng before release = %+v, want null", report.RNG)
	}
	_, snapshotData := mustBattleSnapshot(t, h, bob, battleID)
	assertClean("snapshot before setup barrier", snapshotData, team0.TeamBase64, team0.SHA256)
	assertClean("events before setup barrier", battleEventsBytes(t, h, bob), team0.TeamBase64, team0.SHA256)

	mustBattleSetup(t, h, bob, battleID, 1)
	choice0, choice1 := loadBattleChoice(t, 0), loadBattleChoice(t, 1)
	mustBattleBoundaries(t, h, players, battleID, "0", battleStateHash("diag-0"), "3", battleDecisionNext("diag-batch-0", []int{0, 1}))

	// Alice's choice is pending: invisible everywhere, including
	// a reconnect-style event replay from cursor 0.
	status, data := battleChoiceRaw(t, h, alice, battleID, "0", "diag-batch-0", choice0.ChoicesBase64, choice0.SHA256)
	expectStatus(t, "alice sealed choice", status, http.StatusOK, data)
	_, snapshotData = mustBattleSnapshot(t, h, bob, battleID)
	assertClean("snapshot with pending choice", snapshotData, choice0.ChoicesBase64, choice0.SHA256)
	_, reportData, report = battleReportGet(t, h, bob, battleID)
	assertClean("live report with pending choice", reportData, choice0.ChoicesBase64, choice0.SHA256)
	assertClean("event replay with pending choice", battleEventsBytes(t, h, bob), choice0.ChoicesBase64, choice0.SHA256)
	assertClean("team blobs in live report", reportData, team0.TeamBase64, team1.TeamBase64)

	// An error response must not echo the sealed input either.
	changedB64, changedHash := battleChoiceParts(battlePayload("synthetic-changed-sealed-choice-", 256))
	status, data = battleChoiceRaw(t, h, alice, battleID, "0", "diag-batch-0", changedB64, changedHash)
	expectStatus(t, "changed pending choice", status, http.StatusConflict, data)
	assertErrorCode(t, "changed pending choice", data, status, "submission_conflict")
	assertClean("changed choice error body", data, changedB64, changedHash, choice0.ChoicesBase64, choice0.SHA256)

	// Completing the batch releases exactly once; exact retries
	// afterwards stay inert.
	status, data = battleChoiceRaw(t, h, bob, battleID, "0", "diag-batch-0", choice1.ChoicesBase64, choice1.SHA256)
	expectStatus(t, "bob completes batch", status, http.StatusOK, data)
	if count := countBattleEvents(battleEvents(t, h, alice), "battle_choices", battleID); count != 1 {
		t.Fatalf("release events = %d, want exactly 1", count)
	}
	status, data = battleChoiceRaw(t, h, alice, battleID, "0", "diag-batch-0", choice0.ChoicesBase64, choice0.SHA256)
	expectStatus(t, "exact choice retry after release", status, http.StatusOK, data)
	if count := countBattleEvents(battleEvents(t, h, alice), "battle_choices", battleID); count != 1 {
		t.Fatalf("release events after retry = %d, want exactly 1", count)
	}

	// Boundary 1: Alice seals a choice, then Bob aborts. The
	// pending choice is discarded everywhere; the released
	// boundary-0 history remains in the report.
	mustBattleBoundaries(t, h, players, battleID, "1", battleStateHash("diag-1"), "9", battleDecisionNext("diag-batch-1", []int{0, 1}))
	pendingB64, pendingHash := battleChoiceParts(battlePayload("synthetic-pending-at-abort-secret-", 384))
	status, data = battleChoiceRaw(t, h, alice, battleID, "1", "diag-batch-1", pendingB64, pendingHash)
	expectStatus(t, "pending choice at boundary 1", status, http.StatusOK, data)

	abortBody, err := json.Marshal(map[string]string{"reason": "user_cancel"})
	if err != nil {
		t.Fatal(err)
	}
	status, data = battleDo(t, h, http.MethodPost, "/v1/battles/"+battleID+"/abort", abortBody, bob.acct.DeviceToken)
	expectStatus(t, "abort battle", status, http.StatusOK, data)
	view, snapshotData := mustBattleSnapshot(t, h, alice, battleID)
	assertBattleResult(t, view, "aborted", "user_cancel", nil)
	assertClean("snapshot after abort", snapshotData, pendingB64, pendingHash)
	assertClean("events after abort", battleEventsBytes(t, h, alice), pendingB64, pendingHash)

	status, reportData, report = battleReportGet(t, h, bob, battleID)
	expectStatus(t, "terminal report after abort", status, http.StatusOK, reportData)
	assertClean("terminal report after abort", reportData, pendingB64, pendingHash)
	assertClean("team blobs in terminal report", reportData, team0.TeamBase64, team1.TeamBase64)
	if report.Result == nil || report.Result.Reason != "user_cancel" {
		t.Fatalf("terminal report result = %+v", report.Result)
	}
	// Released history is retained; the pending input is not.
	foundReleased := false
	for _, entry := range report.ReleasedChoices {
		text := fmt.Sprintf("%v", entry)
		if strings.Contains(text, choice0.ChoicesBase64) || strings.Contains(text, choice1.ChoicesBase64) {
			foundReleased = true
		}
	}
	if !foundReleased {
		// Byte-level fallback: released choices are report data,
		// so their encodings appear somewhere in the projection.
		foundReleased = strings.Contains(string(reportData), choice0.ChoicesBase64) && strings.Contains(string(reportData), choice1.ChoicesBase64)
	}
	if !foundReleased {
		t.Fatalf("terminal report lost released boundary-0 choices: %s", reportData)
	}
}

// Sustained fat batches evict the oldest released history by
// bytes: the report stays within its bound, flags the truncation
// explicitly, and still carries the newest releases.
func TestBattleReportBoundedHistoryTruncation(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := newOnlinePlayer(t, h, "Alice", "trunc-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "Bob", "trunc-bob-phone", "Bobby")
	mustJoinPresence(t, h, alice, "union_room", defaultBattleAdvertisement())
	mustJoinPresence(t, h, bob, "union_room", defaultBattleAdvertisement())
	frozen := startFrozenPair(t, h, alice, bob, "union_room", "battle", "single", "private")
	players := []*onlinePlayer{alice, bob}

	battleID := uuidpkg.New().String()
	mustBattleCreate(t, h, alice, frozen, battleID)
	mustBattleSetup(t, h, alice, battleID, 0)
	mustBattleSetup(t, h, bob, battleID, 1)

	var firstCycleB64, lastCycleB64 []string
	for cycle := 0; cycle < 8; cycle++ {
		boundary := strconv.Itoa(cycle)
		batch := fmt.Sprintf("trunc-batch-%d", cycle)
		mustBattleBoundaries(t, h, players, battleID, boundary, battleStateHash("trunc-"+boundary), boundary, battleDecisionNext(batch, []int{0, 1}))
		var cycleB64 []string
		for seat, p := range players {
			payload := battlePayload(fmt.Sprintf("synthetic-trunc-cycle%d-seat%d-", cycle, seat), 8<<10)
			b64, _ := battleChoiceParts(payload)
			cycleB64 = append(cycleB64, b64)
			mustBattleChoice(t, h, p, battleID, boundary, batch, payload)
		}
		if cycle == 0 {
			firstCycleB64 = cycleB64
		}
		if cycle == 7 {
			lastCycleB64 = cycleB64
		}
	}
	mustBattleBoundaries(t, h, players, battleID, "8", battleStateHash("trunc-8"), "8", battleEndedNext(nil, "draw"))

	status, data, report := battleReportGet(t, h, alice, battleID)
	expectStatus(t, "fetch truncated-history report", status, http.StatusOK, data)
	if len(data) > 256<<10 {
		t.Fatalf("report = %d bytes, want within 256 KiB", len(data))
	}
	if !report.Truncation.ReleasedChoices {
		t.Fatalf("report truncation = %+v, want released_choices flagged after byte eviction (report %d bytes)", report.Truncation, len(data))
	}
	for _, b64 := range lastCycleB64 {
		if !strings.Contains(string(data), b64) {
			t.Fatalf("newest released choice missing from truncated report")
		}
	}
	for _, b64 := range firstCycleB64 {
		if strings.Contains(string(data), b64) {
			t.Fatalf("evicted oldest released choice still present in report")
		}
	}
	if report.Mismatch != nil {
		t.Fatalf("clean battle report mismatch = %+v, want null", report.Mismatch)
	}
	if report.RNG == nil {
		t.Fatalf("report rng = nil, want released seed metadata")
	}
	assertSeedIsUint32(t, report.RNG.Seed)
}
