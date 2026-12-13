package server

import (
	"context"
	"encoding/json/v2"
	"math"
	"net/http"
	"strconv"
	"strings"
	"testing"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Lower-level exchange checks: request-shape validation tables,
// the sequence-overflow refusal, listing row constraints, and
// criteria matching, each below the full scenario layer.

func TestGTSMonSatisfiesTable(t *testing.T) {
	wanted := gtsWantedWire{Species: qualifiedRef{Namespace: "gen4", ID: "133"}, Gender: "any", MinLevel: 10, MaxLevel: 20}
	cases := []struct {
		name    string
		wanted  gtsWantedWire
		preview gtsPreviewWire
		want    bool
	}{
		{"in band any gender", wanted, gtsPreviewWire{Species: qualifiedRef{Namespace: "gen4", ID: "133"}, Level: 10, Gender: "female"}, true},
		{"upper bound inclusive", wanted, gtsPreviewWire{Species: qualifiedRef{Namespace: "gen4", ID: "133"}, Level: 20, Gender: "male"}, true},
		{"below band", wanted, gtsPreviewWire{Species: qualifiedRef{Namespace: "gen4", ID: "133"}, Level: 9, Gender: "male"}, false},
		{"above band", wanted, gtsPreviewWire{Species: qualifiedRef{Namespace: "gen4", ID: "133"}, Level: 21, Gender: "male"}, false},
		{"wrong species", wanted, gtsPreviewWire{Species: qualifiedRef{Namespace: "gen4", ID: "132"}, Level: 15, Gender: "male"}, false},
		{
			"requested gender matches",
			gtsWantedWire{Species: qualifiedRef{Namespace: "gen4", ID: "133"}, Gender: "male", MinLevel: 1, MaxLevel: 100},
			gtsPreviewWire{Species: qualifiedRef{Namespace: "gen4", ID: "133"}, Level: 50, Gender: "male"},
			true,
		},
		{
			"requested gender differs",
			gtsWantedWire{Species: qualifiedRef{Namespace: "gen4", ID: "133"}, Gender: "male", MinLevel: 1, MaxLevel: 100},
			gtsPreviewWire{Species: qualifiedRef{Namespace: "gen4", ID: "133"}, Level: 50, Gender: "female"},
			false,
		},
		{
			"explicit genderless request",
			gtsWantedWire{Species: qualifiedRef{Namespace: "gen4", ID: "133"}, Gender: "genderless", MinLevel: 1, MaxLevel: 100},
			gtsPreviewWire{Species: qualifiedRef{Namespace: "gen4", ID: "133"}, Level: 50, Gender: "genderless"},
			true,
		},
	}
	for _, tc := range cases {
		if got := gtsMonSatisfies(tc.wanted, tc.preview); got != tc.want {
			t.Errorf("%s: satisfies = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestGTSDepositValidationRefusesAtomically(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	seller := mustCreateAccount(t, h, "ValidSeller", "valid-seller-phone")
	mon := gtsTestMon{label: "valid-mon", species: 25, level: 10, gender: "male"}
	wanted := gtsWanted(133, "any", 5, 50)

	cases := []struct {
		name   string
		mutate func(obj map[string]any)
	}{
		{"digest mismatch", func(obj map[string]any) {
			obj["mon"].(map[string]any)["sha256"] = sha256Hex([]byte("other"))
		}},
		{"non-canonical base64", func(obj map[string]any) {
			obj["mon"].(map[string]any)["mon_base64"] = "aGVsbG8"
		}},
		{"unsupported schema", func(obj map[string]any) {
			obj["mon"].(map[string]any)["mon_schema"] = "other-schema"
		}},
		{"egg preview", func(obj map[string]any) {
			obj["mon"].(map[string]any)["preview"].(map[string]any)["is_egg"] = true
		}},
		{"preview species zero", func(obj map[string]any) {
			obj["mon"].(map[string]any)["preview"].(map[string]any)["species"] = qualifiedRefMap("gen4", "0")
		}},
		{"preview species too high", func(obj map[string]any) {
			obj["mon"].(map[string]any)["preview"].(map[string]any)["species"] = qualifiedRefMap("gen4", "494")
		}},
		{"preview level zero", func(obj map[string]any) {
			obj["mon"].(map[string]any)["preview"].(map[string]any)["level"] = 0
		}},
		{"preview gender invalid", func(obj map[string]any) {
			obj["mon"].(map[string]any)["preview"].(map[string]any)["gender"] = "any"
		}},
		{"wanted impossible range", func(obj map[string]any) {
			obj["wanted"].(map[string]any)["min_level"] = 60
			obj["wanted"].(map[string]any)["max_level"] = 40
		}},
		{"wanted gender invalid", func(obj map[string]any) {
			obj["wanted"].(map[string]any)["gender"] = "unknown"
		}},
		{"profile language invalid", func(obj map[string]any) {
			obj["profile"].(map[string]any)["language"] = "xyz"
		}},
		{"profile country out of range", func(obj map[string]any) {
			obj["profile"].(map[string]any)["country"] = 256
		}},
		{"unknown member", func(obj map[string]any) {
			obj["surprise"] = true
		}},
		{"missing mon", func(obj map[string]any) {
			delete(obj, "mon")
		}},
	}
	for _, tc := range cases {
		pt := uuidpkg.New().String()
		gtsPreflightPlaythrough(t, h, seller.DeviceToken, pt)
		op := uuidpkg.New().String()
		body := gtsDepositBody(t, h, pt, uuidpkg.New().String(), op, "0", "ValidSeller", mon, wanted)
		var obj map[string]any
		decodeInto(t, body, &obj)
		tc.mutate(obj)
		encoded, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		status, data := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", encoded, op)
		if status != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400 (body: %s)", tc.name, status, data)
		}
		if head := gtsHeadSeq(t, h, seller.AccountID, pt); head != 0 {
			t.Errorf("%s: head = %d, want 0 (refusal is atomic)", tc.name, head)
		}
	}

	// A duplicated JSON member is rejected by the strict decoder
	// itself, before any validation runs.
	pt := uuidpkg.New().String()
	op := uuidpkg.New().String()
	body := string(gtsDepositBody(t, h, pt, uuidpkg.New().String(), op, "0", "ValidSeller", mon, wanted))
	if !strings.HasPrefix(body, "{") {
		t.Fatalf("deposit fixture is not an object: %.80s", body)
	}
	duplicated := `{"operation_id":"` + op + `",` + body[1:]
	if status, data := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", []byte(duplicated), op); status != http.StatusBadRequest {
		t.Errorf("duplicated member: status = %d, want 400 (body: %s)", status, data)
	}
	if head := gtsHeadSeq(t, h, seller.AccountID, pt); head != 0 {
		t.Errorf("duplicated member: head = %d, want 0", head)
	}
}

func TestGTSHeadOverflowRefused(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	seller := mustCreateAccount(t, h, "OverSeller", "over-seller-phone")
	pt := uuidpkg.New().String()
	maxText := strconv.FormatInt(math.MaxInt64, 10)
	if _, err := h.db.ExecContext(context.Background(),
		"INSERT INTO playthroughs (account_id, playthrough_id, trade_seq, active_trade_id) VALUES (?, ?, ?, NULL)",
		seller.AccountID, pt, int64(math.MaxInt64)); err != nil {
		t.Fatal(err)
	}
	mon := gtsTestMon{label: "over-mon", species: 25, level: 10, gender: "male"}
	op := uuidpkg.New().String()
	body := gtsDepositBody(t, h, pt, uuidpkg.New().String(), op, maxText, "OverSeller", mon, gtsWanted(133, "any", 1, 100))
	status, data := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", body, op)
	if status != http.StatusConflict {
		t.Fatalf("deposit at maximum head = %d, want 409 (body: %s)", status, data)
	}
	if head := gtsHeadSeq(t, h, seller.AccountID, pt); head != math.MaxInt64 {
		t.Fatalf("head after overflow refusal = %d, want unchanged maximum", head)
	}
	if _, found := gtsOwnListing(t, h, seller.DeviceToken, pt); found {
		t.Fatal("overflow refusal left a listing behind")
	}
}

func TestGTSListingRowConstraints(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	seller := mustCreateAccount(t, h, "RowSeller", "row-seller-phone")
	pt := uuidpkg.New().String()
	listingID := uuidpkg.New().String()
	mon := gtsTestMon{label: "row-mon", species: 25, level: 10, gender: "male"}
	gtsMustDeposit(t, h, seller.DeviceToken, pt, listingID, uuidpkg.New().String(), "0", "RowSeller", mon, gtsWanted(133, "any", 1, 100))

	// A claimed row must carry its fulfilment facts; the state
	// check refuses the bare transition.
	if _, err := h.db.ExecContext(context.Background(),
		"UPDATE gts_listings SET state = 'claimed' WHERE id = ?", listingID); err == nil {
		t.Error("bare open-to-claimed transition unexpectedly succeeded")
	}
	// At most one outstanding listing per playthrough, enforced
	// by the partial unique index below the handler checks.
	if _, err := h.db.ExecContext(context.Background(),
		`INSERT INTO gts_listings (id, owner_account_id, owner_playthrough_id, creation_epoch, game_id, state,
			offered_blob, offered_sha256, offered_preview_json, offered_species, offered_gender, offered_level,
			wanted_species, wanted_gender, wanted_min_level, wanted_max_level,
			trainer_name, avatar_id, language, country, region, report_ref, created_at, offered_requirements_json, seller_capabilities_json)
		 SELECT ?, owner_account_id, owner_playthrough_id, creation_epoch, game_id, 'open',
			offered_blob, offered_sha256, offered_preview_json, offered_species, offered_gender, offered_level,
			wanted_species, wanted_gender, wanted_min_level, wanted_max_level,
			trainer_name, avatar_id, language, country, region, report_ref, created_at, offered_requirements_json, seller_capabilities_json
		 FROM gts_listings WHERE id = ?`, uuidpkg.New().String(), listingID); err == nil {
		t.Error("second outstanding listing row unexpectedly succeeded")
	}
}

func FuzzGTSDepositEnvelope(f *testing.F) {
	seeds := []string{
		`{}`,
		`{"operation_id":"x"}`,
		`{"mon":{"preview":{}}}`,
		`{"operation_id":"a","operation_id":"b"}`,
		``,
		`null`,
		`{"trade_seq":"01"}`,
	}
	for _, seed := range seeds {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		var req gtsDepositRequest
		if err := decodeJSONBytes([]byte(input), &req); err != nil {
			return
		}
		if _, err := validateGTSCommon(req.gtsCommonRequest); err != nil {
			return
		}
		if _, _, _, _, err := validateGTSMonFull(req.Mon); err != nil {
			return
		}
		if _, err := validateGTSWanted(req.Wanted); err != nil {
			return
		}
		if _, err := validateCapabilitySet(req.SupportedCapabilities, maxCapabilities); err != nil {
			return
		}
		if _, err := validatePublicTrainerProfileInput(req.Profile); err != nil {
			return
		}
	})
}

// TestGTSQualifiedDepositValidation pins the qualified envelope
// shapes below the scenario layer: a visible non-base namespace
// must be declared in the record requirements, base sentinels are
// field-scoped, malformed sets are 400, and an admitted-set miss
// is 409 with no listing or head movement. An unknown vocabulary
// label is admitted as a claim when explicitly supported.
func TestGTSQualifiedDepositValidation(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	seller := mustCreateAccount(t, h, "QualValidSeller", "qual-valid-seller-phone")
	baseWanted := qualifiedGTSWanted("gen4", "133", "any", 5, 50)
	gen5Mon := qualifiedGTSMonSpec{label: "valid-gen5", speciesNS: "species.gen5@1", speciesID: "494", required: []string{"species.gen5@1"}}

	cases := []struct {
		name      string
		spec      qualifiedGTSMonSpec
		wanted    map[string]any
		supported []string
		mutate    func(obj map[string]any)
		want      int
		code      string
	}{
		{
			name:      "species namespace omitted from requirements",
			spec:      qualifiedGTSMonSpec{label: "omit-species", speciesNS: "species.gen5@1", speciesID: "494"},
			supported: []string{"species.gen5@1"}, want: http.StatusBadRequest,
		},
		{
			name:      "form namespace omitted from requirements",
			spec:      qualifiedGTSMonSpec{label: "omit-form", speciesNS: "gen4", speciesID: "25", formNS: "species.gen5@1", formID: "1"},
			supported: []string{"species.gen5@1"}, want: http.StatusBadRequest,
		},
		{
			name:      "held item namespace omitted from requirements",
			spec:      qualifiedGTSMonSpec{label: "omit-held", speciesNS: "gen4", speciesID: "25", heldNS: "moves.gen5@1", heldID: "7"},
			supported: []string{"moves.gen5@1"}, want: http.StatusBadRequest,
		},
		{
			name:      "non-base zero species token",
			spec:      qualifiedGTSMonSpec{label: "zero-nonbase", speciesNS: "species.gen5@1", speciesID: "0", required: []string{"species.gen5@1"}},
			supported: []string{"species.gen5@1"}, want: http.StatusBadRequest,
		},
		{
			name:      "base species zero is not a sentinel",
			spec:      qualifiedGTSMonSpec{label: "zero-base-species", speciesNS: "gen4", speciesID: "0"},
			supported: nil, want: http.StatusBadRequest,
		},
		{
			name:      "base form above sentinel range",
			spec:      qualifiedGTSMonSpec{label: "form-32", speciesNS: "gen4", speciesID: "25", formNS: "gen4", formID: "32"},
			supported: nil, want: http.StatusBadRequest,
		},
		{
			name:      "base held item above range",
			spec:      qualifiedGTSMonSpec{label: "held-65536", speciesNS: "gen4", speciesID: "25", heldNS: "gen4", heldID: "65536"},
			supported: nil, want: http.StatusBadRequest,
		},
		{
			name: "requirements missing",
			spec: gen5Mon, supported: []string{"species.gen5@1"}, want: http.StatusBadRequest,
			mutate: func(obj map[string]any) { delete(obj["mon"].(map[string]any), "required_capabilities") },
		},
		{
			name: "requirements unsorted",
			spec: gen5Mon, supported: []string{"species.gen5@1", "species.gen9@1"}, want: http.StatusBadRequest,
			mutate: func(obj map[string]any) {
				obj["mon"].(map[string]any)["required_capabilities"] = []string{"species.gen9@1", "species.gen5@1"}
			},
		},
		{
			name: "supported set missing",
			spec: gen5Mon, supported: []string{"species.gen5@1"}, want: http.StatusBadRequest,
			mutate: func(obj map[string]any) { delete(obj, "supported_capabilities") },
		},
		{
			name: "supported set unsorted",
			spec: gen5Mon, supported: []string{"species.gen5@1"}, want: http.StatusBadRequest,
			mutate: func(obj map[string]any) {
				obj["supported_capabilities"] = []string{"species.gen9@1", "species.gen5@1"}
			},
		},
		{
			name:      "wanted namespace outside supported set",
			spec:      qualifiedGTSMonSpec{label: "wanted-ns", speciesNS: "gen4", speciesID: "25"},
			wanted:    qualifiedGTSWanted("species.gen9@1", "133", "any", 5, 50),
			supported: nil, want: http.StatusConflict, code: "content_capability_incompatible",
		},
		{
			name: "outgoing requirements outside supported set",
			spec: gen5Mon, supported: nil, want: http.StatusConflict, code: "content_capability_incompatible",
		},
	}
	for _, tc := range cases {
		pt := uuidpkg.New().String()
		gtsPreflightPlaythrough(t, h, seller.DeviceToken, pt)
		op := uuidpkg.New().String()
		wanted := tc.wanted
		if wanted == nil {
			wanted = baseWanted
		}
		body := qualifiedGTSDepositBody(t, h, pt, uuidpkg.New().String(), op, "0", "QualValidSeller", tc.spec.wire(), wanted, tc.supported)
		if tc.mutate != nil {
			var obj map[string]any
			decodeInto(t, body, &obj)
			tc.mutate(obj)
			encoded, err := json.Marshal(obj)
			if err != nil {
				t.Fatal(err)
			}
			body = encoded
		}
		status, data := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", body, op)
		if status != tc.want {
			t.Errorf("%s: status = %d, want %d (body: %s)", tc.name, status, tc.want, data)
			continue
		}
		if tc.code != "" && errorBodyOf(t, data).Code != tc.code {
			t.Errorf("%s: code = %q, want %q", tc.name, errorBodyOf(t, data).Code, tc.code)
		}
		if head := gtsHeadSeq(t, h, seller.AccountID, pt); head != 0 {
			t.Errorf("%s: head = %d, want 0 (refusal is atomic)", tc.name, head)
		}
	}

	// An unknown vocabulary is admitted when the record declares
	// it and the seller supports it; the public projections carry
	// the lists and never the blob or any private identifier.
	unknown := qualifiedGTSMonSpec{label: "unknown-label", speciesNS: "unknown.modpack@9", speciesID: "7", required: []string{"unknown.modpack@9"}}
	pt := uuidpkg.New().String()
	listingID := uuidpkg.New().String()
	op := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, seller.DeviceToken, pt)
	body := qualifiedGTSDepositBody(t, h, pt, listingID, op, "0", "QualValidSeller", unknown.wire(), baseWanted, []string{"unknown.modpack@9"})
	status, data := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", body, op)
	expectStatus(t, "deposit unknown-label record", status, http.StatusCreated, data)
	assertGTSMonWire(t, "deposit unknown-label", gtsOutcomeOf(t, data), "outgoing", unknown)
	// Exact replay returns the stored decision; the same
	// operation identity with a different support set conflicts.
	status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", body, op)
	expectStatus(t, "exact unknown-label deposit replay", status, http.StatusOK, data)
	tampered := qualifiedGTSDepositBody(t, h, pt, listingID, op, "0", "QualValidSeller", unknown.wire(), baseWanted, nil)
	status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", tampered, op)
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "idempotency_conflict" {
		t.Fatalf("same operation with different support set = %d (%s), want 409 idempotency_conflict", status, data)
	}
	if head := gtsHeadSeq(t, h, seller.AccountID, pt); head != 1 {
		t.Fatalf("head after tampered replay = %d, want 1", head)
	}
	buyer := mustCreateAccount(t, h, "QualValidBuyer", "qual-valid-buyer-phone")
	_, searchData, listings := gtsSearchListings(t, h, buyer.DeviceToken, qualifiedGTSQuery("unknown.modpack@9:7", []string{"unknown.modpack@9"}, true))
	if gtsFindListing(listings, listingID) == nil {
		t.Fatalf("unknown-label listing not discoverable: %s", searchData)
	}
	_, _, detail := onlineDo(t, h, http.MethodGet, "/v1/gts/listings/"+listingID, nil, readHeaders(buyer.DeviceToken))
	for name, payload := range map[string][]byte{"search": searchData, "detail": detail} {
		for _, banned := range []string{seller.AccountID, seller.DeviceID, pt, "account_id", "device_id", "playthrough_id", unknown.wire()["mon_base64"].(string)} {
			if strings.Contains(string(payload), banned) {
				t.Errorf("public %s leaks %q", name, banned)
			}
		}
	}
}

// TestGTSExchangeReserveRollback proves the added sidecar growth
// is charged inside the exchange transaction: at an exhausted
// reserve the exchange refuses with no operation row, no head
// movement, and the listing still open; restoring the reserve
// admits the identical request.
func TestGTSExchangeReserveRollback(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	seller := mustCreateAccount(t, h, "ReserveSeller", "reserve-seller-phone")
	buyer := mustCreateAccount(t, h, "ReserveBuyer", "reserve-buyer-phone")
	sellerPT := uuidpkg.New().String()
	listingID := uuidpkg.New().String()
	offered := gtsTestMon{label: "reserve-offered", species: 25, level: 10, gender: "male"}
	gtsMustDeposit(t, h, seller.DeviceToken, sellerPT, listingID, uuidpkg.New().String(), "0", "ReserveSeller",
		offered, gtsWanted(133, "any", 5, 50))
	buyerPT := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, buyer.DeviceToken, buyerPT)
	buyerMon := gtsTestMon{label: "reserve-bought", species: 133, level: 20, gender: "female"}
	exchangeOp := uuidpkg.New().String()
	body := gtsExchangeBody(t, h, buyerPT, exchangeOp, "0", buyerMon, offered)

	h.srv.freeSpace = func() (int64, error) { return 0, nil }
	status, data := gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/listings/"+listingID+"/exchange", body, exchangeOp)
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "quota_exceeded" {
		t.Fatalf("exchange at exhausted reserve = %d (%s), want 409 quota_exceeded", status, data)
	}
	if head := gtsHeadSeq(t, h, buyer.AccountID, buyerPT); head != 0 {
		t.Fatalf("buyer head after reserve refusal = %d, want 0", head)
	}
	_, _, listings := gtsSearchListings(t, h, buyer.DeviceToken, "species=gen4:25&capabilities=")
	if gtsFindListing(listings, listingID) == nil {
		t.Fatalf("listing vanished after reserve-refused exchange: %v", listings)
	}
	h.srv.freeSpace = nil
	status, data = gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/listings/"+listingID+"/exchange", body, exchangeOp)
	expectStatus(t, "identical exchange after reserve restored", status, http.StatusCreated, data)
	if head := gtsHeadSeq(t, h, buyer.AccountID, buyerPT); head != 1 {
		t.Fatalf("buyer head after exchange = %d, want 1", head)
	}
}
