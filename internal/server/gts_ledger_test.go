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
	wanted := gtsWantedWire{Species: 133, Gender: "any", MinLevel: 10, MaxLevel: 20}
	cases := []struct {
		name    string
		wanted  gtsWantedWire
		preview gtsPreviewWire
		want    bool
	}{
		{"in band any gender", wanted, gtsPreviewWire{Species: 133, Level: 10, Gender: "female"}, true},
		{"upper bound inclusive", wanted, gtsPreviewWire{Species: 133, Level: 20, Gender: "male"}, true},
		{"below band", wanted, gtsPreviewWire{Species: 133, Level: 9, Gender: "male"}, false},
		{"above band", wanted, gtsPreviewWire{Species: 133, Level: 21, Gender: "male"}, false},
		{"wrong species", wanted, gtsPreviewWire{Species: 132, Level: 15, Gender: "male"}, false},
		{
			"requested gender matches",
			gtsWantedWire{Species: 133, Gender: "male", MinLevel: 1, MaxLevel: 100},
			gtsPreviewWire{Species: 133, Level: 50, Gender: "male"},
			true,
		},
		{
			"requested gender differs",
			gtsWantedWire{Species: 133, Gender: "male", MinLevel: 1, MaxLevel: 100},
			gtsPreviewWire{Species: 133, Level: 50, Gender: "female"},
			false,
		},
		{
			"explicit genderless request",
			gtsWantedWire{Species: 133, Gender: "genderless", MinLevel: 1, MaxLevel: 100},
			gtsPreviewWire{Species: 133, Level: 50, Gender: "genderless"},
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
			obj["mon"].(map[string]any)["preview"].(map[string]any)["species"] = 0
		}},
		{"preview species too high", func(obj map[string]any) {
			obj["mon"].(map[string]any)["preview"].(map[string]any)["species"] = 494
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
			trainer_name, avatar_id, language, country, region, report_ref, created_at)
		 SELECT ?, owner_account_id, owner_playthrough_id, creation_epoch, game_id, 'open',
			offered_blob, offered_sha256, offered_preview_json, offered_species, offered_gender, offered_level,
			wanted_species, wanted_gender, wanted_min_level, wanted_max_level,
			trainer_name, avatar_id, language, country, region, report_ref, created_at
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
		if _, err := validatePublicTrainerProfileInput(req.Profile); err != nil {
			return
		}
	})
}
