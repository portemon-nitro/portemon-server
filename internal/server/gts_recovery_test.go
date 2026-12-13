package server

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/portemon-nitro/portemon-server/internal/store"
	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Recovery, cancellation, quota, and moderation scenarios for
// asynchronous exchanges, exercised through snapshots, restores,
// and the offline operator ban over real database files.

func gtsRecoverAccount(t *testing.T, h *svcHandle, acct accountResponse, deviceName string) accountResponse {
	t.Helper()
	body, err := json.Marshal(map[string]string{
		"account_id": acct.AccountID, "recovery_key": acct.RecoveryKey, "device_name": deviceName,
	})
	if err != nil {
		t.Fatal(err)
	}
	status, _, data := h.do(t, http.MethodPost, "/v1/accounts/recover", body, nil)
	expectStatus(t, "recover account", status, http.StatusOK, data)
	var recovered accountResponse
	decodeInto(t, data, &recovered)
	if recovered.AccountID != acct.AccountID {
		t.Fatalf("recovered account_id = %q, want %q", recovered.AccountID, acct.AccountID)
	}
	return recovered
}

func gtsCancelBody(t *testing.T, epoch, playthroughID string, original []byte) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]string{
		"creation_epoch":          epoch,
		"playthrough_id":          playthroughID,
		"request_sha256":          sha256Hex(original),
		"original_request_base64": base64.StdEncoding.EncodeToString(original),
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestGTSRecoveryRestartRestoreAndFence(t *testing.T) {
	offered := gtsTestMon{label: "recovery-offered", species: 25, level: 10, gender: "male"}
	stored := gtsTestMon{label: "recovery-buyer-mon", species: 133, level: 20, gender: "female"}
	wanted := gtsWanted(133, "any", 5, 50)

	// Ordinary restart keeps the listing, the outcome, and the
	// head; a lost response is recovered by identity read and by
	// exact replay, never by re-execution.
	{
		h := startSvc(t, t.TempDir(), nil)
		seller := mustCreateAccount(t, h, "RecSeller", "rec-seller-phone")
		sellerPT := uuidpkg.New().String()
		listingID := uuidpkg.New().String()
		depositOp := uuidpkg.New().String()
		gtsPreflightPlaythrough(t, h, seller.DeviceToken, sellerPT)
		body := gtsDepositBody(t, h, sellerPT, listingID, depositOp, "0", "RecSeller", offered, wanted)
		status, data := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", body, depositOp)
		expectStatus(t, "deposit before restart", status, http.StatusCreated, data)
		firstOutcome := data

		h = h.restartSvc(t)
		opStatus, opData := gtsGetOperation(t, h, seller.DeviceToken, depositOp)
		expectStatus(t, "outcome read after restart", opStatus, http.StatusOK, opData)
		if giftCanonical(t, opData) != giftCanonical(t, firstOutcome) {
			t.Errorf("outcome after restart differs from the committed decision")
		}
		status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", body, depositOp)
		expectStatus(t, "exact deposit replay after restart", status, http.StatusOK, data)
		if giftCanonical(t, data) != giftCanonical(t, firstOutcome) {
			t.Errorf("deposit replay after restart differs from the committed decision")
		}
		if head := gtsHeadSeq(t, h, seller.AccountID, sellerPT); head != 1 {
			t.Fatalf("seller head after restart replay = %d, want 1", head)
		}
		h.stop()
	}

	// Restore to a snapshot taken before the deposit: the lost
	// operation is unknown, never refundable, and neither the
	// fence nor the original request may recreate it.
	{
		h := startSvc(t, t.TempDir(), nil)
		seller := mustCreateAccount(t, h, "LostSeller", "lost-seller-phone")
		buyer := mustCreateAccount(t, h, "LostBuyer", "lost-buyer-phone")
		sellerPT := uuidpkg.New().String()
		buyerPT := uuidpkg.New().String()
		snapDir := filepath.Join(t.TempDir(), "snap")
		snapshotSvc(t, h, snapDir)
		oldEpoch := h.epoch

		listingID := uuidpkg.New().String()
		depositOp := uuidpkg.New().String()
		gtsPreflightPlaythrough(t, h, seller.DeviceToken, sellerPT)
		depositBody := gtsDepositBody(t, h, sellerPT, listingID, depositOp, "0", "LostSeller", offered, wanted)
		status, data := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", depositBody, depositOp)
		expectStatus(t, "deposit after snapshot", status, http.StatusCreated, data)
		exchangeOp := uuidpkg.New().String()
		gtsPreflightPlaythrough(t, h, buyer.DeviceToken, buyerPT)
		exchangeBody := gtsExchangeBody(t, h, buyerPT, exchangeOp, "0", stored, offered)
		status, data = gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/listings/"+listingID+"/exchange", exchangeBody, exchangeOp)
		expectStatus(t, "exchange after snapshot", status, http.StatusCreated, data)

		_, restored := restoreSvc(t, h, snapDir)
		h = restored
		if h.epoch == oldEpoch {
			t.Fatal("restore kept the snapshot epoch")
		}
		seller2 := gtsRecoverAccount(t, h, seller, "lost-seller-renewed")
		buyer2 := gtsRecoverAccount(t, h, buyer, "lost-buyer-renewed")
		_ = buyer2

		opStatus, opData := gtsGetOperation(t, h, seller2.DeviceToken, depositOp)
		if opStatus == http.StatusOK {
			t.Fatalf("lost deposit outcome readable after restore: %s", opData)
		}
		if opStatus != http.StatusNotFound && opStatus != http.StatusConflict {
			t.Fatalf("lost deposit outcome status = %d, want 404 or 409 (body: %s)", opStatus, opData)
		}
		if opStatus == http.StatusConflict && errorBodyOf(t, opData).Code != "gts_unknown" {
			t.Errorf("lost deposit outcome code = %q, want gts_unknown", errorBodyOf(t, opData).Code)
		}
		// The fence against a stale, missing operation refuses
		// instead of inventing an abort.
		cancelBody := gtsCancelBody(t, oldEpoch, sellerPT, depositBody)
		cancelStatus, cancelData := gtsDoOp(t, h, seller2.DeviceToken, "/v1/gts/operations/"+depositOp+"/cancel", cancelBody, depositOp)
		if cancelStatus != http.StatusConflict || errorBodyOf(t, cancelData).Code != "gts_unknown" {
			t.Fatalf("stale fence after restore = %d (%s), want 409 gts_unknown", cancelStatus, cancelData)
		}
		// The late original request cannot commit either, and
		// the playthrough head stays where the snapshot left it.
		replayStatus, replayData := gtsDoOp(t, h, seller2.DeviceToken, "/v1/gts/listings", depositBody, depositOp)
		if replayStatus != http.StatusConflict {
			t.Fatalf("stale deposit replay after restore = %d (%s), want 409", replayStatus, replayData)
		}
		if head := gtsHeadSeq(t, h, seller2.AccountID, sellerPT); head != 0 {
			t.Fatalf("seller head after stale replay = %d, want 0", head)
		}
		if _, found := gtsOwnListing(t, h, seller2.DeviceToken, sellerPT); found {
			t.Fatalf("restored playthrough unexpectedly lists the lost deposit")
		}
		// New work under the restored epoch proceeds normally.
		freshOp := uuidpkg.New().String()
		gtsPreflightPlaythrough(t, h, seller2.DeviceToken, sellerPT)
		freshBody := gtsDepositBody(t, h, sellerPT, uuidpkg.New().String(), freshOp, "0", "LostSeller", offered, wanted)
		status, data = gtsDoOp(t, h, seller2.DeviceToken, "/v1/gts/listings", freshBody, freshOp)
		expectStatus(t, "fresh deposit under restored epoch", status, http.StatusCreated, data)
		h.stop()
	}

	// Restore to a snapshot taken after fulfilment: committed
	// decisions stay readable, but the nonterminal listing is
	// indeterminate and every new mutation for its playthrough
	// is blocked rather than settled automatically.
	{
		h := startSvc(t, t.TempDir(), nil)
		seller := mustCreateAccount(t, h, "IndSeller", "ind-seller-phone")
		buyer := mustCreateAccount(t, h, "IndBuyer", "ind-buyer-phone")
		sellerPT := uuidpkg.New().String()
		buyerPT := uuidpkg.New().String()
		listingID := uuidpkg.New().String()
		depositOp := uuidpkg.New().String()
		gtsPreflightPlaythrough(t, h, seller.DeviceToken, sellerPT)
		depositBody := gtsDepositBody(t, h, sellerPT, listingID, depositOp, "0", "IndSeller", offered, wanted)
		status, data := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", depositBody, depositOp)
		expectStatus(t, "deposit before snapshot", status, http.StatusCreated, data)
		exchangeOp := uuidpkg.New().String()
		gtsPreflightPlaythrough(t, h, buyer.DeviceToken, buyerPT)
		exchangeBody := gtsExchangeBody(t, h, buyerPT, exchangeOp, "0", stored, offered)
		status, data = gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/listings/"+listingID+"/exchange", exchangeBody, exchangeOp)
		expectStatus(t, "exchange before snapshot", status, http.StatusCreated, data)
		snapDir := filepath.Join(t.TempDir(), "snap")
		snapshotSvc(t, h, snapDir)
		oldEpoch := h.epoch

		_, restored := restoreSvc(t, h, snapDir)
		h = restored
		seller2 := gtsRecoverAccount(t, h, seller, "ind-seller-renewed")
		buyer2 := gtsRecoverAccount(t, h, buyer, "ind-buyer-renewed")

		own, found := gtsOwnListing(t, h, seller2.DeviceToken, sellerPT)
		if !found {
			t.Fatal("restored fulfilled listing is not visible to its owner as indeterminate")
		}
		if got := gtsShallowStr(own, "state"); got != "indeterminate" {
			t.Fatalf("restored listing state = %q, want indeterminate (listing: %v)", got, own)
		}
		if got := gtsShallowStr(own, "listing_id", "id"); got != listingID {
			t.Errorf("indeterminate listing_id = %q, want %q", got, listingID)
		}
		if got := gtsShallowStr(own, "creation_epoch"); got != oldEpoch {
			t.Errorf("indeterminate creation_epoch = %q, want the snapshot epoch %q", got, oldEpoch)
		}
		// Public view hides the quarantined listing entirely.
		_, _, listings := gtsSearchListings(t, h, buyer2.DeviceToken, "species=gen4:25&capabilities=")
		if gtsFindListing(listings, listingID) != nil {
			t.Errorf("indeterminate listing appears in public search")
		}
		if st, _, _ := onlineDo(t, h, http.MethodGet, "/v1/gts/listings/"+listingID, nil, readHeaders(buyer2.DeviceToken)); st != http.StatusNotFound {
			t.Errorf("public detail of indeterminate listing = %d, want 404", st)
		}
		// Committed decisions from the lost epoch remain known:
		// both parties can still read their exact outcomes.
		exchangeStatus, exchangeData := gtsGetOperation(t, h, buyer2.DeviceToken, exchangeOp)
		expectStatus(t, "read retained exchange outcome", exchangeStatus, http.StatusOK, exchangeData)
		gtsAssertMon(t, "retained exchange incoming", gtsOutcomeOf(t, exchangeData), "incoming", offered)
		depositStatus, depositData := gtsGetOperation(t, h, seller2.DeviceToken, depositOp)
		expectStatus(t, "read retained deposit outcome", depositStatus, http.StatusOK, depositData)
		gtsAssertMon(t, "retained deposit outgoing", gtsOutcomeOf(t, depositData), "outgoing", offered)
		// Unified history keeps the committed entries; the claim
		// entry does not exist because no claim ever committed.
		st, d, sellerHistory := gtsTransfers(t, h, seller2.DeviceToken, sellerPT, "?limit=50")
		expectStatus(t, "seller history after restore", st, http.StatusOK, d)
		if len(sellerHistory.Entries) != 1 || sellerHistory.Entries[0].Kind != "gts_deposit" {
			t.Fatalf("seller history after restore = %+v, want only the committed deposit", sellerHistory)
		}
		// A fence matching the retained exchange returns that
		// exact decision instead of inventing an abort.
		exchangeCancel := gtsCancelBody(t, oldEpoch, buyerPT, exchangeBody)
		cancelStatus, cancelData := gtsDoOp(t, h, buyer2.DeviceToken, "/v1/gts/operations/"+exchangeOp+"/cancel", exchangeCancel, exchangeOp)
		expectStatus(t, "fence against retained exchange", cancelStatus, http.StatusOK, cancelData)
		gtsAssertMon(t, "fence exchange incoming", gtsOutcomeOf(t, cancelData), "incoming", offered)
		// Exact exchange replay never re-executes across epochs:
		// it either returns the recorded decision or refuses,
		// and the buyer head stays at the committed value.
		replayStatus, replayData := gtsDoOp(t, h, buyer2.DeviceToken, "/v1/gts/listings/"+listingID+"/exchange", exchangeBody, exchangeOp)
		if replayStatus == http.StatusOK {
			gtsAssertMon(t, "cross-epoch exchange replay incoming", gtsOutcomeOf(t, replayData), "incoming", offered)
		} else if replayStatus != http.StatusConflict {
			t.Fatalf("cross-epoch exchange replay = %d (%s), want 200 with the recorded decision or 409", replayStatus, replayData)
		}
		if head := gtsHeadSeq(t, h, buyer2.AccountID, buyerPT); head != 1 {
			t.Fatalf("buyer head after cross-epoch replay = %d, want 1", head)
		}
		// The preflight itself refuses the quarantined identity
		// (Bearer + epoch only, no key): registration cannot
		// launder an indeterminate playthrough into admission.
		status, _, data = onlineDo(t, h, http.MethodPost, "/v1/playthroughs/"+sellerPT+"/online-state", []byte(`{}`), authHeaders(seller2.DeviceToken, h.epoch))
		if status != http.StatusConflict || errorBodyOf(t, data).Code != "gts_indeterminate" {
			t.Fatalf("preflight on indeterminate playthrough = %d (%s), want 409 gts_indeterminate", status, data)
		}
		// New mutations for the quarantined playthrough are
		// blocked: claim, fresh deposit, and save upload alike.
		claimOp := uuidpkg.New().String()
		claimBody := gtsSimpleBody(t, h, sellerPT, claimOp, "1")
		if st, d := gtsDoOp(t, h, seller2.DeviceToken, "/v1/gts/listings/"+listingID+"/claim", claimBody, claimOp); st != http.StatusConflict || errorBodyOf(t, d).Code != "gts_indeterminate" {
			t.Errorf("claim of indeterminate listing = %d (%s), want 409 gts_indeterminate", st, d)
		}
		freshOp := uuidpkg.New().String()
		freshBody := gtsDepositBody(t, h, sellerPT, uuidpkg.New().String(), freshOp, "1", "IndSeller", offered, wanted)
		if st, d := gtsDoOp(t, h, seller2.DeviceToken, "/v1/gts/listings", freshBody, freshOp); st != http.StatusConflict || (errorBodyOf(t, d).Code != "gts_indeterminate" && errorBodyOf(t, d).Code != "gts_deposit_exists") {
			t.Errorf("fresh deposit on indeterminate playthrough = %d (%s), want 409 gts_indeterminate or gts_deposit_exists", st, d)
		}
		saveStatus, _, saveData := putSaveDo(t, h, seller2.DeviceToken, sellerPT, uuidpkg.New().String(),
			saveBody(t, "0", "1", []byte("indeterminate-save")), nil)
		if saveStatus != http.StatusConflict {
			t.Errorf("save upload on indeterminate playthrough = %d (%s), want 409", saveStatus, saveData)
		}
		if head := gtsHeadSeq(t, h, seller2.AccountID, sellerPT); head != 1 {
			t.Fatalf("seller head after blocked mutations = %d, want 1", head)
		}
		h.stop()
	}

	// A current-epoch fence wins over a late original request:
	// the deposit never commits, a fresh operation still can.
	{
		h := startSvc(t, t.TempDir(), nil)
		seller := mustCreateAccount(t, h, "FenceSeller", "fence-seller-phone")
		sellerPT := uuidpkg.New().String()
		listingID := uuidpkg.New().String()
		depositOp := uuidpkg.New().String()
		gtsPreflightPlaythrough(t, h, seller.DeviceToken, sellerPT)
		depositBody := gtsDepositBody(t, h, sellerPT, listingID, depositOp, "0", "FenceSeller", offered, wanted)
		cancelBody := gtsCancelBody(t, h.epoch, sellerPT, depositBody)
		cancelStatus, cancelData := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/operations/"+depositOp+"/cancel", cancelBody, depositOp)
		expectStatus(t, "fence before the original request", cancelStatus, http.StatusOK, cancelData)
		fenceOutcome := gtsOutcomeOf(t, cancelData)
		if got := gtsShallowStr(fenceOutcome, "state"); got != "aborted" && got != "abort" {
			t.Fatalf("fence outcome state = %q, want aborted (outcome: %v)", got, fenceOutcome)
		}
		if head := gtsHeadSeq(t, h, seller.AccountID, sellerPT); head != 0 {
			t.Fatalf("seller head after fence = %d, want 0", head)
		}
		lateStatus, lateData := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", depositBody, depositOp)
		if lateStatus == http.StatusCreated {
			t.Fatalf("late original request committed after the fence: %s", lateData)
		}
		if lateStatus == http.StatusOK {
			lateOutcome := gtsOutcomeOf(t, lateData)
			if got := gtsShallowStr(lateOutcome, "state"); got != "aborted" && got != "abort" {
				t.Errorf("late request outcome state = %q, want the recorded abort", got)
			}
		} else if lateStatus != http.StatusConflict {
			t.Fatalf("late original request = %d (%s), want 200 with the abort or 409", lateStatus, lateData)
		}
		if head := gtsHeadSeq(t, h, seller.AccountID, sellerPT); head != 0 {
			t.Fatalf("seller head after late request = %d, want 0", head)
		}
		_, _, listings := gtsSearchListings(t, h, seller.DeviceToken, "species=gen4:25&capabilities=")
		if gtsFindListing(listings, listingID) != nil {
			t.Errorf("fenced listing appears in public search")
		}
		// A fence whose hash does not match a committed
		// operation cannot rewrite that decision.
		otherOp := uuidpkg.New().String()
		// The fence bumped the playthrough attempt generation,
		// so a fresh attempt journals at generation 1.
		otherBody := gtsWithAttemptGeneration(t, gtsDepositBody(t, h, sellerPT, uuidpkg.New().String(), otherOp, "0", "FenceSeller", offered, wanted), "1")
		status, data := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", otherBody, otherOp)
		expectStatus(t, "fresh deposit after fence", status, http.StatusCreated, data)
		// The envelope names a different operation than the
		// path, so the cancel is refused before any decision
		// lookup: the committed decision stands verbatim.
		wrongCancel := gtsCancelBody(t, h.epoch, sellerPT, depositBody)
		if st, d := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/operations/"+otherOp+"/cancel", wrongCancel, otherOp); st != http.StatusBadRequest {
			t.Errorf("fence with a mismatched envelope against a committed operation = %d (%s), want 400", st, d)
		}
		h.stop()
	}

	// Fence and original request race: exactly one durable
	// decision emerges, whichever message lands first.
	{
		h := startSvc(t, t.TempDir(), nil)
		seller := mustCreateAccount(t, h, "RaceFenceSeller", "race-fence-phone")
		sellerPT := uuidpkg.New().String()
		listingID := uuidpkg.New().String()
		depositOp := uuidpkg.New().String()
		gtsPreflightPlaythrough(t, h, seller.DeviceToken, sellerPT)
		depositBody := gtsDepositBody(t, h, sellerPT, listingID, depositOp, "0", "RaceFenceSeller", offered, wanted)
		cancelBody := gtsCancelBody(t, h.epoch, sellerPT, depositBody)

		type outcome struct {
			which  string
			status int
			data   []byte
		}
		results := make(chan outcome, 2)
		start := make(chan struct{})
		var wg sync.WaitGroup
		launch := func(which, path string, body []byte) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				st, d := gtsDoOpRaw(h, seller.DeviceToken, path, body, depositOp)
				results <- outcome{which: which, status: st, data: d}
			}()
		}
		launch("deposit", "/v1/gts/listings", depositBody)
		launch("cancel", "/v1/gts/operations/"+depositOp+"/cancel", cancelBody)
		close(start)
		wg.Wait()
		close(results)
		got := map[string]outcome{}
		for result := range results {
			got[result.which] = result
		}
		if len(got) != 2 {
			t.Fatalf("race produced %d results, want 2", len(got))
		}
		if got["cancel"].status != http.StatusOK {
			t.Fatalf("racing fence status = %d (%s), want 200 either way", got["cancel"].status, got["cancel"].data)
		}
		head := gtsHeadSeq(t, h, seller.AccountID, sellerPT)
		_, _, listings := gtsSearchListings(t, h, seller.DeviceToken, "species=gen4:25&capabilities=")
		if got["deposit"].status == http.StatusCreated {
			if head != 1 {
				t.Fatalf("deposit won the race but seller head = %d, want 1", head)
			}
			if gtsFindListing(listings, listingID) == nil {
				t.Fatalf("deposit won the race but the listing is not public")
			}
			fenceOutcome := gtsOutcomeOf(t, got["cancel"].data)
			if gtsShallowStr(fenceOutcome, "resulting_trade_seq", "trade_seq") != "1" {
				t.Fatalf("fence lost the race but returned %+v, want the committed deposit", fenceOutcome)
			}
		} else {
			if head != 0 {
				t.Fatalf("fence won the race but seller head = %d, want 0", head)
			}
			if gtsFindListing(listings, listingID) != nil {
				t.Fatalf("fence won the race but the listing is public")
			}
			fenceOutcome := gtsOutcomeOf(t, got["cancel"].data)
			if got := gtsShallowStr(fenceOutcome, "state"); got != "aborted" && got != "abort" {
				t.Fatalf("fence won the race but outcome state = %q, want aborted", got)
			}
		}
		h.stop()
	}
}

func TestGTSQuotaAndModeration(t *testing.T) {
	offered := gtsTestMon{label: "quota-offered", species: 25, level: 10, gender: "male"}
	bought := gtsTestMon{label: "quota-buyer-mon", species: 133, level: 20, gender: "female"}
	wanted := gtsWanted(133, "any", 5, 50)

	// Logical budget: deposits charge the shared budget until
	// new admission is refused atomically, while the terminal
	// claim and withdrawal of pre-reserved listings still land.
	{
		dir := t.TempDir()
		cfg := testConfig(dir)
		cfg.StorageBudgetItems = 24
		h := startSvcCfg(t, dir, nil, cfg)
		seller := mustCreateAccount(t, h, "QuotaSeller", "quota-seller-phone")
		buyer := mustCreateAccount(t, h, "QuotaBuyer", "quota-buyer-phone")
		firstPT := uuidpkg.New().String()
		firstListing := uuidpkg.New().String()
		gtsMustDeposit(t, h, seller.DeviceToken, firstPT, firstListing, uuidpkg.New().String(), "0", "QuotaSeller", offered, wanted)
		buyerPT := uuidpkg.New().String()
		gtsPreflightPlaythrough(t, h, buyer.DeviceToken, buyerPT)
		exchangeOp := uuidpkg.New().String()
		exchangeBody := gtsExchangeBody(t, h, buyerPT, exchangeOp, "0", bought, offered)
		status, data := gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/listings/"+firstListing+"/exchange", exchangeBody, exchangeOp)
		expectStatus(t, "exchange before budget exhaustion", status, http.StatusCreated, data)
		secondPT := uuidpkg.New().String()
		secondListing := uuidpkg.New().String()
		gtsMustDeposit(t, h, seller.DeviceToken, secondPT, secondListing, uuidpkg.New().String(), "0", "QuotaSeller", offered, wanted)

		refusedPT := ""
		for attempt := 0; attempt < 80 && refusedPT == ""; attempt++ {
			pt := uuidpkg.New().String()
			op := uuidpkg.New().String()
			mon := gtsBigMon(attempt)
			gtsPreflightPlaythrough(t, h, seller.DeviceToken, pt)
			body := gtsDepositBodyWithMon(t, h, pt, uuidpkg.New().String(), op, "0", "QuotaSeller", mon, wanted)
			st, d := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", body, op)
			if st == http.StatusConflict && errorBodyOf(t, d).Code == "quota_exceeded" {
				refusedPT = pt
				break
			}
			expectStatus(t, "fill deposit within budget", st, http.StatusCreated, d)
		}
		if refusedPT == "" {
			t.Fatal("the shared budget never refused a new deposit")
		}
		if head := gtsHeadSeq(t, h, seller.AccountID, refusedPT); head != 0 {
			t.Fatalf("quota-refused deposit head = %d, want 0 (no partial listing)", head)
		}
		if _, found := gtsOwnListing(t, h, seller.DeviceToken, refusedPT); found {
			t.Fatalf("quota-refused deposit left an own listing behind")
		}
		// A fresh account's deposits are refused once the
		// exhausted aggregate (listings and operations count
		// one item per row toward both budgets) has no room
		// for another deposit's two items.
		fresh := mustCreateAccount(t, h, "QuotaFresh", "quota-fresh-phone")
		freshRefused := false
		for attempt := 0; attempt < 4 && !freshRefused; attempt++ {
			freshOp := uuidpkg.New().String()
			freshPT := uuidpkg.New().String()
			gtsPreflightPlaythrough(t, h, fresh.DeviceToken, freshPT)
			freshBody := gtsDepositBodyWithMon(t, h, freshPT, uuidpkg.New().String(), freshOp, "0", "QuotaFresh", gtsBigMon(90+attempt), wanted)
			st, d := gtsDoOp(t, h, fresh.DeviceToken, "/v1/gts/listings", freshBody, freshOp)
			if st == http.StatusConflict && errorBodyOf(t, d).Code == "quota_exceeded" {
				freshRefused = true
				break
			}
			expectStatus(t, "fresh deposit within remaining budget", st, http.StatusCreated, d)
		}
		if !freshRefused {
			t.Fatal("fresh deposits against the exhausted aggregate were never refused")
		}
		// Terminal paths reserved at deposit time are not
		// discretionary: the fulfilled claim and the open
		// withdrawal both still commit under the exhausted
		// budget.
		claimOp := uuidpkg.New().String()
		claimBody := gtsSimpleBody(t, h, firstPT, claimOp, "1")
		status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings/"+firstListing+"/claim", claimBody, claimOp)
		expectStatus(t, "reserved claim under exhausted budget", status, http.StatusCreated, data)
		gtsAssertMon(t, "reserved claim incoming", gtsOutcomeOf(t, data), "incoming", bought)
		withdrawOp := uuidpkg.New().String()
		withdrawBody := gtsSimpleBody(t, h, secondPT, withdrawOp, "1")
		status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings/"+secondListing+"/withdraw", withdrawBody, withdrawOp)
		expectStatus(t, "reserved withdraw under exhausted budget", status, http.StatusCreated, data)
		gtsAssertMon(t, "reserved withdraw incoming", gtsOutcomeOf(t, data), "incoming", offered)
		h.stop()
	}

	// Physical reserve: with no free space, new deposits and
	// new exchanges are refused, while reserved terminal
	// transitions land.
	{
		h := startSvc(t, t.TempDir(), nil)
		seller := mustCreateAccount(t, h, "ReserveSeller", "reserve-seller-phone")
		buyer := mustCreateAccount(t, h, "ReserveBuyer", "reserve-buyer-phone")
		firstPT := uuidpkg.New().String()
		firstListing := uuidpkg.New().String()
		gtsMustDeposit(t, h, seller.DeviceToken, firstPT, firstListing, uuidpkg.New().String(), "0", "ReserveSeller", offered, wanted)
		buyerPT := uuidpkg.New().String()
		gtsPreflightPlaythrough(t, h, buyer.DeviceToken, buyerPT)
		exchangeBody := gtsExchangeBody(t, h, buyerPT, uuidpkg.New().String(), "0", bought, offered)
		exchangeOp := gtsShallowStr(giftDecodeObject(t, exchangeBody), "operation_id")
		status, data := gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/listings/"+firstListing+"/exchange", exchangeBody, exchangeOp)
		expectStatus(t, "exchange before reserve exhaustion", status, http.StatusCreated, data)
		secondPT := uuidpkg.New().String()
		secondListing := uuidpkg.New().String()
		gtsMustDeposit(t, h, seller.DeviceToken, secondPT, secondListing, uuidpkg.New().String(), "0", "ReserveSeller", offered, wanted)
		otherSeller := mustCreateAccount(t, h, "ReserveOther", "reserve-other-phone")
		otherPT := uuidpkg.New().String()
		otherListing := uuidpkg.New().String()
		gtsMustDeposit(t, h, otherSeller.DeviceToken, otherPT, otherListing, uuidpkg.New().String(), "0", "ReserveOther", offered, wanted)

		// Admit the later refusal targets before the reserve
		// drops, so their deposits/exchanges reach the
		// mutations' own reserve gates below.
		newPT := uuidpkg.New().String()
		gtsPreflightPlaythrough(t, h, seller.DeviceToken, newPT)
		lateBuyerPT := uuidpkg.New().String()
		gtsPreflightPlaythrough(t, h, buyer.DeviceToken, lateBuyerPT)

		var free atomic.Int64
		h.srv.freeSpace = func() (int64, error) { return free.Load(), nil }
		free.Store(0)

		claimOp := uuidpkg.New().String()
		claimBody := gtsSimpleBody(t, h, firstPT, claimOp, "1")
		status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings/"+firstListing+"/claim", claimBody, claimOp)
		expectStatus(t, "reserved claim under exhausted reserve", status, http.StatusCreated, data)
		withdrawOp := uuidpkg.New().String()
		withdrawBody := gtsSimpleBody(t, h, secondPT, withdrawOp, "1")
		status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings/"+secondListing+"/withdraw", withdrawBody, withdrawOp)
		expectStatus(t, "reserved withdraw under exhausted reserve", status, http.StatusCreated, data)
		newOp := uuidpkg.New().String()
		newBody := gtsDepositBody(t, h, newPT, uuidpkg.New().String(), newOp, "0", "ReserveSeller", offered, wanted)
		if st, d := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", newBody, newOp); st != http.StatusConflict || errorBodyOf(t, d).Code != "quota_exceeded" {
			t.Errorf("new deposit under exhausted reserve = %d (%s), want 409 quota_exceeded", st, d)
		}
		lateOp := uuidpkg.New().String()
		lateBody := gtsExchangeBody(t, h, lateBuyerPT, lateOp, "0", bought, offered)
		if st, d := gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/listings/"+otherListing+"/exchange", lateBody, lateOp); st != http.StatusConflict || errorBodyOf(t, d).Code != "quota_exceeded" {
			t.Errorf("new exchange under exhausted reserve = %d (%s), want 409 quota_exceeded", st, d)
		}
		if head := gtsHeadSeq(t, h, buyer.AccountID, lateBuyerPT); head != 0 {
			t.Fatalf("reserve-refused exchange head = %d, want 0", head)
		}
		free.Store(1 << 40)
		h.stop()
	}

	// Moderation: a banned publisher vanishes from public view
	// and cannot be matched, while committed counterparty
	// outcomes stay readable by the non-banned party.
	{
		dir := t.TempDir()
		h := startSvc(t, dir, nil)
		seller := mustCreateAccount(t, h, "BanSeller", "ban-seller-phone")
		buyer := mustCreateAccount(t, h, "BanBuyer", "ban-buyer-phone")
		sellerPT := uuidpkg.New().String()
		listingID := uuidpkg.New().String()
		gtsMustDeposit(t, h, seller.DeviceToken, sellerPT, listingID, uuidpkg.New().String(), "0", "BanSeller", offered, wanted)

		h.stop()
		setModerationBanOffline(t, dir, seller.AccountID, "listing moderation")
		h = startSvc(t, dir, nil)
		_, _, listings := gtsSearchListings(t, h, buyer.DeviceToken, "species=gen4:25&capabilities=")
		if gtsFindListing(listings, listingID) != nil {
			t.Fatalf("banned publisher listing still appears in search")
		}
		if st, _, _ := onlineDo(t, h, http.MethodGet, "/v1/gts/listings/"+listingID, nil, readHeaders(buyer.DeviceToken)); st != http.StatusNotFound {
			t.Errorf("public detail of banned listing = %d, want 404", st)
		}
		buyerPT := uuidpkg.New().String()
		gtsPreflightPlaythrough(t, h, buyer.DeviceToken, buyerPT)
		exchangeOp := uuidpkg.New().String()
		exchangeBody := gtsExchangeBody(t, h, buyerPT, exchangeOp, "0", bought, offered)
		if st, d := gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/listings/"+listingID+"/exchange", exchangeBody, exchangeOp); st == http.StatusCreated || st == http.StatusOK {
			t.Fatalf("exchange against banned listing succeeded: %d (%s)", st, d)
		}
		if head := gtsHeadSeq(t, h, buyer.AccountID, buyerPT); head != 0 {
			t.Fatalf("buyer head after banned exchange attempt = %d, want 0", head)
		}

		// Ban the buyer after a committed exchange: the seller
		// still claims the exact committed record.
		seller2 := mustCreateAccount(t, h, "BanSellerTwo", "ban-seller-two-phone")
		seller2PT := uuidpkg.New().String()
		listing2 := uuidpkg.New().String()
		gtsMustDeposit(t, h, seller2.DeviceToken, seller2PT, listing2, uuidpkg.New().String(), "0", "BanSellerTwo", offered, wanted)
		buyer2PT := uuidpkg.New().String()
		gtsPreflightPlaythrough(t, h, buyer.DeviceToken, buyer2PT)
		exchange2Op := uuidpkg.New().String()
		exchange2Body := gtsExchangeBody(t, h, buyer2PT, exchange2Op, "0", bought, offered)
		status, data := gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/listings/"+listing2+"/exchange", exchange2Body, exchange2Op)
		expectStatus(t, "exchange before buyer ban", status, http.StatusCreated, data)
		h.stop()
		setModerationBanOffline(t, dir, buyer.AccountID, "buyer moderation")
		h = startSvc(t, dir, nil)
		claimOp := uuidpkg.New().String()
		claimBody := gtsSimpleBody(t, h, seller2PT, claimOp, "1")
		status, data = gtsDoOp(t, h, seller2.DeviceToken, "/v1/gts/listings/"+listing2+"/claim", claimBody, claimOp)
		expectStatus(t, "seller claim after buyer ban", status, http.StatusCreated, data)
		gtsAssertMon(t, "claim after buyer ban incoming", gtsOutcomeOf(t, data), "incoming", bought)

		// Ban the seller after a committed exchange: the buyer
		// still reads the exact incoming entitlement.
		seller3 := mustCreateAccount(t, h, "BanSellerThree", "ban-seller-three-phone")
		buyer3 := mustCreateAccount(t, h, "BanBuyerThree", "ban-buyer-three-phone")
		seller3PT := uuidpkg.New().String()
		listing3 := uuidpkg.New().String()
		gtsMustDeposit(t, h, seller3.DeviceToken, seller3PT, listing3, uuidpkg.New().String(), "0", "BanSellerThree", offered, wanted)
		buyer3PT := uuidpkg.New().String()
		gtsPreflightPlaythrough(t, h, buyer3.DeviceToken, buyer3PT)
		exchange3Op := uuidpkg.New().String()
		exchange3Body := gtsExchangeBody(t, h, buyer3PT, exchange3Op, "0", bought, offered)
		status, data = gtsDoOp(t, h, buyer3.DeviceToken, "/v1/gts/listings/"+listing3+"/exchange", exchange3Body, exchange3Op)
		expectStatus(t, "exchange before seller ban", status, http.StatusCreated, data)
		h.stop()
		setModerationBanOffline(t, dir, seller3.AccountID, "seller moderation")
		h = startSvc(t, dir, nil)
		opStatus, opData := gtsGetOperation(t, h, buyer3.DeviceToken, exchange3Op)
		expectStatus(t, "buyer reads outcome after seller ban", opStatus, http.StatusOK, opData)
		gtsAssertMon(t, "buyer outcome after seller ban incoming", gtsOutcomeOf(t, opData), "incoming", offered)
		h.stop()
	}
}

// The shared aggregate must include charges from every domain:
// a published terminal video and a published tower team both
// count toward the totals the quota check compares with the
// account cap and the configured budget.
func TestGTSAggregateChargesIncludeTerminalAndTower(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	seller := mustCreateAccount(t, h, "ProjSeller", "proj-seller-phone")
	replay := terminalReplay("projection", false, false)
	body := terminalVideoBody(t, uuidpkg.New().String(), "ProjSeller", 1, 2, "colosseum", []int{25, 133}, replay)
	status, data := terminalPost(t, h, seller.DeviceToken, "/v1/terminal/videos", body)
	expectStatus(t, "publish projection video", status, http.StatusCreated, data)
	towerPublish(t, h, seller, uuidpkg.New().String(), "ProjSeller", 1, 1, 7, [3]int{25, 133, 6})

	var accountTotal, globalTotal, terminalAccount, terminalGlobal, towerAccount, towerGlobal int64
	var savesAccount, savesGlobal int64
	err := store.Write(context.Background(), h.db, func(tx *sql.Tx) error {
		var err error
		accountTotal, globalTotal, err = domainItemCountsTx(context.Background(), tx, seller.AccountID)
		if err != nil {
			return err
		}
		terminalAccount, terminalGlobal, err = terminalItemCountsTx(context.Background(), tx, seller.AccountID)
		if err != nil {
			return err
		}
		towerAccount, towerGlobal, err = towerItemCountsTx(context.Background(), tx, seller.AccountID)
		if err != nil {
			return err
		}
		if err := tx.QueryRowContext(context.Background(),
			"SELECT COUNT(*) FROM save_versions WHERE account_id = ?", seller.AccountID).Scan(&savesAccount); err != nil {
			return err
		}
		return tx.QueryRowContext(context.Background(),
			"SELECT COUNT(*) FROM save_versions").Scan(&savesGlobal)
	})
	if err != nil {
		t.Fatal(err)
	}
	if terminalAccount == 0 || terminalGlobal == 0 {
		t.Fatalf("terminal charges = %d/%d, want nonzero", terminalAccount, terminalGlobal)
	}
	if towerAccount == 0 || towerGlobal == 0 {
		t.Fatalf("tower charges = %d/%d, want nonzero", towerAccount, towerGlobal)
	}
	// Exact, not a lower bound: with no saves, trades, gifts, or
	// GTS rows present, the aggregate is exactly saves plus the
	// terminal and tower charges. A double-count or a dropped
	// domain fails here instead of passing a >= check.
	if want := savesAccount + terminalAccount + towerAccount; accountTotal != want {
		t.Fatalf("account aggregate = %d, want saves %d + terminal %d + tower %d = %d",
			accountTotal, savesAccount, terminalAccount, towerAccount, want)
	}
	if want := savesGlobal + terminalGlobal + towerGlobal; globalTotal != want {
		t.Fatalf("global aggregate = %d, want saves %d + terminal %d + tower %d = %d",
			globalTotal, savesGlobal, terminalGlobal, towerGlobal, want)
	}
}

// The cancel envelope must carry every original request the
// ownership endpoints admit, including one padded with legal
// JSON whitespace to exactly the operation body limit: its
// base64 form alone exceeds the plain operation limit.
func TestGTSCancelCarriesMaxSizeOriginal(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "MaxCancel", "max-cancel-phone")
	mon := gtsTestMon{label: "maxcancel", species: 25, level: 10, gender: "male"}
	wanted := gtsWanted(133, "any", 5, 50)
	padToLimit := func(body []byte, extra int) []byte {
		padded := append([]byte{}, body...)
		padded = append(padded, bytes.Repeat([]byte(" "), gtsOperationBodyLimit+extra-len(padded))...)
		return padded
	}

	// Committed outcome: the padded original commits, and the
	// cancel of its exact bytes replays the committed decision
	// without moving the head.
	committedPT := uuidpkg.New().String()
	state := gtsPreflightPlaythrough(t, h, alice.DeviceToken, committedPT)
	if got := gtsShallowStr(state, "attempt_generation"); got != "0" {
		t.Fatalf("preflight generation = %q, want 0", got)
	}
	committedOp := uuidpkg.New().String()
	committedBody := padToLimit(gtsDepositBody(t, h, committedPT, uuidpkg.New().String(), committedOp, "0", "MaxTrainer", mon, wanted), 0)
	if len(committedBody) != gtsOperationBodyLimit {
		t.Fatalf("padded body = %d bytes, want exactly the operation limit", len(committedBody))
	}
	status, data := gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", committedBody, committedOp)
	expectStatus(t, "max-size deposit", status, http.StatusCreated, data)
	committedDecision := data
	cancelBody := gtsCancelBody(t, h.epoch, committedPT, committedBody)
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/operations/"+committedOp+"/cancel", cancelBody, committedOp)
	expectStatus(t, "cancel of committed max-size original", status, http.StatusOK, data)
	if giftCanonical(t, data) != giftCanonical(t, committedDecision) {
		t.Fatalf("cancel of committed original changed the decision:\ncancel:  %s\ndeposit: %s", data, committedDecision)
	}
	if head := gtsHeadSeq(t, h, alice.AccountID, committedPT); head != 1 {
		t.Fatalf("head after committed cancel = %d, want 1", head)
	}

	// Lost-uncommitted outcome: the padded original is never
	// sent, so only the cancel can fence it. The late original
	// then replays the identical abort and never commits.
	lostPT := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, alice.DeviceToken, lostPT)
	lostOp := uuidpkg.New().String()
	lostBody := padToLimit(gtsDepositBody(t, h, lostPT, uuidpkg.New().String(), lostOp, "0", "MaxTrainer", mon, wanted), 0)
	cancelBody = gtsCancelBody(t, h.epoch, lostPT, lostBody)
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/operations/"+lostOp+"/cancel", cancelBody, lostOp)
	expectStatus(t, "cancel of lost max-size original", status, http.StatusOK, data)
	if outcome := gtsOutcomeOf(t, data); outcome["state"] != "aborted" {
		t.Fatalf("lost cancel state = %v, want aborted", outcome["state"])
	}
	abortDecision := data
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", lostBody, lostOp)
	expectStatus(t, "late max-size original", status, http.StatusOK, data)
	if giftCanonical(t, data) != giftCanonical(t, abortDecision) {
		t.Fatalf("late original decision differs from the cancel decision")
	}
	if head := gtsHeadSeq(t, h, alice.AccountID, lostPT); head != 0 {
		t.Fatalf("head after fenced late original = %d, want 0", head)
	}

	// An oversized inner original and an oversized outer
	// envelope are refused separately, both as payload limits.
	innerOp := uuidpkg.New().String()
	oversizedInner := padToLimit(gtsDepositBody(t, h, lostPT, uuidpkg.New().String(), innerOp, "0", "MaxTrainer", mon, wanted), 1)
	cancelBody = gtsCancelBody(t, h.epoch, lostPT, oversizedInner)
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/operations/"+innerOp+"/cancel", cancelBody, innerOp)
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized inner original cancel = %d (%s), want 413", status, data)
	}
	outerOp := uuidpkg.New().String()
	outerBody := gtsDepositBody(t, h, lostPT, uuidpkg.New().String(), outerOp, "0", "MaxTrainer", mon, wanted)
	fatEnvelope := gtsCancelBody(t, h.epoch, lostPT, outerBody)
	fatEnvelope = append(fatEnvelope, bytes.Repeat([]byte(" "), gtsCancelBodyLimit)...)
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/operations/"+outerOp+"/cancel", fatEnvelope, outerOp)
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized outer envelope cancel = %d (%s), want 413", status, data)
	}
}

// First-use admission is a supported protocol step: without a
// successful preflight the ownership mutations and the cancel
// fence refuse; with one, a generation-wide fence from a
// paired device aborts every attempt journaled at that
// generation, and a fresh attempt at the next generation
// commits. Operation IDs are single-attempt identities: the
// client allocates a fresh UUID per attempt, and a retained
// committed row takes precedence over a delayed original that
// reuses an aborted ID (unsupported client behavior the server
// makes safe rather than detectable).
func TestGTSPreflightJourneyPairedDeviceFence(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "Journey", "journey-phone")
	peerToken := review3PairedTokens(t, h, alice, "JourneyPeer", 1)[0]
	mon := gtsTestMon{label: "journey", species: 25, level: 10, gender: "male"}
	wanted := gtsWanted(133, "any", 5, 50)
	playthroughID := uuidpkg.New().String()

	// Before admission: the identity does not exist, so a
	// deposit and a cancel for a journaled attempt both refuse
	// definitively (404) and the client keeps its record local.
	unregisteredOp := uuidpkg.New().String()
	unregisteredBody := gtsDepositBody(t, h, playthroughID, uuidpkg.New().String(), unregisteredOp, "0", "JourneyTrainer", mon, wanted)
	status, data := gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", unregisteredBody, unregisteredOp)
	if status != http.StatusNotFound {
		t.Fatalf("deposit before preflight = %d (%s), want 404", status, data)
	}
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/operations/"+unregisteredOp+"/cancel", gtsCancelBody(t, h.epoch, playthroughID, unregisteredBody), unregisteredOp)
	if status != http.StatusNotFound {
		t.Fatalf("cancel before preflight = %d (%s), want 404", status, data)
	}

	// The public preflight admits the identity and returns the
	// coherent head the journal must use.
	state := gtsPreflightPlaythrough(t, h, alice.DeviceToken, playthroughID)
	generation := gtsShallowStr(state, "attempt_generation")
	if generation != "0" || gtsShallowStr(state, "trade_seq") != "0" {
		t.Fatalf("preflight state = %v, want generation/trade_seq 0/0", state)
	}
	if got := gtsShallowStr(state, "recovery_epoch"); got != h.epoch {
		t.Fatalf("preflight recovery_epoch = %q, want %q", got, h.epoch)
	}

	// Two devices journal different attempts at the same
	// generation; neither is sent yet.
	xOp := uuidpkg.New().String()
	xBody := gtsWithAttemptGeneration(t, gtsDepositBody(t, h, playthroughID, uuidpkg.New().String(), xOp, "0", "JourneyTrainer", mon, wanted), generation)
	yOp := uuidpkg.New().String()
	yBody := gtsWithAttemptGeneration(t, gtsDepositBody(t, h, playthroughID, uuidpkg.New().String(), yOp, "0", "JourneyTrainer", mon, wanted), generation)

	// Cancelling X from the paired device fences the whole
	// generation, including Y.
	status, data = gtsDoOp(t, h, peerToken, "/v1/gts/operations/"+xOp+"/cancel", gtsCancelBody(t, h.epoch, playthroughID, xBody), xOp)
	expectStatus(t, "paired-device cancel", status, http.StatusOK, data)
	if outcome := gtsOutcomeOf(t, data); outcome["state"] != "aborted" || gtsShallowStr(outcome, "operation_id") != xOp {
		t.Fatalf("cancel outcome = %v, want aborted for X", outcome)
	}
	xAbort := data
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", yBody, yOp)
	expectStatus(t, "late Y after generation fence", status, http.StatusOK, data)
	if outcome := gtsOutcomeOf(t, data); outcome["state"] != "aborted" || gtsShallowStr(outcome, "operation_id") != yOp {
		t.Fatalf("late Y outcome = %v, want its own aborted decision", outcome)
	}
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", xBody, xOp)
	expectStatus(t, "late X after generation fence", status, http.StatusOK, data)
	if giftCanonical(t, data) != giftCanonical(t, xAbort) {
		t.Fatalf("late X decision differs from its cancel decision")
	}
	if head := gtsHeadSeq(t, h, alice.AccountID, playthroughID); head != 0 {
		t.Fatalf("head after generation fence = %d, want 0", head)
	}

	// A fresh attempt with a fresh operation ID at the next
	// generation (read back through the preflight) commits.
	state = gtsPreflightPlaythrough(t, h, peerToken, playthroughID)
	generation = gtsShallowStr(state, "attempt_generation")
	if generation != "1" {
		t.Fatalf("generation after fence = %q, want 1", generation)
	}
	freshOp := uuidpkg.New().String()
	freshBody := gtsWithAttemptGeneration(t, gtsDepositBody(t, h, playthroughID, uuidpkg.New().String(), freshOp, "0", "JourneyTrainer", mon, wanted), generation)
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", freshBody, freshOp)
	expectStatus(t, "fresh deposit at next generation", status, http.StatusCreated, data)
	if head := gtsHeadSeq(t, h, alice.AccountID, playthroughID); head != 1 {
		t.Fatalf("head after fresh commit = %d, want 1", head)
	}

	// Same-ID reuse after an abort is unsupported client
	// behavior: the server keeps no abort row to detect it, so
	// a fresh request reusing the ID at the current generation
	// commits as a new operation, and the delayed exact
	// generation-0 original then conflicts with the retained
	// committed row instead of committing a second time.
	reusePT := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, alice.DeviceToken, reusePT)
	reuseOp := uuidpkg.New().String()
	staleBody := gtsDepositBody(t, h, reusePT, uuidpkg.New().String(), reuseOp, "0", "JourneyTrainer", mon, wanted)
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/operations/"+reuseOp+"/cancel", gtsCancelBody(t, h.epoch, reusePT, staleBody), reuseOp)
	expectStatus(t, "fence reuse-scenario attempt", status, http.StatusOK, data)
	reusedBody := gtsWithAttemptGeneration(t, gtsDepositBody(t, h, reusePT, uuidpkg.New().String(), reuseOp, "0", "JourneyTrainer", mon, wanted), "1")
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", reusedBody, reuseOp)
	expectStatus(t, "reused-ID fresh request", status, http.StatusCreated, data)
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", staleBody, reuseOp)
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "idempotency_conflict" {
		t.Fatalf("delayed stale original after reuse = %d (%s), want 409 idempotency_conflict", status, data)
	}
	if head := gtsHeadSeq(t, h, alice.AccountID, reusePT); head != 1 {
		t.Fatalf("reuse-scenario head = %d, want exactly 1", head)
	}
}

// At the identity cap the preflight refuses BEFORE the client
// escrows anything, while an already-admitted identity still
// fences at the cap by counter update alone.
func TestGTSPreflightRefusesAtIdentityCap(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "CapJourney", "cap-journey-phone")
	peerToken := review3PairedTokens(t, h, alice, "CapPeer", 1)[0]
	mon := gtsTestMon{label: "capjourney", species: 25, level: 10, gender: "male"}
	wanted := gtsWanted(133, "any", 5, 50)

	// Seed all but one identity slots directly; the HTTP
	// preflight under test owns the boundary behavior.
	seedErr := store.Write(context.Background(), h.db, func(tx *sql.Tx) error {
		ctx := context.Background()
		const batch = 256
		for base := 0; base < maxPlaythroughIDs-1; base += batch {
			values := make([]string, 0, batch)
			args := make([]any, 0, batch*2)
			for i := base; i < base+batch && i < maxPlaythroughIDs-1; i++ {
				values = append(values, "(?, ?, 0, NULL)")
				args = append(args, alice.AccountID, uuidpkg.New().String())
			}
			if _, execErr := tx.ExecContext(ctx,
				"INSERT INTO playthroughs (account_id, playthrough_id, trade_seq, active_trade_id) VALUES "+strings.Join(values, ","), args...); execErr != nil {
				return execErr
			}
		}
		return nil
	})
	if seedErr != nil {
		t.Fatalf("seed identities: %v", seedErr)
	}

	// The paired device takes the last slot; the next fresh
	// identity is refused at preflight, before any escrow.
	lastPT := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, peerToken, lastPT)
	refusedPT := uuidpkg.New().String()
	status, _, data := onlineDo(t, h, http.MethodPost, "/v1/playthroughs/"+refusedPT+"/online-state", []byte(`{}`), mutationHeaders(alice.DeviceToken, h.epoch, randomKey(t)))
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "quota_exceeded" {
		t.Fatalf("preflight at identity cap = %d (%s), want 409 quota_exceeded", status, data)
	}

	// The refused identity has no fence to advance: a deposit
	// and its cancel both refuse (404), so nothing was ever
	// escrowed against an unadmitted recovery identity.
	refusedOp := uuidpkg.New().String()
	refusedBody := gtsDepositBody(t, h, refusedPT, uuidpkg.New().String(), refusedOp, "0", "CapTrainer", mon, wanted)
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/listings", refusedBody, refusedOp)
	if status != http.StatusNotFound {
		t.Fatalf("deposit for cap-refused playthrough = %d (%s), want 404", status, data)
	}
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/operations/"+refusedOp+"/cancel", gtsCancelBody(t, h.epoch, refusedPT, refusedBody), refusedOp)
	if status != http.StatusNotFound {
		t.Fatalf("cancel for cap-refused playthrough = %d (%s), want 404", status, data)
	}

	// An admitted identity fences at the cap: one counter
	// update, no new row, no slot.
	state := gtsPreflightPlaythrough(t, h, alice.DeviceToken, lastPT)
	generation := gtsShallowStr(state, "attempt_generation")
	opID := uuidpkg.New().String()
	body := gtsWithAttemptGeneration(t, gtsDepositBody(t, h, lastPT, uuidpkg.New().String(), opID, "0", "CapTrainer", mon, wanted), generation)
	status, data = gtsDoOp(t, h, alice.DeviceToken, "/v1/gts/operations/"+opID+"/cancel", gtsCancelBody(t, h.epoch, lastPT, body), opID)
	expectStatus(t, "fence admitted identity at cap", status, http.StatusOK, data)
	if outcome := gtsOutcomeOf(t, data); outcome["state"] != "aborted" {
		t.Fatalf("cap fence state = %v, want aborted", outcome["state"])
	}
}

// The preflight is contracted by Bearer + epoch + playthrough
// identity alone: no Idempotency-Key is required or stored.
// An absent identity is refused below the physical reserve
// (before escrow can be journaled against it) and admitted
// above it; once admitted, re-registering is a pure read of
// current state and still succeeds below the reserve.
func TestGTSPreflightNeedsNoKeyAndRespectsReserve(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice := mustCreateAccount(t, h, "PreflightBoundary", "preflight-boundary-phone")
	playthroughID := uuidpkg.New().String()
	// Deliberately no Idempotency-Key header.
	headers := authHeaders(alice.DeviceToken, h.epoch)
	path := "/v1/playthroughs/" + playthroughID + "/online-state"

	var free atomic.Int64
	h.srv.freeSpace = func() (int64, error) { return free.Load(), nil }

	// Below the physical reserve the absent identity is
	// refused and no row is admitted.
	free.Store(0)
	status, _, data := onlineDo(t, h, http.MethodPost, path, []byte(`{}`), headers)
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "quota_exceeded" {
		t.Fatalf("preflight below physical reserve = %d (%s), want 409 quota_exceeded", status, data)
	}
	status, _, _ = onlineDo(t, h, http.MethodGet, path, nil, readHeaders(alice.DeviceToken))
	if status != http.StatusNotFound {
		t.Fatalf("online-state after refused preflight = %d, want 404 (identity must not be admitted)", status)
	}

	// Above the reserve the same keyless request admits the
	// identity and returns its coherent initial state.
	free.Store(1 << 62)
	status, _, data = onlineDo(t, h, http.MethodPost, path, []byte(`{}`), headers)
	expectStatus(t, "keyless preflight above reserve", status, http.StatusOK, data)
	state := giftDecodeObject(t, data)
	if got := gtsShallowStr(state, "trade_seq"); got != "0" {
		t.Fatalf("preflight trade_seq = %q, want 0", got)
	}
	if got := gtsShallowStr(state, "attempt_generation"); got != "0" {
		t.Fatalf("preflight attempt_generation = %q, want 0", got)
	}
	if got := gtsShallowStr(state, "recovery_epoch"); got != h.epoch {
		t.Fatalf("preflight recovery_epoch = %q, want %q", got, h.epoch)
	}

	// Re-registering the admitted identity below the reserve
	// stores nothing new and still returns its state.
	free.Store(0)
	status, _, data = onlineDo(t, h, http.MethodPost, path, []byte(`{}`), headers)
	expectStatus(t, "re-preflight admitted identity below reserve", status, http.StatusOK, data)
}

// Recovery of qualified escrow: terminal operations and the
// cancel fence carry no advertised support set, so they must land
// at maximal original sizes and under an exhausted reserve, and
// the committed requirement lists must survive a restart.
func TestGTSQualifiedRecoveryWithoutSupportSet(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	seller := mustCreateAccount(t, h, "RecQualSeller", "rec-qual-seller-phone")
	buyer := mustCreateAccount(t, h, "RecQualBuyer", "rec-qual-buyer-phone")

	caps32 := []string{"species.gen5@1"}
	for i := 0; i < 31; i++ {
		caps32 = append(caps32, fmt.Sprintf("content%02d.gen@1", i))
	}
	slices.Sort(caps32)
	if len(caps32) != 32 {
		t.Fatalf("fixture capability list = %d entries, want 32", len(caps32))
	}
	maxRaw := func(fill byte) []byte {
		raw := make([]byte, maxTradeRecordBytes)
		for i := range raw {
			raw[i] = fill
		}
		return raw
	}
	wantedBase := qualifiedGTSWanted("gen4", "133", "any", 1, 100)

	// A maximal record carrying the maximum requirement list is
	// deposited, and a maximal buyer record requiring a further
	// vocabulary is exchanged against it.
	offered := qualifiedGTSMonSpec{
		label: "recovery-max-offered", raw: maxRaw('a'),
		speciesNS: "species.gen5@1", speciesID: "494", required: caps32,
	}
	bought := qualifiedGTSMonSpec{
		label: "recovery-max-bought", raw: maxRaw('b'),
		speciesNS: "gen4", speciesID: "133", gender: "female", level: 20,
		required: []string{"species.gen9@1"},
	}
	sellerPT := uuidpkg.New().String()
	listingID := uuidpkg.New().String()
	depositOp := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, seller.DeviceToken, sellerPT)
	// The seller's accepted set must also admit the buyer's
	// incoming Gen9 requirement for the reciprocal exchange to
	// commit; the offered record itself still carries caps32.
	sellerSupported := gtsSortedCaps(append(qualifiedCapsList(caps32), "species.gen9@1"))
	depositBody := qualifiedGTSDepositBody(t, h, sellerPT, listingID, depositOp, "0", "RecQualSeller", offered.wire(), wantedBase, sellerSupported)
	status, data := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", depositBody, depositOp)
	expectStatus(t, "maximal qualified deposit", status, http.StatusCreated, data)
	assertGTSMonWire(t, "maximal deposit", gtsOutcomeOf(t, data), "outgoing", offered)

	buyerPT := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, buyer.DeviceToken, buyerPT)
	buyerSupported := gtsSortedCaps(append(qualifiedCapsList(caps32), "species.gen9@1"))
	exchangeOp := uuidpkg.New().String()
	exchangeBody := qualifiedGTSExchangeBody(t, h, buyerPT, exchangeOp, "0", bought.wire(), buyerSupported, offered.sha())
	status, data = gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/listings/"+listingID+"/exchange", exchangeBody, exchangeOp)
	expectStatus(t, "maximal qualified exchange", status, http.StatusCreated, data)
	assertGTSMonWire(t, "maximal exchange", gtsOutcomeOf(t, data), "incoming", offered)
	assertGTSMonWire(t, "maximal exchange", gtsOutcomeOf(t, data), "outgoing", bought)

	// A second, still-open listing is admitted for withdrawal.
	openMon := qualifiedGTSMonSpec{
		label: "recovery-open", speciesNS: "species.gen5@1", speciesID: "494",
		required: []string{"species.gen5@1"},
	}
	openPT := uuidpkg.New().String()
	openListing := uuidpkg.New().String()
	openOp := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, seller.DeviceToken, openPT)
	status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings",
		qualifiedGTSDepositBody(t, h, openPT, openListing, openOp, "0", "RecQualSeller", openMon.wire(), wantedBase, []string{"species.gen5@1"}), openOp)
	expectStatus(t, "open qualified deposit", status, http.StatusCreated, data)

	// A maximal original that was never sent is fenced by exact
	// bytes alone: the abort carries no sequence, and the late
	// original replays the identical abort decision.
	fencePT := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, seller.DeviceToken, fencePT)
	fenceOp := uuidpkg.New().String()
	fenceBody := qualifiedGTSDepositBody(t, h, fencePT, uuidpkg.New().String(), fenceOp, "0", "RecQualSeller", offered.wire(), wantedBase, caps32)
	padded := append([]byte{}, fenceBody...)
	padded = append(padded, bytes.Repeat([]byte(" "), gtsOperationBodyLimit-len(padded))...)
	if len(padded) != gtsOperationBodyLimit {
		t.Fatalf("padded fence original = %d bytes, want exactly the operation limit", len(padded))
	}
	cancelBody := gtsCancelBody(t, h.epoch, fencePT, padded)
	status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/operations/"+fenceOp+"/cancel", cancelBody, fenceOp)
	expectStatus(t, "fence maximal lost original", status, http.StatusOK, data)
	if outcome := gtsOutcomeOf(t, data); outcome["state"] != "aborted" {
		t.Fatalf("fence outcome state = %v, want aborted", outcome["state"])
	}
	abortDecision := data
	if head := gtsHeadSeq(t, h, seller.AccountID, fencePT); head != 0 {
		t.Fatalf("fenced playthrough head = %d, want 0 (no sequence on abort)", head)
	}
	status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", padded, fenceOp)
	expectStatus(t, "late maximal original after fence", status, http.StatusOK, data)
	if giftCanonical(t, data) != giftCanonical(t, abortDecision) {
		t.Fatalf("late original decision differs from the fence decision")
	}
	if head := gtsHeadSeq(t, h, seller.AccountID, fencePT); head != 0 {
		t.Fatalf("fenced playthrough head after late original = %d, want 0", head)
	}

	// Admit the identity whose fresh deposit must be refused once
	// the reserve is exhausted, then exhaust it. Terminal claim
	// and withdrawal were reserved at deposit time and need no
	// support set, so both still land.
	newPT := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, seller.DeviceToken, newPT)
	var free atomic.Int64
	h.srv.freeSpace = func() (int64, error) { return free.Load(), nil }
	free.Store(0)
	claimOp := uuidpkg.New().String()
	claimBody := gtsSimpleBody(t, h, sellerPT, claimOp, "1")
	status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings/"+listingID+"/claim", claimBody, claimOp)
	expectStatus(t, "claim at exhausted reserve", status, http.StatusCreated, data)
	assertGTSMonWire(t, "claim at reserve", gtsOutcomeOf(t, data), "incoming", bought)
	withdrawOp := uuidpkg.New().String()
	withdrawBody := gtsSimpleBody(t, h, openPT, withdrawOp, "1")
	status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings/"+openListing+"/withdraw", withdrawBody, withdrawOp)
	expectStatus(t, "withdraw at exhausted reserve", status, http.StatusCreated, data)
	assertGTSMonWire(t, "withdraw at reserve", gtsOutcomeOf(t, data), "incoming", openMon)
	newOp := uuidpkg.New().String()
	newBody := qualifiedGTSDepositBody(t, h, newPT, uuidpkg.New().String(), newOp, "0", "RecQualSeller", openMon.wire(), wantedBase, []string{"species.gen5@1"})
	status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", newBody, newOp)
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "quota_exceeded" {
		t.Fatalf("fresh deposit at exhausted reserve = %d (%s), want 409 quota_exceeded", status, data)
	}
	if head := gtsHeadSeq(t, h, seller.AccountID, newPT); head != 0 {
		t.Fatalf("reserve-refused deposit head = %d, want 0", head)
	}
	free.Store(1 << 40)

	// Restart: committed decisions, terminal records with their
	// requirement lists, and merged history all recover, and the
	// claim acknowledgement lands by decision digest.
	h = h.restartSvc(t)
	claimStatus, claimData := gtsGetOperation(t, h, seller.DeviceToken, claimOp)
	expectStatus(t, "read claim after restart", claimStatus, http.StatusOK, claimData)
	claimOutcome := gtsOutcomeOf(t, claimData)
	assertGTSMonWire(t, "claim after restart", claimOutcome, "incoming", bought)
	appliedBody := gtsAppliedBody(t, claimOutcome, "2", sha256Hex([]byte("recovery-applied-save")))
	status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/operations/"+claimOp+"/applied", appliedBody, uuidpkg.New().String())
	expectStatus(t, "acknowledge claim after restart", status, http.StatusOK, data)

	withdrawStatus, withdrawData := gtsGetOperation(t, h, seller.DeviceToken, withdrawOp)
	expectStatus(t, "read withdraw after restart", withdrawStatus, http.StatusOK, withdrawData)
	assertGTSMonWire(t, "withdraw after restart", gtsOutcomeOf(t, withdrawData), "incoming", openMon)

	exchangeStatus, exchangeData := gtsGetOperation(t, h, buyer.DeviceToken, exchangeOp)
	expectStatus(t, "read exchange after restart", exchangeStatus, http.StatusOK, exchangeData)
	assertGTSMonWire(t, "exchange after restart", gtsOutcomeOf(t, exchangeData), "incoming", offered)
	assertGTSMonWire(t, "exchange after restart", gtsOutcomeOf(t, exchangeData), "outgoing", bought)

	st, d, sellerPage := gtsTransfers(t, h, seller.DeviceToken, sellerPT, "?limit=50")
	expectStatus(t, "seller history after restart", st, http.StatusOK, d)
	if len(sellerPage.Entries) != 2 || sellerPage.Entries[0].Kind != "gts_deposit" || sellerPage.Entries[0].ResultingTradeSeq != "1" ||
		sellerPage.Entries[1].Kind != "gts_claim" || sellerPage.Entries[1].ResultingTradeSeq != "2" {
		t.Fatalf("seller history after restart = %+v, want deposit at 1 then claim at 2", sellerPage.Entries)
	}
	assertGTSMonWire(t, "history deposit", sellerPage.Entries[0].Decision, "outgoing", offered)
	assertGTSMonWire(t, "history claim", sellerPage.Entries[1].Decision, "incoming", bought)
	if head := gtsHeadSeq(t, h, seller.AccountID, fencePT); head != 0 {
		t.Fatalf("fenced playthrough head after restart = %d, want 0", head)
	}
}
