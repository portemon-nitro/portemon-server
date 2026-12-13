package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"net/http"
	"strconv"
	"testing"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Characterization tests for the unified transfer-history read:
// byte-capped paging and fail-closed handling of corrupt merged
// sequences. These pin the behavior the ordered-union rewrite of
// listGTSTransfers must preserve exactly.

func seedHistoryPlaythrough(t *testing.T, h *svcHandle, owner accountResponse) string {
	t.Helper()
	playthroughID := uuidpkg.New().String()
	mustPutSave(t, h, owner, playthroughID, randomKey(t), saveBody(t, "0", "0", []byte("history-seed")))
	return playthroughID
}

func seedGTSOperation(t *testing.T, h *svcHandle, accountID, playthroughID string, seq int64, decision []byte) {
	t.Helper()
	zeros := make([]byte, 32)
	// Canonical decisions carry their real digest; synthetic
	// corrupt-sequence fixtures keep the zero digest and fail
	// the sequence proof before any decision is read.
	var wire gtsOutcomeWire
	if err := json.Unmarshal(decision, &wire, json.RejectUnknownMembers(true)); err == nil {
		if _, digestHex, encErr := encodeGTSOutcome(wire); encErr == nil {
			if decoded, decErr := hex.DecodeString(digestHex); decErr == nil {
				zeros = decoded
			}
		}
	}
	if _, err := h.db.ExecContext(context.Background(),
		`INSERT INTO gts_operations (id, account_id, playthrough_id, creation_epoch, kind, listing_id,
			request_sha256, state, expected_seq, resulting_seq, decision, decision_sha256, created_at)
		 VALUES (?, ?, ?, ?, 'deposit', NULL, ?, 'committed', ?, ?, ?, ?, 0)`,
		uuidpkg.New().String(), accountID, playthroughID, h.epoch, zeros, seq-1, seq, decision, zeros); err != nil {
		t.Fatalf("seed gts operation seq %d: %v", seq, err)
	}
}

func seedDirectParticipant(t *testing.T, h *svcHandle, owner accountResponse, playthroughID string, seq int64) {
	t.Helper()
	ctx := context.Background()
	tradeID := uuidpkg.New().String()
	zeros := make([]byte, 32)
	if _, err := h.db.ExecContext(ctx,
		`INSERT INTO trades (id, service_id, creation_epoch, session_id, contract_id, contract_json, revision, state, created_at, expires_at)
		 VALUES (?, 'svc', ?, 'sess', 'contract', X'7b7d', 0, 'committed', 0, 0)`,
		tradeID, h.epoch); err != nil {
		t.Fatalf("seed trade: %v", err)
	}
	if _, err := h.db.ExecContext(ctx,
		`INSERT INTO trade_participants (trade_id, seat, account_id, device_id, playthrough_id, participant_id,
			party_revision, local_save_sha256, expected_trade_seq, resulting_trade_seq)
		 VALUES (?, 0, ?, ?, ?, 'participant', 1, ?, 0, ?)`,
		tradeID, owner.AccountID, owner.DeviceID, playthroughID, zeros, seq); err != nil {
		t.Fatalf("seed direct participant seq %d: %v", seq, err)
	}
}

func setHistoryHead(t *testing.T, h *svcHandle, accountID, playthroughID string, head int64) {
	t.Helper()
	if _, err := h.db.ExecContext(context.Background(),
		"UPDATE playthroughs SET trade_seq = ? WHERE account_id = ? AND playthrough_id = ?",
		head, accountID, playthroughID); err != nil {
		t.Fatal(err)
	}
}

// The encoded page never exceeds the outcome body cap: entries
// that do not fit are left for the next page via next_after, and
// paging resumes contiguously.
func TestGTSHistoryPageRespectsResponseByteCap(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	owner := mustCreateAccount(t, h, "HistCap", "hist-cap-phone")
	playthroughID := seedHistoryPlaythrough(t, h, owner)

	// Canonical decisions at the largest encodable shape (two
	// maximum-size records): each is ~44 KiB, so several fit
	// under the 256 KiB page cap but not all eight. The exact
	// split point is an encoding-size detail; the invariant is
	// that the cap splits the page and the cursor resumes it.
	raw := bytes.Repeat([]byte("h"), 16384)
	mon := &gtsMonWire{
		MonSchema: tradeRecordSchema,
		MonBase64: base64.StdEncoding.EncodeToString(raw),
		SHA256:    sha256Hex(raw),
		Preview: gtsPreviewWire{
			Species: qualifiedRef{Namespace: "gen4", ID: "25"}, Form: qualifiedRef{Namespace: "gen4", ID: "0"}, Level: 10, Gender: "male",
			Nickname: "Hist", OTName: "Hist", HeldItem: qualifiedRef{Namespace: "gen4", ID: "0"},
		},
		RequiredCapabilities: []string{},
	}
	bigDecision := func(seq int64) []byte {
		expected := strconv.FormatInt(seq-1, 10)
		resulting := strconv.FormatInt(seq, 10)
		body, _, err := encodeGTSOutcome(gtsOutcomeWire{
			OperationID: uuidpkg.New().String(), Kind: "gts_deposit", State: "committed",
			PlaythroughID: playthroughID, ServiceID: h.serviceID, CreationEpoch: h.epoch,
			ExpectedTradeSeq: &expected, ResultingTradeSeq: &resulting,
			Outgoing: mon, Incoming: mon,
		})
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	const total = 8
	for seq := int64(1); seq <= total; seq++ {
		seedGTSOperation(t, h, owner.AccountID, playthroughID, seq, bigDecision(seq))
	}
	setHistoryHead(t, h, owner.AccountID, playthroughID, total)

	status, data, page := gtsTransfers(t, h, owner.DeviceToken, playthroughID, "?limit=50")
	expectStatus(t, "capped first page", status, http.StatusOK, data)
	if len(data) > maxOutcomeBodyLimit {
		t.Fatalf("capped page body = %d bytes, over the %d cap", len(data), maxOutcomeBodyLimit)
	}
	firstPage := len(page.Entries)
	if firstPage == 0 || firstPage >= total {
		t.Fatalf("capped page entries = %d, want a strict split of %d (body %d bytes)", firstPage, total, len(data))
	}
	for i, entry := range page.Entries {
		if entry.ResultingTradeSeq != strconv.Itoa(i+1) {
			t.Fatalf("capped page entry %d seq = %q, want %d", i, entry.ResultingTradeSeq, i+1)
		}
	}
	if page.NextAfter == nil || *page.NextAfter != strconv.Itoa(firstPage) {
		t.Fatalf("capped page next_after = %v, want %q", page.NextAfter, strconv.Itoa(firstPage))
	}

	status, data, page = gtsTransfers(t, h, owner.DeviceToken, playthroughID, "?after="+strconv.Itoa(firstPage)+"&limit=50")
	expectStatus(t, "page after cap", status, http.StatusOK, data)
	if len(page.Entries) != total-firstPage {
		t.Fatalf("after-cap page entries = %d, want the remaining %d (body %d bytes)", len(page.Entries), total-firstPage, len(data))
	}
	if len(data) > maxOutcomeBodyLimit {
		t.Fatalf("after-cap page body = %d bytes, over the %d cap", len(data), maxOutcomeBodyLimit)
	}
	for i, entry := range page.Entries {
		if entry.ResultingTradeSeq != strconv.Itoa(firstPage+i+1) {
			t.Fatalf("after-cap entry %d seq = %q, want %d", i, entry.ResultingTradeSeq, firstPage+i+1)
		}
	}
	if page.NextAfter != nil {
		t.Fatalf("final page next_after = %q, want null", *page.NextAfter)
	}

	status, data, page = gtsTransfers(t, h, owner.DeviceToken, playthroughID, "?after=8&limit=50")
	expectStatus(t, "page past head", status, http.StatusOK, data)
	if len(page.Entries) != 0 || page.CurrentTradeSeq != "8" || page.NextAfter != nil {
		t.Fatalf("past-head page = %+v seq=%q next=%v, want empty at head 8", page.Entries, page.CurrentTradeSeq, page.NextAfter)
	}
}

// A merged history that is not exactly 1..current_seq fails
// closed with unavailable: a gap, an entry beyond the head, or a
// cross-domain duplicate can never yield a silently shortened or
// skewed history.
func TestGTSHistoryCorruptionFailsClosed(t *testing.T) {
	smallDecision := []byte(`{"label":"small"}`)
	cases := []struct {
		name   string
		head   int64
		seed   func(t *testing.T, h *svcHandle, owner accountResponse, playthroughID string)
		headAt int64
	}{
		{
			name: "gap",
			seed: func(t *testing.T, h *svcHandle, owner accountResponse, pt string) {
				seedGTSOperation(t, h, owner.AccountID, pt, 1, smallDecision)
				seedGTSOperation(t, h, owner.AccountID, pt, 3, smallDecision)
			},
			headAt: 2,
		},
		{
			name: "entry beyond head",
			seed: func(t *testing.T, h *svcHandle, owner accountResponse, pt string) {
				seedGTSOperation(t, h, owner.AccountID, pt, 1, smallDecision)
				seedGTSOperation(t, h, owner.AccountID, pt, 2, smallDecision)
			},
			headAt: 1,
		},
		{
			name: "missing entry",
			seed: func(t *testing.T, h *svcHandle, owner accountResponse, pt string) {
				seedGTSOperation(t, h, owner.AccountID, pt, 1, smallDecision)
			},
			headAt: 2,
		},
		{
			name: "duplicate across domains compensates count",
			seed: func(t *testing.T, h *svcHandle, owner accountResponse, pt string) {
				seedGTSOperation(t, h, owner.AccountID, pt, 1, smallDecision)
				seedDirectParticipant(t, h, owner, pt, 1)
				seedDirectParticipant(t, h, owner, pt, 1)
			},
			headAt: 3,
		},
		{
			name: "duplicate within direct branch",
			seed: func(t *testing.T, h *svcHandle, owner accountResponse, pt string) {
				seedDirectParticipant(t, h, owner, pt, 1)
				seedDirectParticipant(t, h, owner, pt, 1)
				seedGTSOperation(t, h, owner.AccountID, pt, 2, smallDecision)
			},
			headAt: 3,
		},
	}
	// One boot serves every case: each seeds its own playthrough,
	// so the corrupt rows stay isolated per subtest.
	h := startSvc(t, t.TempDir(), nil)
	owner := mustCreateAccount(t, h, "HistCorrupt", "hist-corrupt-phone")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			playthroughID := seedHistoryPlaythrough(t, h, owner)
			tc.seed(t, h, owner, playthroughID)
			setHistoryHead(t, h, owner.AccountID, playthroughID, tc.headAt)
			status, data, _ := gtsTransfers(t, h, owner.DeviceToken, playthroughID, "?limit=50")
			if status != http.StatusServiceUnavailable {
				t.Fatalf("corrupt history (%s) = %d (%s), want 503 fail-closed", tc.name, status, data)
			}
			if code := errorBodyOf(t, data).Code; code != "unavailable" {
				t.Fatalf("corrupt history (%s) code = %q, want unavailable", tc.name, code)
			}
		})
	}
}
