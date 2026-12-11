package server

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"net/http"
	"path/filepath"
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
		"creation_epoch": epoch,
		"playthrough_id": playthroughID,
		"request_sha256": sha256Hex(original),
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
		depositBody := gtsDepositBody(t, h, sellerPT, listingID, depositOp, "0", "LostSeller", offered, wanted)
		status, data := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", depositBody, depositOp)
		expectStatus(t, "deposit after snapshot", status, http.StatusCreated, data)
		exchangeOp := uuidpkg.New().String()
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
		depositBody := gtsDepositBody(t, h, sellerPT, listingID, depositOp, "0", "IndSeller", offered, wanted)
		status, data := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", depositBody, depositOp)
		expectStatus(t, "deposit before snapshot", status, http.StatusCreated, data)
		exchangeOp := uuidpkg.New().String()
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
		_, _, listings := gtsSearchListings(t, h, buyer2.DeviceToken, "species=25")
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
		_, _, listings := gtsSearchListings(t, h, seller.DeviceToken, "species=25")
		if gtsFindListing(listings, listingID) != nil {
			t.Errorf("fenced listing appears in public search")
		}
		// A fence whose hash does not match a committed
		// operation cannot rewrite that decision.
		otherOp := uuidpkg.New().String()
		otherBody := gtsDepositBody(t, h, sellerPT, uuidpkg.New().String(), otherOp, "0", "FenceSeller", offered, wanted)
		status, data := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", otherBody, otherOp)
		expectStatus(t, "fresh deposit after fence", status, http.StatusCreated, data)
		wrongCancel := gtsCancelBody(t, h.epoch, sellerPT, depositBody)
		if st, d := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/operations/"+otherOp+"/cancel", wrongCancel, otherOp); st != http.StatusConflict {
			t.Errorf("fence with a mismatched request hash against a committed operation = %d (%s), want 409", st, d)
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
		_, _, listings := gtsSearchListings(t, h, seller.DeviceToken, "species=25")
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
		cfg.StorageBudgetBytes = 512 << 10
		h := startSvcCfg(t, dir, nil, cfg)
		seller := mustCreateAccount(t, h, "QuotaSeller", "quota-seller-phone")
		buyer := mustCreateAccount(t, h, "QuotaBuyer", "quota-buyer-phone")
		firstPT := uuidpkg.New().String()
		firstListing := uuidpkg.New().String()
		gtsMustDeposit(t, h, seller.DeviceToken, firstPT, firstListing, uuidpkg.New().String(), "0", "QuotaSeller", offered, wanted)
		buyerPT := uuidpkg.New().String()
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
		// exhausted aggregate (held per-listing reserves count
		// toward both budgets, not only actual bytes) has no
		// room for another deposit's charge plus its reserve.
		fresh := mustCreateAccount(t, h, "QuotaFresh", "quota-fresh-phone")
		freshRefused := false
		for attempt := 0; attempt < 4 && !freshRefused; attempt++ {
			freshOp := uuidpkg.New().String()
			freshBody := gtsDepositBodyWithMon(t, h, uuidpkg.New().String(), uuidpkg.New().String(), freshOp, "0", "QuotaFresh", gtsBigMon(90+attempt), wanted)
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
		newBody := gtsDepositBody(t, h, uuidpkg.New().String(), uuidpkg.New().String(), newOp, "0", "ReserveSeller", offered, wanted)
		if st, d := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", newBody, newOp); st != http.StatusConflict || errorBodyOf(t, d).Code != "quota_exceeded" {
			t.Errorf("new deposit under exhausted reserve = %d (%s), want 409 quota_exceeded", st, d)
		}
		lateBuyerPT := uuidpkg.New().String()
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
		_, _, listings := gtsSearchListings(t, h, buyer.DeviceToken, "species=25")
		if gtsFindListing(listings, listingID) != nil {
			t.Fatalf("banned publisher listing still appears in search")
		}
		if st, _, _ := onlineDo(t, h, http.MethodGet, "/v1/gts/listings/"+listingID, nil, readHeaders(buyer.DeviceToken)); st != http.StatusNotFound {
			t.Errorf("public detail of banned listing = %d, want 404", st)
		}
		buyerPT := uuidpkg.New().String()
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
	err := store.Write(context.Background(), h.db, func(tx *sql.Tx) error {
		var err error
		accountTotal, globalTotal, err = domainChargesTx(context.Background(), tx, seller.AccountID)
		if err != nil {
			return err
		}
		terminalAccount, terminalGlobal, err = terminalChargesTx(context.Background(), tx, seller.AccountID)
		if err != nil {
			return err
		}
		towerAccount, towerGlobal, err = towerChargesTx(context.Background(), tx, seller.AccountID)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if terminalAccount == 0 || terminalGlobal == 0 {
		t.Fatalf("terminal charges = %d/%d, want nonzero", terminalAccount, terminalGlobal)
	}
	if accountTotal < terminalAccount+towerAccount || globalTotal < terminalGlobal+towerGlobal {
		t.Fatalf("shared aggregate totals = %d/%d, want at least terminal %d/%d plus tower %d/%d",
			accountTotal, globalTotal, terminalAccount, terminalGlobal, towerAccount, towerGlobal)
	}
}
