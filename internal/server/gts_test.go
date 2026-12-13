package server

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Asynchronous exchange scenarios over real HTTP against a real
// disk database. Every client is a synthetic account driving the
// production server on a loopback listener; the record bytes are
// synthetic opaque blobs under the shared record schema, and the
// typed previews are client-asserted projections the server
// checks structurally.

var gtsReportRefPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

type gtsTestMon struct {
	label   string
	species int
	level   int
	gender  string
}

func gtsMonRaw(m gtsTestMon) []byte {
	return []byte("synthetic-mon\x00" + m.label + "\x00gts-record")
}

func gtsMonB64(m gtsTestMon) string {
	return base64.StdEncoding.EncodeToString(gtsMonRaw(m))
}

func gtsMonSHA(m gtsTestMon) string {
	return sha256Hex(gtsMonRaw(m))
}

func (m gtsTestMon) wire() map[string]any {
	return map[string]any{
		"mon_schema": tradeMonSchema,
		"mon_base64": gtsMonB64(m),
		"sha256":     gtsMonSHA(m),
		"preview": map[string]any{
			"species":   qualifiedRefMap("gen4", strconv.Itoa(m.species)),
			"form":      qualifiedRefMap("gen4", "0"),
			"level":     m.level,
			"gender":    m.gender,
			"shiny":     false,
			"is_egg":    false,
			"nickname":  "Nick-" + m.label,
			"ot_name":   "Ot " + m.label,
			"held_item": qualifiedRefMap("gen4", "0"),
		},
		"required_capabilities": []string{},
	}
}

func gtsProfile(trainer string) map[string]any {
	return map[string]any{
		"game_id":      "heartgold",
		"trainer_name": trainer,
		"avatar_id":    "avatar-01",
		"language":     "eng",
		"country":      1,
		"region":       2,
	}
}

func gtsWanted(species int, gender string, minLevel, maxLevel int) map[string]any {
	return map[string]any{
		"species":   qualifiedRefMap("gen4", strconv.Itoa(species)),
		"gender":    gender,
		"min_level": minLevel,
		"max_level": maxLevel,
	}
}

func gtsCommon(h *svcHandle, playthroughID, operationID, tradeSeq, label string) map[string]any {
	return map[string]any{
		"operation_id":       operationID,
		"creation_epoch":     h.epoch,
		"playthrough_id":     playthroughID,
		"trade_seq":          tradeSeq,
		"attempt_generation": "0",
		"local_save_sha256":  sha256Hex([]byte("gts-local-" + label)),
	}
}

// gtsWithAttemptGeneration rewrites the attempt_generation of
// an already-encoded body, preserving every other byte-level
// field, for journaling a fresh attempt after a cancel bumped
// the playthrough generation.
func gtsWithAttemptGeneration(t *testing.T, body []byte, generation string) []byte {
	t.Helper()
	var decoded map[string]any
	decodeInto(t, body, &decoded)
	decoded["attempt_generation"] = generation
	encoded, err := json.Marshal(decoded)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func gtsDepositBody(t *testing.T, h *svcHandle, playthroughID, listingID, operationID, tradeSeq, trainer string, mon gtsTestMon, wanted map[string]any) []byte {
	t.Helper()
	body := gtsCommon(h, playthroughID, operationID, tradeSeq, "deposit-"+listingID)
	body["listing_id"] = listingID
	body["game_id"] = "heartgold"
	body["profile"] = gtsProfile(trainer)
	body["mon"] = mon.wire()
	body["wanted"] = wanted
	body["supported_capabilities"] = []string{}
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func gtsDepositBodyWithMon(t *testing.T, h *svcHandle, playthroughID, listingID, operationID, tradeSeq, trainer string, mon map[string]any, wanted map[string]any) []byte {
	t.Helper()
	body := gtsCommon(h, playthroughID, operationID, tradeSeq, "deposit-"+listingID)
	body["listing_id"] = listingID
	body["game_id"] = "heartgold"
	body["profile"] = gtsProfile(trainer)
	body["mon"] = mon
	body["wanted"] = wanted
	body["supported_capabilities"] = []string{}
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// gtsBigMon builds one record near the shared record-size bound
// so budget-fill deposits charge materially against storage.
func gtsBigMon(attempt int) map[string]any {
	raw := make([]byte, 8192)
	for i := range raw {
		raw[i] = byte('a' + (i+attempt)%26)
	}
	return map[string]any{
		"mon_schema": tradeMonSchema,
		"mon_base64": base64.StdEncoding.EncodeToString(raw),
		"sha256":     sha256Hex(raw),
		"preview": map[string]any{
			"species":   qualifiedRefMap("gen4", strconv.Itoa(200+attempt)),
			"form":      qualifiedRefMap("gen4", "0"),
			"level":     10,
			"gender":    "male",
			"shiny":     false,
			"is_egg":    false,
			"nickname":  "Fill",
			"ot_name":   "QuotaSeller",
			"held_item": qualifiedRefMap("gen4", "0"),
		},
		"required_capabilities": []string{},
	}
}

func gtsExchangeBody(t *testing.T, h *svcHandle, playthroughID, operationID, tradeSeq string, mon, offered gtsTestMon) []byte {
	t.Helper()
	return gtsExchangeBodyWithDigest(t, h, playthroughID, operationID, tradeSeq, mon, gtsMonSHA(offered))
}

func gtsExchangeBodyWithDigest(t *testing.T, h *svcHandle, playthroughID, operationID, tradeSeq string, mon gtsTestMon, offeredSHA string) []byte {
	t.Helper()
	body := gtsCommon(h, playthroughID, operationID, tradeSeq, "exchange-"+operationID)
	body["mon"] = mon.wire()
	body["supported_capabilities"] = []string{}
	body["offered_sha256"] = offeredSHA
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func gtsSimpleBody(t *testing.T, h *svcHandle, playthroughID, operationID, tradeSeq string) []byte {
	t.Helper()
	body := gtsCommon(h, playthroughID, operationID, tradeSeq, "simple-"+operationID)
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func gtsDoOp(t *testing.T, h *svcHandle, token, path string, body []byte, operationID string) (int, []byte) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodPost, path, body, mutationHeaders(token, h.epoch, operationID))
	return status, data
}

func gtsDoOpRaw(h *svcHandle, token, path string, body []byte, operationID string) (int, []byte) {
	status, _, data, err := h.doRaw(http.MethodPost, path, body, mutationHeaders(token, h.epoch, operationID))
	if err != nil {
		return 0, []byte(err.Error())
	}
	return status, data
}

func gtsShallowStr(obj map[string]any, keys ...string) string {
	for _, key := range keys {
		value, ok := obj[key]
		if !ok || value == nil {
			continue
		}
		switch v := value.(type) {
		case string:
			return v
		case float64:
			return strconv.FormatInt(int64(v), 10)
		case bool:
			return strconv.FormatBool(v)
		}
	}
	return ""
}

func gtsNestedMap(obj map[string]any, keys ...string) map[string]any {
	for _, key := range keys {
		if nested, ok := obj[key].(map[string]any); ok {
			return nested
		}
	}
	return nil
}

// gtsOutcomeOf unwraps the immutable operation decision whether
// the handler returns it at the top level or under an outcome
// member.
func gtsOutcomeOf(t *testing.T, data []byte) map[string]any {
	t.Helper()
	obj := giftDecodeObject(t, data)
	if _, has := obj["operation_id"]; has {
		return obj
	}
	if nested := gtsNestedMap(obj, "outcome", "decision", "receipt", "operation"); nested != nil {
		return nested
	}
	return obj
}

func gtsMonOf(t *testing.T, outcome map[string]any, key string) map[string]any {
	t.Helper()
	value, ok := outcome[key]
	if !ok || value == nil {
		t.Fatalf("outcome carries no %q record: %v", key, outcome)
	}
	mon, isMap := value.(map[string]any)
	if !isMap {
		t.Fatalf("outcome %q is not a record object: %v", key, value)
	}
	if nested := gtsNestedMap(mon, "mon"); nested != nil {
		return nested
	}
	return mon
}

func gtsAssertMon(t *testing.T, what string, outcome map[string]any, key string, want gtsTestMon) {
	t.Helper()
	mon := gtsMonOf(t, outcome, key)
	if got := gtsShallowStr(mon, "mon_base64"); got != gtsMonB64(want) {
		t.Errorf("%s %s mon_base64 mismatch: got %q want %q", what, key, got, gtsMonB64(want))
	}
	if got := gtsShallowStr(mon, "sha256"); got != gtsMonSHA(want) {
		t.Errorf("%s %s sha256 = %q, want %q", what, key, got, gtsMonSHA(want))
	}
	if schema := gtsShallowStr(mon, "mon_schema"); schema != tradeMonSchema {
		t.Errorf("%s %s mon_schema = %q, want %q", what, key, schema, tradeMonSchema)
	}
}

func gtsHeadSeq(t *testing.T, h *svcHandle, accountID, playthroughID string) int64 {
	t.Helper()
	var seq sql.NullInt64
	err := h.db.QueryRowContext(context.Background(),
		"SELECT trade_seq FROM playthroughs WHERE account_id = ? AND playthrough_id = ?",
		accountID, playthroughID).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return seq.Int64
}

// gtsPreflightPlaythrough registers (idempotently) and reads
// the playthrough identity through the public endpoint a
// client uses before escrow: it returns the coherent trade
// head, attempt generation, and recovery epoch.
func gtsPreflightPlaythrough(t *testing.T, h *svcHandle, token, playthroughID string) map[string]any {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodPost, "/v1/playthroughs/"+playthroughID+"/online-state", []byte(`{}`), mutationHeaders(token, h.epoch, randomKey(t)))
	expectStatus(t, "preflight playthrough", status, http.StatusOK, data)
	return giftDecodeObject(t, data)
}

func gtsOnlineState(t *testing.T, h *svcHandle, token, playthroughID string) map[string]any {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodGet, "/v1/playthroughs/"+playthroughID+"/online-state", nil, readHeaders(token))
	expectStatus(t, "read online state", status, http.StatusOK, data)
	return giftDecodeObject(t, data)
}

func gtsAssertOnlineHead(t *testing.T, h *svcHandle, token, playthroughID, wantSeq string) map[string]any {
	t.Helper()
	state := gtsOnlineState(t, h, token, playthroughID)
	if got := gtsShallowStr(state, "trade_seq"); got != wantSeq {
		t.Fatalf("online trade_seq = %q, want %q (state: %v)", got, wantSeq, state)
	}
	if active := state["active_trade_id"]; active != nil {
		// A durable listing never reserves the synchronous slot.
		if text, isStr := active.(string); isStr && text != "" {
			t.Fatalf("active_trade_id = %q while no synchronous exchange is pending", text)
		}
	}
	return state
}

func gtsSearchListings(t *testing.T, h *svcHandle, token, query string) (int, []byte, []map[string]any) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodGet, "/v1/gts/listings?"+query, nil, readHeaders(token))
	if status != http.StatusOK {
		return status, data, nil
	}
	obj := giftDecodeObject(t, data)
	for _, key := range []string{"listings", "items", "entries", "results"} {
		if arr, ok := obj[key].([]any); ok {
			out := make([]map[string]any, 0, len(arr))
			for _, item := range arr {
				if entry, isMap := item.(map[string]any); isMap {
					out = append(out, entry)
				}
			}
			return status, data, out
		}
	}
	t.Fatalf("search response carries no listing array: %.400s", data)
	return status, data, nil
}

func gtsFindListing(listings []map[string]any, listingID string) map[string]any {
	for _, listing := range listings {
		if gtsShallowStr(listing, "listing_id", "id") == listingID {
			return listing
		}
	}
	return nil
}

func gtsPreviewOf(listing map[string]any) map[string]any {
	if preview := gtsNestedMap(listing, "preview", "mon_preview", "offered_preview"); preview != nil {
		return preview
	}
	if mon := gtsNestedMap(listing, "mon", "offered", "offered_mon"); mon != nil {
		if preview := gtsNestedMap(mon, "preview"); preview != nil {
			return preview
		}
		if _, has := mon["species"]; has {
			return mon
		}
	}
	if _, has := listing["species"]; has {
		return listing
	}
	return nil
}

func gtsOwnListing(t *testing.T, h *svcHandle, token, playthroughID string) (map[string]any, bool) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodGet, "/v1/playthroughs/"+playthroughID+"/gts", nil, readHeaders(token))
	if status == http.StatusNotFound {
		return nil, false
	}
	expectStatus(t, "read own listing status", status, http.StatusOK, data)
	obj := giftDecodeObject(t, data)
	if nested := gtsNestedMap(obj, "listing", "gts", "current_listing"); nested != nil {
		return nested, true
	}
	if value, present := obj["listing"]; present && value == nil {
		return nil, false
	}
	if gtsShallowStr(obj, "listing_id", "id") != "" || gtsShallowStr(obj, "state") != "" {
		return obj, true
	}
	if nested := gtsNestedMap(obj, "gts_state"); nested != nil {
		return nested, true
	}
	return nil, false
}

func gtsGetOperation(t *testing.T, h *svcHandle, token, operationID string) (int, []byte) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodGet, "/v1/gts/operations/"+operationID, nil, readHeaders(token))
	return status, data
}

func gtsMustDeposit(t *testing.T, h *svcHandle, token, playthroughID, listingID, operationID, tradeSeq, trainer string, mon gtsTestMon, wanted map[string]any) []byte {
	t.Helper()
	// Identity admission precedes escrow: the public preflight
	// is idempotent, so fixtures deposit only against an
	// admitted playthrough.
	gtsPreflightPlaythrough(t, h, token, playthroughID)
	body := gtsDepositBody(t, h, playthroughID, listingID, operationID, tradeSeq, trainer, mon, wanted)
	status, data := gtsDoOp(t, h, token, "/v1/gts/listings", body, operationID)
	expectStatus(t, "deposit listing", status, http.StatusCreated, data)
	outcome := gtsOutcomeOf(t, data)
	if got := gtsShallowStr(outcome, "operation_id"); got != operationID {
		t.Fatalf("deposit operation_id = %q, want %q (outcome: %v)", got, operationID, outcome)
	}
	if got := gtsShallowStr(outcome, "listing_id", "id"); got != listingID {
		t.Fatalf("deposit listing_id = %q, want %q", got, listingID)
	}
	resulting := gtsShallowStr(outcome, "resulting_trade_seq", "trade_seq")
	wantResulting := strconv.FormatInt(mustParseDecimalForGTS(t, tradeSeq)+1, 10)
	if resulting != wantResulting {
		t.Fatalf("deposit resulting sequence = %q, want %q (outcome: %v)", resulting, wantResulting, outcome)
	}
	return data
}

func mustParseDecimalForGTS(t *testing.T, value string) int64 {
	t.Helper()
	parsed, ok := parseDecimalString(value)
	if !ok {
		t.Fatalf("sequence %q is not canonical decimal", value)
	}
	return parsed
}

func gtsAppliedBody(t *testing.T, outcome map[string]any, resultingSeq, resultingSaveSHA string) []byte {
	t.Helper()
	decision := gtsShallowStr(outcome, "decision_sha256", "decision_digest")
	if decision == "" {
		t.Fatalf("outcome carries no decision digest: %v", outcome)
	}
	body, err := json.Marshal(map[string]string{
		"decision_sha256":             decision,
		"trade_seq":                   resultingSeq,
		"resulting_local_save_sha256": resultingSaveSHA,
	})
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestGTSOfflineDepositSearchExchangeAndClaim(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	seller := mustCreateAccount(t, h, "GtsSeller", "gts-seller-phone")
	buyer := mustCreateAccount(t, h, "GtsBuyer", "gts-buyer-phone")
	sellerPT := uuidpkg.New().String()
	buyerPT := uuidpkg.New().String()

	// The capability is advertised only with the feature.
	status, _, data := onlineDo(t, h, http.MethodGet, "/v1/info", nil, nil)
	expectStatus(t, "read server info", status, http.StatusOK, data)
	var info struct {
		Features []string `json:"features"`
	}
	decodeInto(t, data, &info)
	featureListed := false
	for _, feature := range info.Features {
		if feature == "gts" {
			featureListed = true
		}
	}
	if !featureListed {
		t.Fatalf("info features = %v, want the asynchronous exchange feature listed", info.Features)
	}

	offered := gtsTestMon{label: "seller-mon", species: 25, level: 10, gender: "male"}
	wanted := gtsWanted(133, "any", 5, 50)
	listingID := uuidpkg.New().String()
	depositOp := uuidpkg.New().String()

	gtsPreflightPlaythrough(t, h, seller.DeviceToken, sellerPT)
	depositBody := gtsDepositBody(t, h, sellerPT, listingID, depositOp, "0", "SellerTrainer", offered, wanted)
	status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", depositBody, depositOp)
	expectStatus(t, "deposit without any cloud save", status, http.StatusCreated, data)
	depositOutcome := gtsOutcomeOf(t, data)
	if got := gtsShallowStr(depositOutcome, "kind"); got != "gts_deposit" && got != "deposit" {
		t.Errorf("deposit kind = %q, want a deposit kind", got)
	}
	if got := gtsShallowStr(depositOutcome, "playthrough_id"); got != sellerPT {
		t.Errorf("deposit playthrough_id = %q, want %q", got, sellerPT)
	}
	gtsAssertMon(t, "deposit", depositOutcome, "outgoing", offered)
	if incoming, present := depositOutcome["incoming"]; present && incoming != nil {
		t.Errorf("deposit incoming = %v, want null (nothing received yet)", incoming)
	}
	gtsAssertOnlineHead(t, h, seller.DeviceToken, sellerPT, "1")
	if st, _, _ := h.do(t, http.MethodGet, "/v1/saves/"+sellerPT, nil, readHeaders(seller.DeviceToken)); st != http.StatusNotFound {
		t.Errorf("cloud save after deposit = %d, want 404 (deposit creates no bytes)", st)
	}
	// A second simultaneous listing on the same playthrough is
	// refused without moving the head.
	secondOp := uuidpkg.New().String()
	secondBody := gtsDepositBody(t, h, sellerPT, uuidpkg.New().String(), secondOp, "1", "SellerTrainer",
		gtsTestMon{label: "second-mon", species: 16, level: 3, gender: "female"}, wanted)
	if st, d := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", secondBody, secondOp); st != http.StatusConflict || errorBodyOf(t, d).Code != "gts_deposit_exists" {
		t.Errorf("second open deposit = %d (%s), want 409 gts_deposit_exists", st, d)
	}
	if head := gtsHeadSeq(t, h, seller.AccountID, sellerPT); head != 1 {
		t.Fatalf("seller head after refused second deposit = %d, want 1", head)
	}

	own, found := gtsOwnListing(t, h, seller.DeviceToken, sellerPT)
	if !found || gtsShallowStr(own, "listing_id", "id") != listingID || gtsShallowStr(own, "state") != "open" {
		t.Fatalf("own listing after deposit = %v found=%v, want the open listing", own, found)
	}
	// Restart survival of the listing, head, and exact outcome is
	// proven canonically in TestGTSRecoveryRestartRestoreAndFence.

	// Public search matches on species, gender, level band, and
	// region, and never carries the record bytes.
	searchStatus, searchData, listings := gtsSearchListings(t, h, buyer.DeviceToken,
		"species=gen4:25&capabilities=&gender=male&min_level=5&max_level=20&country=1&region=2&limit=10")
	expectStatus(t, "search deposited species", searchStatus, http.StatusOK, searchData)
	foundListing := gtsFindListing(listings, listingID)
	if foundListing == nil {
		t.Fatalf("search did not return listing %s: %s", listingID, searchData)
	}
	if strings.Contains(string(searchData), gtsMonB64(offered)) {
		t.Errorf("public search leaks the full record bytes")
	}
	preview := gtsPreviewOf(foundListing)
	if preview == nil {
		t.Fatalf("public listing carries no preview: %v", foundListing)
	}
	assertGTSQualifiedRef(t, "preview species", preview["species"], "gen4", "25")
	if got := gtsShallowStr(preview, "nickname"); !strings.Contains(got, "seller-mon") {
		t.Errorf("preview nickname = %q, want the deposited nickname preserved", got)
	}
	profile := gtsNestedMap(foundListing, "profile")
	if profile == nil {
		t.Fatalf("public listing carries no profile: %v", foundListing)
	}
	if got := gtsShallowStr(profile, "trainer_name"); got != "SellerTrainer" {
		t.Errorf("profile trainer_name = %q, want SellerTrainer", got)
	}
	reportRef := gtsShallowStr(profile, "report_ref")
	if !gtsReportRefPattern.MatchString(reportRef) {
		t.Errorf("profile report_ref = %q, want 32 lowercase hex characters", reportRef)
	}
	if reportRef == seller.AccountID {
		t.Errorf("profile report_ref exposes the account identity")
	}
	// Non-matching filters and malformed queries behave.
	for query, want := range map[string]int{
		"species=gen4:26&capabilities=":               http.StatusOK,
		"species=gen4:25&capabilities=&gender=female": http.StatusOK,
		"species=gen4:25&capabilities=&min_level=11":  http.StatusOK,
		"species=gen4:25&capabilities=&country=9":     http.StatusOK,
		"gender=male":                                             http.StatusBadRequest,
		"species=gen4:0&capabilities=":                            http.StatusBadRequest,
		"species=gen4:494&capabilities=":                          http.StatusBadRequest,
		"species=gen4:25&capabilities=&limit=0":                   http.StatusBadRequest,
		"species=gen4:25&capabilities=&limit=21":                  http.StatusBadRequest,
		"species=gen4:25&capabilities=&cursor=not-a-cursor":       http.StatusBadRequest,
		"species=gen4:25&capabilities=&min_level=0":               http.StatusBadRequest,
		"species=gen4:25&capabilities=&min_level=90&max_level=40": http.StatusBadRequest,
		"species=gen4:25&capabilities=&unknown_param=1":           http.StatusBadRequest,
	} {
		st, d, foundListings := gtsSearchListings(t, h, buyer.DeviceToken, query)
		if st != want {
			t.Errorf("search %q = %d, want %d (body: %s)", query, st, want, d)
			continue
		}
		if want == http.StatusOK && gtsFindListing(foundListings, listingID) != nil && !strings.HasPrefix(query, "species=gen4:25&capabilities=&min_level=5") && query != "species=gen4:25&capabilities=&gender=male&min_level=5&max_level=20&country=1&region=2&limit=10" {
			// Several empty-result queries above must stay empty.
			switch query {
			case "species=gen4:26&capabilities=", "species=gen4:25&capabilities=&gender=female", "species=gen4:25&capabilities=&min_level=11", "species=gen4:25&capabilities=&country=9":
				t.Errorf("search %q unexpectedly returned the listing", query)
			}
		}
	}
	// Public detail is preview-only as well.
	pubStatus, _, pubData := onlineDo(t, h, http.MethodGet, "/v1/gts/listings/"+listingID, nil, readHeaders(buyer.DeviceToken))
	expectStatus(t, "read public listing detail", pubStatus, http.StatusOK, pubData)
	if strings.Contains(string(pubData), gtsMonB64(offered)) {
		t.Errorf("public detail leaks the full record bytes")
	}
	pubObj := giftDecodeObject(t, pubData)
	pubListing := pubObj
	if nested := gtsNestedMap(pubObj, "listing"); nested != nil {
		pubListing = nested
	}
	if gtsPreviewOf(pubListing) == nil {
		t.Errorf("public detail carries no preview: %v", pubListing)
	}

	// The buyer fulfils from an unsynced playthrough; the exact
	// offered digest binds the exchange to this listing. The
	// buyer learns the digest exclusively from the public
	// listing projections above (search and detail), never from
	// the seller's fixture bytes.
	gtsPreflightPlaythrough(t, h, buyer.DeviceToken, buyerPT)
	buyerMon := gtsTestMon{label: "buyer-mon", species: 133, level: 20, gender: "female"}
	exchangeOp := uuidpkg.New().String()
	offeredSHA := gtsShallowStr(foundListing, "offered_sha256")
	if offeredSHA == "" {
		t.Fatalf("public search listing carries no offered_sha256 commitment: %v", foundListing)
	}
	if detailSHA := gtsShallowStr(pubListing, "offered_sha256"); detailSHA != offeredSHA {
		t.Fatalf("public detail offered_sha256 = %q, want the search commitment %q", detailSHA, offeredSHA)
	}
	exchangeBody := gtsExchangeBodyWithDigest(t, h, buyerPT, exchangeOp, "0", buyerMon, offeredSHA)
	// A deliberately wrong commitment is refused and moves no head.
	wrongBody := gtsExchangeBodyWithDigest(t, h, buyerPT, exchangeOp, "0", buyerMon,
		"0000000000000000000000000000000000000000000000000000000000000000")
	if st, d := gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/listings/"+listingID+"/exchange", wrongBody, exchangeOp); st != http.StatusConflict || errorBodyOf(t, d).Code != "gts_listing_changed" {
		t.Fatalf("exchange with wrong offered digest = %d (%s), want 409 gts_listing_changed", st, d)
	}
	if head := gtsHeadSeq(t, h, buyer.AccountID, buyerPT); head != 0 {
		t.Fatalf("buyer head after wrong-digest exchange = %d, want 0", head)
	}
	status, data = gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/listings/"+listingID+"/exchange", exchangeBody, exchangeOp)
	expectStatus(t, "exchange from unsynced buyer playthrough", status, http.StatusCreated, data)
	exchangeOutcome := gtsOutcomeOf(t, data)
	if got := gtsShallowStr(exchangeOutcome, "resulting_trade_seq", "trade_seq"); got != "1" {
		t.Fatalf("exchange resulting sequence = %q, want 1", got)
	}
	gtsAssertMon(t, "exchange incoming", exchangeOutcome, "incoming", offered)
	gtsAssertMon(t, "exchange outgoing", exchangeOutcome, "outgoing", buyerMon)
	gtsAssertOnlineHead(t, h, buyer.DeviceToken, buyerPT, "1")
	// The seller head does not move at fulfilment: the outgoing
	// record was already removed locally at deposit.
	gtsAssertOnlineHead(t, h, seller.DeviceToken, sellerPT, "1")
	// The listing leaves public view once fulfilled.
	_, _, afterListings := gtsSearchListings(t, h, buyer.DeviceToken, "species=gen4:25&capabilities=")
	if gtsFindListing(afterListings, listingID) != nil {
		t.Errorf("fulfilled listing still appears in public search")
	}
	if st, _, _ := onlineDo(t, h, http.MethodGet, "/v1/gts/listings/"+listingID, nil, readHeaders(buyer.DeviceToken)); st != http.StatusNotFound {
		t.Errorf("public detail after fulfilment = %d, want 404", st)
	}
	// Exact exchange replay returns the same decision and moves
	// nothing.
	status, data = gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/listings/"+listingID+"/exchange", exchangeBody, exchangeOp)
	expectStatus(t, "exact exchange replay", status, http.StatusOK, data)
	if got := gtsOutcomeOf(t, data); gtsShallowStr(got, "resulting_trade_seq", "trade_seq") != "1" {
		t.Fatalf("exchange replay resulting sequence = %q, want 1", gtsShallowStr(got, "resulting_trade_seq", "trade_seq"))
	}
	if head := gtsHeadSeq(t, h, buyer.AccountID, buyerPT); head != 1 {
		t.Fatalf("buyer head after replay = %d, want 1", head)
	}

	// The seller returns, discovers the fulfilment through the
	// owner status, and claims the buyer's record.
	own, found = gtsOwnListing(t, h, seller.DeviceToken, sellerPT)
	if !found || gtsShallowStr(own, "state") != "fulfilled" {
		t.Fatalf("own listing after fulfilment = %v, want fulfilled", own)
	}
	claimOp := uuidpkg.New().String()
	claimBody := gtsSimpleBody(t, h, sellerPT, claimOp, "1")
	status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings/"+listingID+"/claim", claimBody, claimOp)
	expectStatus(t, "claim fulfilled listing", status, http.StatusCreated, data)
	claimOutcome := gtsOutcomeOf(t, data)
	if got := gtsShallowStr(claimOutcome, "resulting_trade_seq", "trade_seq"); got != "2" {
		t.Fatalf("claim resulting sequence = %q, want 2", got)
	}
	gtsAssertMon(t, "claim incoming", claimOutcome, "incoming", buyerMon)
	// The acknowledgement records local application only.
	appliedBody := gtsAppliedBody(t, claimOutcome, "2", sha256Hex([]byte("seller-applied-save")))
	status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/operations/"+claimOp+"/applied", appliedBody, uuidpkg.New().String())
	expectStatus(t, "acknowledge claim application", status, http.StatusOK, data)
	gtsAssertOnlineHead(t, h, seller.DeviceToken, sellerPT, "2")
	// A claim retry returns the same entitlement, never a second.
	status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings/"+listingID+"/claim", claimBody, claimOp)
	expectStatus(t, "exact claim replay", status, http.StatusOK, data)
	gtsAssertMon(t, "claim replay incoming", gtsOutcomeOf(t, data), "incoming", buyerMon)
	if head := gtsHeadSeq(t, h, seller.AccountID, sellerPT); head != 2 {
		t.Fatalf("seller head after claim replay = %d, want 2", head)
	}
	if st, _, _ := h.do(t, http.MethodGet, "/v1/saves/"+buyerPT, nil, readHeaders(buyer.DeviceToken)); st != http.StatusNotFound {
		t.Errorf("cloud save after exchange = %d, want 404 (exchange creates no bytes)", st)
	}

	// A maximum-size record is equally preview-only in public
	// projections: no escrow bytes in search or detail, while
	// the offered digest commitment stays public.
	bigRaw := []byte(strings.Repeat("escrow-payload-", 1024))
	bigMon := map[string]any{
		"mon_schema": tradeMonSchema,
		"mon_base64": base64.StdEncoding.EncodeToString(bigRaw),
		"sha256":     sha256Hex(bigRaw),
		"preview": map[string]any{
			"species": qualifiedRefMap("gen4", "25"), "form": qualifiedRefMap("gen4", "0"), "level": 10, "gender": "male", "shiny": false,
			"is_egg": false, "nickname": "PublicNick", "ot_name": "OtPublic", "held_item": qualifiedRefMap("gen4", "0"),
		},
		"required_capabilities": []string{},
	}
	bigPT := uuidpkg.New().String()
	bigListingID := uuidpkg.New().String()
	bigOpID := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, seller.DeviceToken, bigPT)
	bigBody := gtsDepositBodyWithMon(t, h, bigPT, bigListingID, bigOpID, "0", "BigSeller", bigMon, gtsWanted(133, "any", 5, 50))
	status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", bigBody, bigOpID)
	expectStatus(t, "deposit max-size record", status, http.StatusCreated, data)
	_, bigSearch, bigListings := gtsSearchListings(t, h, buyer.DeviceToken, "species=gen4:25&capabilities=&limit=10")
	if gtsFindListing(bigListings, bigListingID) == nil {
		t.Fatalf("max-size search did not return %s: %s", bigListingID, bigSearch)
	}
	if strings.Contains(string(bigSearch), bigMon["mon_base64"].(string)) {
		t.Error("public search leaks max-size record bytes")
	}
	status, _, bigDetail := onlineDo(t, h, http.MethodGet, "/v1/gts/listings/"+bigListingID, nil, readHeaders(buyer.DeviceToken))
	expectStatus(t, "read max-size public detail", status, http.StatusOK, bigDetail)
	if strings.Contains(string(bigDetail), bigMon["mon_base64"].(string)) {
		t.Error("public detail leaks max-size record bytes")
	}
	bigObj := giftDecodeObject(t, bigDetail)
	if nested := gtsNestedMap(bigObj, "listing"); nested != nil {
		bigObj = nested
	}
	if got := gtsShallowStr(bigObj, "offered_sha256"); got != sha256Hex(bigRaw) {
		t.Errorf("max-size detail offered_sha256 = %q, want %q", got, sha256Hex(bigRaw))
	}
}

func TestGTSAtomicMatchWithdrawAndReplay(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	seller := mustCreateAccount(t, h, "RaceSeller", "race-seller-phone")
	buyerOne := mustCreateAccount(t, h, "RaceBuyerOne", "race-buyer-one-phone")
	buyerTwo := mustCreateAccount(t, h, "RaceBuyerTwo", "race-buyer-two-phone")
	outsider := mustCreateAccount(t, h, "RaceOutsider", "race-outsider-phone")
	sellerPT := uuidpkg.New().String()
	offered := gtsTestMon{label: "race-offered", species: 25, level: 12, gender: "male"}
	wanted := gtsWanted(133, "any", 5, 50)
	listingID := uuidpkg.New().String()
	gtsMustDeposit(t, h, seller.DeviceToken, sellerPT, listingID, uuidpkg.New().String(), "0", "RaceSeller", offered, wanted)

	type raceResult struct {
		who    string
		status int
	}
	runRace := func(first, second func() (int, []byte)) [2]raceResult {
		results := make(chan raceResult, 2)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, job := range []struct {
			name string
			fn   func() (int, []byte)
		}{{"first", first}, {"second", second}} {
			wg.Add(1)
			go func(name string, fn func() (int, []byte)) {
				defer wg.Done()
				<-start
				st, _ := fn()
				results <- raceResult{who: name, status: st}
			}(job.name, job.fn)
		}
		close(start)
		wg.Wait()
		close(results)
		index := 0
		ordered := map[string]raceResult{}
		for result := range results {
			ordered[result.who] = result
			index++
		}
		if index != 2 {
			t.Fatalf("race produced %d results, want 2", index)
		}
		return [2]raceResult{ordered["first"], ordered["second"]}
	}

	buyerOnePT := uuidpkg.New().String()
	buyerTwoPT := uuidpkg.New().String()
	oneOp := uuidpkg.New().String()
	twoOp := uuidpkg.New().String()
	oneMon := gtsTestMon{label: "race-one", species: 133, level: 9, gender: "male"}
	twoMon := gtsTestMon{label: "race-two", species: 133, level: 30, gender: "female"}
	gtsPreflightPlaythrough(t, h, buyerOne.DeviceToken, buyerOnePT)
	gtsPreflightPlaythrough(t, h, buyerTwo.DeviceToken, buyerTwoPT)
	oneBody := gtsExchangeBody(t, h, buyerOnePT, oneOp, "0", oneMon, offered)
	twoBody := gtsExchangeBody(t, h, buyerTwoPT, twoOp, "0", twoMon, offered)
	pair := runRace(
		func() (int, []byte) {
			return gtsDoOpRaw(h, buyerOne.DeviceToken, "/v1/gts/listings/"+listingID+"/exchange", oneBody, oneOp)
		},
		func() (int, []byte) {
			return gtsDoOpRaw(h, buyerTwo.DeviceToken, "/v1/gts/listings/"+listingID+"/exchange", twoBody, twoOp)
		},
	)
	wins := 0
	var winnerAccount, winnerPT, winnerOp string
	var winnerBody []byte
	var winnerToken string
	var loserAccount, loserPT string
	for i, result := range pair {
		isOne := i == 0
		if result.status == http.StatusCreated {
			wins++
			if isOne {
				winnerAccount, winnerPT, winnerOp, winnerBody, winnerToken = buyerOne.AccountID, buyerOnePT, oneOp, oneBody, buyerOne.DeviceToken
			} else {
				winnerAccount, winnerPT, winnerOp, winnerBody, winnerToken = buyerTwo.AccountID, buyerTwoPT, twoOp, twoBody, buyerTwo.DeviceToken
			}
		} else if result.status != http.StatusConflict {
			t.Fatalf("race participant %d status = %d, want 201 for the winner and 409 for the loser", i, result.status)
		}
	}
	if wins != 1 {
		t.Fatalf("concurrent exchanges produced %d winners, want exactly one", wins)
	}
	if winnerAccount == buyerOne.AccountID {
		loserAccount, loserPT = buyerTwo.AccountID, buyerTwoPT
	} else {
		loserAccount, loserPT = buyerOne.AccountID, buyerOnePT
	}
	if head := gtsHeadSeq(t, h, winnerAccount, winnerPT); head != 1 {
		t.Fatalf("winning buyer head = %d, want 1", head)
	}
	if head := gtsHeadSeq(t, h, loserAccount, loserPT); head != 0 {
		t.Fatalf("losing buyer head = %d, want 0 (no partial exchange)", head)
	}
	if head := gtsHeadSeq(t, h, seller.AccountID, sellerPT); head != 1 {
		t.Fatalf("seller head after race = %d, want 1 (unchanged by fulfilment)", head)
	}
	// The winner's exact retry returns the recorded decision; the
	// same operation identity with different bytes conflicts, and
	// an unrelated account cannot read or reuse the operation.
	status, data := gtsDoOp(t, h, winnerToken, "/v1/gts/listings/"+listingID+"/exchange", winnerBody, winnerOp)
	expectStatus(t, "winning exchange replay", status, http.StatusOK, data)
	conflictObj := gtsOutcomeOf(t, data)
	gtsAssertMon(t, "winner replay incoming", conflictObj, "incoming", offered)
	var tampered map[string]any
	decodeInto(t, winnerBody, &tampered)
	tampered["trade_seq"] = "9"
	tamperedBytes, _ := json.Marshal(tampered)
	if st, d := gtsDoOp(t, h, winnerToken, "/v1/gts/listings/"+listingID+"/exchange", tamperedBytes, winnerOp); st != http.StatusConflict || errorBodyOf(t, d).Code != "idempotency_conflict" {
		t.Errorf("same operation with different bytes = %d (%s), want 409 idempotency_conflict", st, d)
	}
	if st, _ := gtsGetOperation(t, h, outsider.DeviceToken, winnerOp); st != http.StatusNotFound {
		t.Errorf("outsider operation read = %d, want 404", st)
	}
	if st, _ := gtsDoOp(t, h, outsider.DeviceToken, "/v1/gts/listings/"+listingID+"/exchange", winnerBody, winnerOp); st != http.StatusNotFound {
		t.Errorf("outsider operation reuse = %d, want 404", st)
	}
	if head := gtsHeadSeq(t, h, winnerAccount, winnerPT); head != 1 {
		t.Fatalf("winner head after refused replays = %d, want 1", head)
	}

	// Mismatching offers are refused against a fresh listing and
	// leave it open for a compliant buyer.
	sellerPT2 := uuidpkg.New().String()
	listing2 := uuidpkg.New().String()
	gtsMustDeposit(t, h, seller.DeviceToken, sellerPT2, listing2, uuidpkg.New().String(), "0", "RaceSeller",
		gtsTestMon{label: "match-offered", species: 25, level: 12, gender: "male"},
		gtsWanted(133, "male", 10, 20))
	mismatchMon := gtsTestMon{label: "match-offered", species: 25, level: 12, gender: "male"}
	mismatches := []gtsTestMon{
		{label: "wrong-species", species: 16, level: 15, gender: "male"},
		{label: "wrong-gender", species: 133, level: 15, gender: "female"},
		{label: "level-too-low", species: 133, level: 5, gender: "male"},
		{label: "level-too-high", species: 133, level: 55, gender: "male"},
	}
	mismatchPT := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, buyerOne.DeviceToken, mismatchPT)
	for _, bad := range mismatches {
		op := uuidpkg.New().String()
		body := gtsExchangeBody(t, h, mismatchPT, op, "0", bad, mismatchMon)
		st, d := gtsDoOp(t, h, buyerOne.DeviceToken, "/v1/gts/listings/"+listing2+"/exchange", body, op)
		if st != http.StatusConflict || errorBodyOf(t, d).Code != "gts_mismatch" {
			t.Errorf("mismatching exchange %s = %d (%s), want 409 gts_mismatch", bad.label, st, d)
		}
	}
	if head := gtsHeadSeq(t, h, buyerOne.AccountID, mismatchPT); head != 0 {
		t.Fatalf("mismatching buyer head = %d, want 0", head)
	}
	_, _, listings := gtsSearchListings(t, h, buyerOne.DeviceToken, "species=gen4:25&capabilities=&gender=male")
	if gtsFindListing(listings, listing2) == nil {
		t.Fatalf("listing vanished after mismatching offers: %v", listings)
	}
	// Self-match is refused even through another playthrough of
	// the same account.
	selfPT := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, seller.DeviceToken, selfPT)
	selfOp := uuidpkg.New().String()
	goodMon := gtsTestMon{label: "self-mon", species: 133, level: 15, gender: "male"}
	selfBody := gtsExchangeBody(t, h, selfPT, selfOp, "0", goodMon, mismatchMon)
	if st, d := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings/"+listing2+"/exchange", selfBody, selfOp); st != http.StatusConflict {
		t.Errorf("self exchange = %d (%s), want 409", st, d)
	}
	if head := gtsHeadSeq(t, h, seller.AccountID, selfPT); head != 0 {
		t.Fatalf("self-match head = %d, want 0", head)
	}

	// Withdrawal races a compliant exchange: exactly one
	// transition wins and the heads tell the same story.
	sellerPT3 := uuidpkg.New().String()
	listing3 := uuidpkg.New().String()
	offered3 := gtsTestMon{label: "withdraw-race-offered", species: 25, level: 12, gender: "male"}
	gtsMustDeposit(t, h, seller.DeviceToken, sellerPT3, listing3, uuidpkg.New().String(), "0", "RaceSeller", offered3, gtsWanted(133, "any", 1, 100))
	withdrawOp := uuidpkg.New().String()
	withdrawBody := gtsSimpleBody(t, h, sellerPT3, withdrawOp, "1")
	raceBuyerPT := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, buyerTwo.DeviceToken, raceBuyerPT)
	raceExchangeOp := uuidpkg.New().String()
	raceBody := gtsExchangeBody(t, h, raceBuyerPT, raceExchangeOp, "0",
		gtsTestMon{label: "withdraw-race-mon", species: 133, level: 15, gender: "female"}, offered3)
	pair = runRace(
		func() (int, []byte) {
			return gtsDoOpRaw(h, seller.DeviceToken, "/v1/gts/listings/"+listing3+"/withdraw", withdrawBody, withdrawOp)
		},
		func() (int, []byte) {
			return gtsDoOpRaw(h, buyerTwo.DeviceToken, "/v1/gts/listings/"+listing3+"/exchange", raceBody, raceExchangeOp)
		},
	)
	successes := 0
	for _, result := range pair {
		if result.status == http.StatusCreated {
			successes++
		} else if result.status != http.StatusConflict {
			t.Fatalf("withdraw/exchange race status = %d, want 201 or 409", result.status)
		}
	}
	if successes != 1 {
		t.Fatalf("withdraw/exchange race produced %d successes, want exactly one", successes)
	}
	sellerHead := gtsHeadSeq(t, h, seller.AccountID, sellerPT3)
	buyerHead := gtsHeadSeq(t, h, buyerTwo.AccountID, raceBuyerPT)
	if pair[0].status == http.StatusCreated {
		if sellerHead != 2 || buyerHead != 0 {
			t.Fatalf("withdraw won but heads are seller=%d buyer=%d, want 2 and 0", sellerHead, buyerHead)
		}
		// The withdrawn record returns to its owner exactly once.
		status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings/"+listing3+"/withdraw", withdrawBody, withdrawOp)
		expectStatus(t, "exact withdraw replay", status, http.StatusOK, data)
		gtsAssertMon(t, "withdraw replay incoming", gtsOutcomeOf(t, data), "incoming", offered3)
		if head := gtsHeadSeq(t, h, seller.AccountID, sellerPT3); head != 2 {
			t.Fatalf("seller head after withdraw replay = %d, want 2", head)
		}
	} else {
		if sellerHead != 1 || buyerHead != 1 {
			t.Fatalf("exchange won but heads are seller=%d buyer=%d, want 1 and 1", sellerHead, buyerHead)
		}
	}
	if st, _, _ := onlineDo(t, h, http.MethodGet, "/v1/gts/listings/"+listing3, nil, readHeaders(buyerOne.DeviceToken)); st != http.StatusNotFound {
		t.Errorf("public detail after race = %d, want 404 (listing no longer open)", st)
	}
	// A stale-sequence withdrawal against the still-open second
	// listing is refused without touching its head.
	staleOp := uuidpkg.New().String()
	staleBody := gtsSimpleBody(t, h, sellerPT2, staleOp, "7")
	if st, d := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings/"+listing2+"/withdraw", staleBody, staleOp); st != http.StatusConflict || errorBodyOf(t, d).Code != "trade_history_conflict" {
		t.Errorf("stale-sequence withdraw = %d (%s), want 409 trade_history_conflict", st, d)
	}
	if head := gtsHeadSeq(t, h, seller.AccountID, sellerPT2); head != 1 {
		t.Fatalf("seller head after stale withdraw = %d, want 1", head)
	}
}

type gtsTransferEntry struct {
	Kind              string         `json:"kind"`
	ResultingTradeSeq string         `json:"resulting_trade_seq"`
	Decision          map[string]any `json:"decision"`
}

type gtsTransfersPage struct {
	Entries         []gtsTransferEntry `json:"entries"`
	CurrentTradeSeq string             `json:"current_trade_seq"`
	ActiveTradeID   *string            `json:"active_trade_id"`
	NextAfter       *string            `json:"next_after"`
}

func gtsTransfers(t *testing.T, h *svcHandle, token, playthroughID, query string) (int, []byte, gtsTransfersPage) {
	t.Helper()
	status, _, data := onlineDo(t, h, http.MethodGet, "/v1/playthroughs/"+playthroughID+"/transfers"+query, nil, readHeaders(token))
	var page gtsTransfersPage
	if status == http.StatusOK {
		decodeInto(t, data, &page)
	}
	return status, data, page
}

func TestGTSHistorySavesAndDirectTradeInterleave(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	sellerAcct := mustCreateAccount(t, h, "HistSeller", "hist-seller-phone")
	buyerAcct := mustCreateAccount(t, h, "HistBuyer", "hist-buyer-phone")
	outsiderAcct := mustCreateAccount(t, h, "HistOutsider", "hist-outsider-phone")
	sellerPT := uuidpkg.New().String()
	buyerPT := uuidpkg.New().String()

	offered := gtsTestMon{label: "hist-offered", species: 25, level: 10, gender: "male"}
	wanted := gtsWanted(133, "any", 5, 50)
	listingID := uuidpkg.New().String()
	depositOp := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, sellerAcct.DeviceToken, sellerPT)
	depositBody := gtsDepositBody(t, h, sellerPT, listingID, depositOp, "0", "HistSeller", offered, wanted)
	status, data := gtsDoOp(t, h, sellerAcct.DeviceToken, "/v1/gts/listings", depositBody, depositOp)
	expectStatus(t, "deposit", status, http.StatusCreated, data)

	// Legacy history is refused once the unified ledger exists,
	// while a playthrough with no asynchronous history keeps the
	// original shape.
	if st, d := func() (int, []byte) {
		s, _, b := onlineDo(t, h, http.MethodGet, "/v1/playthroughs/"+sellerPT+"/trades?limit=50", nil, readHeaders(sellerAcct.DeviceToken))
		return s, b
	}(); st != http.StatusConflict || errorBodyOf(t, d).Code != "transfer_protocol_required" {
		t.Errorf("legacy history with asynchronous records = %d (%s), want 409 transfer_protocol_required", st, d)
	}
	// Ordinary saves follow the new head while listed: the old
	// checkpoint is rejected, the new one accepted, and deletion
	// stays blocked by the outstanding deposit.
	mustPutSave(t, h, sellerAcct, sellerPT, uuidpkg.New().String(), saveBody(t, "0", "1", []byte("save-at-deposit-head")))
	st, _, staleData := putSaveDo(t, h, sellerAcct.DeviceToken, sellerPT, uuidpkg.New().String(),
		saveBody(t, "1", "0", []byte("save-at-old-head")), nil)
	if st != http.StatusConflict {
		t.Fatalf("save at stale head = %d (%s), want 409", st, staleData)
	}
	if code := errorBodyOf(t, staleData).Code; code != "trade_history_conflict" {
		t.Errorf("save at stale head code = %q, want trade_history_conflict", code)
	}
	if st, d := deleteSaveDo(t, h, sellerAcct.DeviceToken, sellerPT, uuidpkg.New().String(), deleteBody(t, "1", "1")); st != http.StatusConflict {
		t.Errorf("delete save with open listing = %d (%s), want 409", st, d)
	}
	// The online state names the outstanding listing without
	// reserving the synchronous slot.
	state := gtsAssertOnlineHead(t, h, sellerAcct.DeviceToken, sellerPT, "1")
	gtsState := gtsNestedMap(state, "gts_state")
	if gtsState == nil {
		t.Fatalf("online state carries no gts_state while listed: %v", state)
	}
	if got := gtsShallowStr(gtsState, "listing_id", "id"); got != listingID {
		t.Errorf("gts_state listing_id = %q, want %q", got, listingID)
	}
	if got := gtsShallowStr(gtsState, "state"); got != "open" {
		t.Errorf("gts_state state = %q, want open", got)
	}

	// A synchronous exchange with a third player commits at the
	// next sequence while the listing stays open.
	alice := &onlinePlayer{acct: sellerAcct, playthrough: sellerPT, trainer: "HistSeller"}
	carol := newOnlinePlayer(t, h, "HistCarol", "hist-carol-phone", "Carol")
	joinStatus, joinData, joinResp := joinPresenceRaw(t, h, alice, sellerAcct.DeviceToken, "union_room", sellerPT, "1", uuidpkg.New().String(), tradeAdvertisementMap("gen4-trade-v1"))
	expectStatus(t, "seller joins synchronous facility at the deposit head", joinStatus, http.StatusCreated, joinData)
	alice.presenceID = joinResp.PresenceID
	joinStatus, joinData, joinResp = joinPresenceRaw(t, h, carol, carol.acct.DeviceToken, "union_room", carol.playthrough, "0", uuidpkg.New().String(), tradeAdvertisementMap("gen4-trade-v1"))
	expectStatus(t, "counterpart joins facility", joinStatus, http.StatusCreated, joinData)
	carol.presenceID = joinResp.PresenceID
	// Legacy shape is intact for the untouched counterpart.
	if st, d := func() (int, []byte) {
		s, _, b := onlineDo(t, h, http.MethodGet, "/v1/playthroughs/"+carol.playthrough+"/trades?limit=50", nil, readHeaders(carol.acct.DeviceToken))
		return s, b
	}(); st != http.StatusOK {
		t.Errorf("legacy history before any asynchronous record = %d (%s), want 200", st, d)
	}
	frozen := startFrozenPair(t, h, alice, carol, "union_room", "trade", "trade", "private")
	parties := loadTradeFixtureParties(t)
	dir := t.TempDir()
	aliceClient := newCoopClient(t, h, dir, "hist-alice", parties["alice_initial"])
	aliceClient.journal.TradeSeq = "1"
	aliceClient.persist(t)
	carolClient := newCoopClient(t, h, dir, "hist-carol", parties["bob_initial"])
	submitBothParties(t, h, alice, carol, frozen, aliceClient, carolClient)
	directSummary := commitPreparedRound(t, h, alice, carol, frozen, aliceClient, carolClient, 0, 0,
		"carol-direct-incoming", "alice-direct-incoming")
	if directSummary.State != "committed" {
		t.Fatalf("synchronous exchange while listed = %+v, want committed", directSummary)
	}
	if head := gtsHeadSeq(t, h, sellerAcct.AccountID, sellerPT); head != 2 {
		t.Fatalf("seller head after synchronous exchange = %d, want 2", head)
	}
	if head := gtsHeadSeq(t, h, carol.acct.AccountID, carol.playthrough); head != 1 {
		t.Fatalf("counterpart head after synchronous exchange = %d, want 1", head)
	}
	status, data = deleteSession(t, h, alice, frozen.sessionID)
	expectStatus(t, "close synchronous session", status, http.StatusNoContent, data)
	// The listing survived the synchronous exchange untouched.
	own, found := gtsOwnListing(t, h, sellerAcct.DeviceToken, sellerPT)
	if !found || gtsShallowStr(own, "state") != "open" {
		t.Fatalf("own listing after synchronous exchange = %v, want still open", own)
	}

	// The buyer fulfils, and the seller claims at the sequence
	// the synchronous exchange produced.
	buyerMon := gtsTestMon{label: "hist-buyer-mon", species: 133, level: 20, gender: "female"}
	exchangeOp := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, buyerAcct.DeviceToken, buyerPT)
	exchangeBody := gtsExchangeBody(t, h, buyerPT, exchangeOp, "0", buyerMon, offered)
	status, data = gtsDoOp(t, h, buyerAcct.DeviceToken, "/v1/gts/listings/"+listingID+"/exchange", exchangeBody, exchangeOp)
	expectStatus(t, "buyer exchange after synchronous interleave", status, http.StatusCreated, data)
	claimOp := uuidpkg.New().String()
	claimBody := gtsSimpleBody(t, h, sellerPT, claimOp, "2")
	status, data = gtsDoOp(t, h, sellerAcct.DeviceToken, "/v1/gts/listings/"+listingID+"/claim", claimBody, claimOp)
	expectStatus(t, "claim at the interleaved head", status, http.StatusCreated, data)
	claimOutcome := gtsOutcomeOf(t, data)
	if got := gtsShallowStr(claimOutcome, "resulting_trade_seq", "trade_seq"); got != "3" {
		t.Fatalf("claim resulting sequence = %q, want 3", got)
	}
	gtsAssertMon(t, "claim incoming", claimOutcome, "incoming", buyerMon)

	// A paired second device reads the same outcome and replays
	// the claim without moving the head; another account sees
	// neither history nor outcome.
	secondDevice := mustPairDevice(t, h, sellerAcct, "hist-seller-tablet")
	opStatus, opData := gtsGetOperation(t, h, secondDevice.DeviceToken, claimOp)
	expectStatus(t, "paired-device outcome read", opStatus, http.StatusOK, opData)
	gtsAssertMon(t, "paired-device outcome incoming", gtsOutcomeOf(t, opData), "incoming", buyerMon)
	status, data = gtsDoOp(t, h, secondDevice.DeviceToken, "/v1/gts/listings/"+listingID+"/claim", claimBody, claimOp)
	expectStatus(t, "paired-device claim replay", status, http.StatusOK, data)
	if head := gtsHeadSeq(t, h, sellerAcct.AccountID, sellerPT); head != 3 {
		t.Fatalf("seller head after paired replay = %d, want 3", head)
	}
	if st, _ := gtsGetOperation(t, h, outsiderAcct.DeviceToken, claimOp); st != http.StatusNotFound {
		t.Errorf("outsider outcome read = %d, want 404", st)
	}
	if st, _, _ := gtsTransfers(t, h, outsiderAcct.DeviceToken, sellerPT, "?limit=50"); st != http.StatusNotFound {
		t.Errorf("outsider transfer history = %d, want 404", st)
	}

	// Application acknowledgement never advances ownership.
	appliedBody := gtsAppliedBody(t, claimOutcome, "3", sha256Hex([]byte("hist-applied-save")))
	status, data = gtsDoOp(t, h, sellerAcct.DeviceToken, "/v1/gts/operations/"+claimOp+"/applied", appliedBody, uuidpkg.New().String())
	expectStatus(t, "acknowledge application", status, http.StatusOK, data)
	if head := gtsHeadSeq(t, h, sellerAcct.AccountID, sellerPT); head != 3 {
		t.Fatalf("seller head after acknowledgement = %d, want 3", head)
	}
	status, data = gtsDoOp(t, h, sellerAcct.DeviceToken, "/v1/gts/operations/"+claimOp+"/applied", appliedBody, uuidpkg.New().String())
	expectStatus(t, "acknowledge application replay", status, http.StatusOK, data)
	conflictBody := gtsAppliedBody(t, claimOutcome, "3", sha256Hex([]byte("hist-conflicting-save")))
	if st, d := gtsDoOp(t, h, sellerAcct.DeviceToken, "/v1/gts/operations/"+claimOp+"/applied", conflictBody, uuidpkg.New().String()); st != http.StatusConflict {
		t.Errorf("conflicting application acknowledgement = %d (%s), want 409", st, d)
	}

	// The unified history pages contiguously across both
	// domains: deposit, synchronous exchange, claim.
	var kinds []string
	var seqs []string
	after := ""
	for page := 0; page < 3; page++ {
		query := "?limit=1"
		if after != "" {
			query += "&after=" + after
		}
		st, d, result := gtsTransfers(t, h, sellerAcct.DeviceToken, sellerPT, query)
		expectStatus(t, "transfer history page", st, http.StatusOK, d)
		if len(result.Entries) != 1 {
			t.Fatalf("transfer page %d entries = %d, want 1 (body: %s)", page, len(result.Entries), d)
		}
		kinds = append(kinds, result.Entries[0].Kind)
		seqs = append(seqs, result.Entries[0].ResultingTradeSeq)
		if result.CurrentTradeSeq != "3" {
			t.Fatalf("transfer page current_trade_seq = %q, want 3", result.CurrentTradeSeq)
		}
		if page < 2 {
			if result.NextAfter == nil || *result.NextAfter == "" {
				t.Fatalf("transfer page %d carries no continuation", page)
			}
			after = *result.NextAfter
		}
	}
	wantKinds := []string{"gts_deposit", "direct_trade", "gts_claim"}
	wantSeqs := []string{"1", "2", "3"}
	for i := range wantKinds {
		if kinds[i] != wantKinds[i] || seqs[i] != wantSeqs[i] {
			t.Fatalf("transfer history = %v at %v, want %v at %v", kinds, seqs, wantKinds, wantSeqs)
		}
	}
	// The synchronous entry embeds the original decision shape.
	st, d, full := gtsTransfers(t, h, sellerAcct.DeviceToken, sellerPT, "?limit=50")
	expectStatus(t, "transfer history full page", st, http.StatusOK, d)
	if len(full.Entries) != 3 {
		t.Fatalf("full transfer history entries = %d, want 3", len(full.Entries))
	}
	directDecision := full.Entries[1].Decision
	if gtsShallowStr(directDecision, "trade_id") != directSummary.TradeID {
		t.Fatalf("direct entry decision trade_id = %q, want %q", gtsShallowStr(directDecision, "trade_id"), directSummary.TradeID)
	}
	claimDecision := full.Entries[2].Decision
	if gtsShallowStr(claimDecision, "operation_id") != claimOp {
		t.Fatalf("claim entry decision operation_id = %q, want %q", gtsShallowStr(claimDecision, "operation_id"), claimOp)
	}
	// The buyer's own history carries only the exchange.
	st, d, buyerPage := gtsTransfers(t, h, buyerAcct.DeviceToken, buyerPT, "?limit=50")
	expectStatus(t, "buyer transfer history", st, http.StatusOK, d)
	if len(buyerPage.Entries) != 1 || buyerPage.Entries[0].Kind != "gts_exchange" || buyerPage.Entries[0].ResultingTradeSeq != "1" {
		t.Fatalf("buyer transfer history = %+v", buyerPage)
	}
	for _, bad := range []string{"?limit=0", "?limit=51", "?after=01", "?after=abc", "?bogus=1"} {
		if st, d, _ := gtsTransfers(t, h, sellerAcct.DeviceToken, sellerPT, bad); st != http.StatusBadRequest {
			t.Errorf("transfer history with %q = %d, want 400 (body: %s)", bad, st, d)
		}
	}
	// Saves at the final head are accepted again.
	mustPutSave(t, h, sellerAcct, sellerPT, uuidpkg.New().String(), saveBody(t, "1", "3", []byte("save-at-final-head")))
}

// Qualified-record fixtures for the asynchronous acceptance flows
// below. Bodies are raw JSON maps so the qualified references,
// per-record requirement lists, and advertised support sets are
// exercised exactly as a client sends them.
func qualifiedRefMap(namespace, id string) map[string]any {
	return map[string]any{"namespace": namespace, "id": id}
}

type qualifiedGTSMonSpec struct {
	label     string
	raw       []byte
	speciesNS string
	speciesID string
	formNS    string
	formID    string
	heldNS    string
	heldID    string
	level     int
	gender    string
	required  []string
}

func (m qualifiedGTSMonSpec) rawBytes() []byte {
	if m.raw != nil {
		return m.raw
	}
	return []byte("synthetic-mon\x00" + m.label + "\x00gts-record")
}

func (m qualifiedGTSMonSpec) sha() string {
	return sha256Hex(m.rawBytes())
}

func (m qualifiedGTSMonSpec) wire() map[string]any {
	formNS, formID := m.formNS, m.formID
	if formNS == "" {
		formNS, formID = "gen4", "0"
	}
	heldNS, heldID := m.heldNS, m.heldID
	if heldNS == "" {
		heldNS, heldID = "gen4", "0"
	}
	level := m.level
	if level == 0 {
		level = 10
	}
	gender := m.gender
	if gender == "" {
		gender = "male"
	}
	return map[string]any{
		"mon_schema":            "gen4-mon-v2",
		"mon_base64":            base64.StdEncoding.EncodeToString(m.rawBytes()),
		"sha256":                m.sha(),
		"required_capabilities": qualifiedCapsList(m.required),
		"preview": map[string]any{
			"species":   qualifiedRefMap(m.speciesNS, m.speciesID),
			"form":      qualifiedRefMap(formNS, formID),
			"level":     level,
			"gender":    gender,
			"shiny":     false,
			"is_egg":    false,
			"nickname":  "Nick-" + m.label,
			"ot_name":   "Ot " + m.label,
			"held_item": qualifiedRefMap(heldNS, heldID),
		},
	}
}

func qualifiedGTSWanted(namespace, id, gender string, minLevel, maxLevel int) map[string]any {
	return map[string]any{
		"species":   qualifiedRefMap(namespace, id),
		"gender":    gender,
		"min_level": minLevel,
		"max_level": maxLevel,
	}
}

func gtsSortedCaps(caps []string) []string {
	out := qualifiedCapsList(caps)
	slices.Sort(out)
	return out
}

func qualifiedGTSDepositBody(t *testing.T, h *svcHandle, playthroughID, listingID, operationID, tradeSeq, trainer string, mon map[string]any, wanted map[string]any, supported []string) []byte {
	t.Helper()
	body := gtsCommon(h, playthroughID, operationID, tradeSeq, "deposit-"+listingID)
	body["listing_id"] = listingID
	body["game_id"] = "heartgold"
	body["profile"] = gtsProfile(trainer)
	body["mon"] = mon
	body["wanted"] = wanted
	body["supported_capabilities"] = gtsSortedCaps(supported)
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func qualifiedGTSExchangeBody(t *testing.T, h *svcHandle, playthroughID, operationID, tradeSeq string, mon map[string]any, supported []string, offeredSHA string) []byte {
	t.Helper()
	body := gtsCommon(h, playthroughID, operationID, tradeSeq, "exchange-"+operationID)
	body["mon"] = mon
	body["supported_capabilities"] = gtsSortedCaps(supported)
	body["offered_sha256"] = offeredSHA
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func assertGTSQualifiedRef(t *testing.T, what string, value any, namespace, id string) {
	t.Helper()
	ref, ok := value.(map[string]any)
	if !ok {
		t.Fatalf("%s = %v (%T), want a qualified reference object", what, value, value)
	}
	if got := gtsShallowStr(ref, "namespace"); got != namespace {
		t.Fatalf("%s namespace = %q, want %q (reference: %v)", what, got, namespace, ref)
	}
	if got := gtsShallowStr(ref, "id"); got != id {
		t.Fatalf("%s id = %q, want %q (reference: %v)", what, got, id, ref)
	}
}

func assertGTSMonWire(t *testing.T, what string, outcome map[string]any, key string, spec qualifiedGTSMonSpec) {
	t.Helper()
	mon := gtsMonOf(t, outcome, key)
	if got := gtsShallowStr(mon, "mon_base64"); got != base64.StdEncoding.EncodeToString(spec.rawBytes()) {
		t.Errorf("%s %s mon_base64 mismatch", what, key)
	}
	if got := gtsShallowStr(mon, "sha256"); got != spec.sha() {
		t.Errorf("%s %s sha256 = %q, want %q", what, key, got, spec.sha())
	}
	if got := gtsShallowStr(mon, "mon_schema"); got != "gen4-mon-v2" {
		t.Errorf("%s %s mon_schema = %q, want gen4-mon-v2", what, key, got)
	}
	assertRawCapsList(t, what+" "+key+" required_capabilities", mon["required_capabilities"], gtsSortedCaps(spec.required))
	preview := gtsNestedMap(mon, "preview")
	if preview == nil {
		t.Fatalf("%s %s carries no preview: %v", what, key, mon)
	}
	assertGTSQualifiedRef(t, what+" "+key+" preview species", preview["species"], spec.speciesNS, spec.speciesID)
}

func qualifiedGTSQuery(speciesKey string, caps []string, includeCaps bool) string {
	query := url.Values{}
	if speciesKey != "" {
		query.Set("species", speciesKey)
	}
	if includeCaps {
		query.Set("capabilities", strings.Join(gtsSortedCaps(caps), ","))
	}
	query.Set("limit", "20")
	return query.Encode()
}

func TestGTSQualifiedMatchAndReciprocalCompatibility(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	seller := mustCreateAccount(t, h, "QualSeller", "qual-seller-phone")
	buyer := mustCreateAccount(t, h, "QualBuyer", "qual-buyer-phone")
	wantedBase := qualifiedGTSWanted("gen4", "133", "any", 5, 50)

	// More than one full page of listings advertises the same
	// numeric species token in the target namespace but needs an
	// additional vocabulary the searching buyer does not support.
	// Filtering has to exclude them before the page limit, or the
	// eligible listing deposited last would never surface.
	speciesGen5 := qualifiedGTSMonSpec{label: "eligible", speciesNS: "species.gen5@1", speciesID: "494", required: []string{"species.gen5@1"}}
	incompatibleIDs := make([]string, 0, 21)
	for i := 0; i < 21; i++ {
		mon := qualifiedGTSMonSpec{
			label:     fmtLabel("incompatible", i),
			speciesNS: "species.gen5@1", speciesID: "494",
			required: []string{"species.gen5@1", "species.gen9@1"},
		}
		pt := uuidpkg.New().String()
		gtsPreflightPlaythrough(t, h, seller.DeviceToken, pt)
		listingID := uuidpkg.New().String()
		op := uuidpkg.New().String()
		body := qualifiedGTSDepositBody(t, h, pt, listingID, op, "0", "QualSeller", mon.wire(), wantedBase,
			[]string{"species.gen5@1", "species.gen9@1"})
		status, data := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", body, op)
		expectStatus(t, "deposit incompatible listing", status, http.StatusCreated, data)
		incompatibleIDs = append(incompatibleIDs, listingID)
	}
	// The same numeric token under a different namespace is a
	// different species contract altogether.
	gen9Mon := qualifiedGTSMonSpec{label: "gen9-same-number", speciesNS: "species.gen9@1", speciesID: "494", required: []string{"species.gen9@1"}}
	gen9PT := uuidpkg.New().String()
	gen9Listing := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, seller.DeviceToken, gen9PT)
	gen9Op := uuidpkg.New().String()
	status, data := gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings",
		qualifiedGTSDepositBody(t, h, gen9PT, gen9Listing, gen9Op, "0", "QualSeller", gen9Mon.wire(), wantedBase, []string{"species.gen9@1"}), gen9Op)
	expectStatus(t, "deposit other-namespace listing", status, http.StatusCreated, data)

	// A deposit whose record requirements leave the seller's own
	// advertised set is refused before any listing or head move.
	refusedPT := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, seller.DeviceToken, refusedPT)
	refusedOp := uuidpkg.New().String()
	refusedBody := qualifiedGTSDepositBody(t, h, refusedPT, uuidpkg.New().String(), refusedOp, "0", "QualSeller",
		qualifiedGTSMonSpec{label: "unsupported-outgoing", speciesNS: "species.gen9@1", speciesID: "906", required: []string{"species.gen9@1"}}.wire(),
		wantedBase, []string{"species.gen5@1"})
	status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings", refusedBody, refusedOp)
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "content_capability_incompatible" {
		t.Fatalf("deposit outside advertised set = %d (%s), want 409 content_capability_incompatible", status, data)
	}
	if head := gtsHeadSeq(t, h, seller.AccountID, refusedPT); head != 0 {
		t.Fatalf("refused deposit head = %d, want 0", head)
	}

	// The eligible Gen5 listing is deposited last.
	sellerPT := uuidpkg.New().String()
	eligibleListing := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, seller.DeviceToken, sellerPT)
	eligibleOp := uuidpkg.New().String()
	status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings",
		qualifiedGTSDepositBody(t, h, sellerPT, eligibleListing, eligibleOp, "0", "QualSeller", speciesGen5.wire(), wantedBase, []string{"species.gen5@1"}), eligibleOp)
	expectStatus(t, "deposit eligible listing", status, http.StatusCreated, data)
	assertGTSMonWire(t, "deposit", gtsOutcomeOf(t, data), "outgoing", speciesGen5)

	// Search requires an advertised set; an empty set admits only
	// base records, and the target species search with the Gen5
	// set surfaces exactly the eligible listing despite the
	// earlier incompatible page.
	searchStatus, searchData, _ := gtsSearchListings(t, h, buyer.DeviceToken, qualifiedGTSQuery("species.gen5@1:494", nil, false))
	if searchStatus != http.StatusBadRequest {
		t.Fatalf("search without capabilities = %d (%s), want 400", searchStatus, searchData)
	}
	searchStatus, searchData, listings := gtsSearchListings(t, h, buyer.DeviceToken, qualifiedGTSQuery("species.gen5@1:494", []string{"species.gen5@1"}, true))
	expectStatus(t, "search target species with Gen5 support", searchStatus, http.StatusOK, searchData)
	if len(listings) != 1 || gtsFindListing(listings, eligibleListing) == nil {
		t.Fatalf("target search listings = %v, want exactly the eligible listing", listings)
	}
	for _, id := range incompatibleIDs {
		if gtsFindListing(listings, id) != nil {
			t.Fatalf("incompatible listing %s surfaced for a Gen5-only buyer", id)
		}
	}
	if strings.Contains(string(searchData), speciesGen5.wire()["mon_base64"].(string)) {
		t.Errorf("public search leaks the escrowed record bytes")
	}
	_, _, baseListings := gtsSearchListings(t, h, buyer.DeviceToken, qualifiedGTSQuery("species.gen5@1:494", nil, true))
	if gtsFindListing(baseListings, eligibleListing) != nil {
		t.Errorf("Gen5-required listing surfaced for a base-only buyer")
	}
	_, _, gen9Listings := gtsSearchListings(t, h, buyer.DeviceToken, qualifiedGTSQuery("species.gen9@1:494", []string{"species.gen9@1"}, true))
	if gtsFindListing(gen9Listings, gen9Listing) == nil || gtsFindListing(gen9Listings, eligibleListing) != nil {
		t.Errorf("other-namespace search = %v, want only the other-namespace listing", gen9Listings)
	}

	// Detail is readable without an advertised set and exposes
	// both requirement lists, never the record bytes.
	status, _, detail := onlineDo(t, h, http.MethodGet, "/v1/gts/listings/"+eligibleListing, nil, readHeaders(buyer.DeviceToken))
	expectStatus(t, "read eligible public detail", status, http.StatusOK, detail)
	if strings.Contains(string(detail), speciesGen5.wire()["mon_base64"].(string)) {
		t.Errorf("public detail leaks the escrowed record bytes")
	}
	detailObj := giftDecodeObject(t, detail)
	if nested := gtsNestedMap(detailObj, "listing"); nested != nil {
		detailObj = nested
	}
	assertRawCapsList(t, "detail offered_required_capabilities", detailObj["offered_required_capabilities"], []string{"species.gen5@1"})
	assertRawCapsList(t, "detail seller_capabilities", detailObj["seller_capabilities"], []string{"species.gen5@1"})
	if got := gtsShallowStr(detailObj, "offered_sha256"); got != speciesGen5.sha() {
		t.Fatalf("detail offered_sha256 = %q, want %q", got, speciesGen5.sha())
	}
	preview := gtsPreviewOf(detailObj)
	if preview == nil {
		t.Fatalf("public detail carries no preview: %v", detailObj)
	}
	assertGTSQualifiedRef(t, "detail preview species", preview["species"], "species.gen5@1", "494")
	assertGTSQualifiedRef(t, "detail preview form", preview["form"], "gen4", "0")
	assertGTSQualifiedRef(t, "detail preview held_item", preview["held_item"], "gen4", "0")

	buyerPT := uuidpkg.New().String()
	gtsPreflightPlaythrough(t, h, buyer.DeviceToken, buyerPT)
	attempts := []struct {
		name      string
		mon       qualifiedGTSMonSpec
		supported []string
		code      string
	}{
		{
			name:      "same number in another namespace",
			mon:       qualifiedGTSMonSpec{label: "wrong-namespace", speciesNS: "species.gen5@1", speciesID: "133", required: []string{"species.gen5@1"}},
			supported: []string{"species.gen5@1"},
			code:      "gts_mismatch",
		},
		{
			name:      "buyer lacks the offered requirements",
			mon:       qualifiedGTSMonSpec{label: "base-offer", speciesNS: "gen4", speciesID: "133", gender: "female", level: 20},
			supported: nil,
			code:      "content_capability_incompatible",
		},
		{
			name:      "seller lacks the incoming requirements",
			mon:       qualifiedGTSMonSpec{label: "gen9-offer", speciesNS: "gen4", speciesID: "133", gender: "female", level: 20, required: []string{"species.gen9@1"}},
			supported: []string{"species.gen5@1", "species.gen9@1"},
			code:      "content_capability_incompatible",
		},
	}
	for _, attempt := range attempts {
		op := uuidpkg.New().String()
		body := qualifiedGTSExchangeBody(t, h, buyerPT, op, "0", attempt.mon.wire(), attempt.supported, speciesGen5.sha())
		st, d := gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/listings/"+eligibleListing+"/exchange", body, op)
		if st != http.StatusConflict || errorBodyOf(t, d).Code != attempt.code {
			t.Fatalf("exchange (%s) = %d (%s), want 409 %s", attempt.name, st, d, attempt.code)
		}
		if head := gtsHeadSeq(t, h, buyer.AccountID, buyerPT); head != 0 {
			t.Fatalf("buyer head after %s = %d, want 0", attempt.name, head)
		}
	}
	_, _, stillListed := gtsSearchListings(t, h, buyer.DeviceToken, qualifiedGTSQuery("species.gen5@1:494", []string{"species.gen5@1"}, true))
	if gtsFindListing(stillListed, eligibleListing) == nil {
		t.Fatalf("eligible listing vanished after refused exchanges: %v", stillListed)
	}

	buyerMon := qualifiedGTSMonSpec{label: "qualified-buyer", speciesNS: "gen4", speciesID: "133", gender: "female", level: 20}
	exchangeOp := uuidpkg.New().String()
	exchangeBody := qualifiedGTSExchangeBody(t, h, buyerPT, exchangeOp, "0", buyerMon.wire(), []string{"species.gen5@1"}, speciesGen5.sha())
	status, data = gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/listings/"+eligibleListing+"/exchange", exchangeBody, exchangeOp)
	expectStatus(t, "compatible qualified exchange", status, http.StatusCreated, data)
	exchangeOutcome := gtsOutcomeOf(t, data)
	assertGTSMonWire(t, "exchange", exchangeOutcome, "incoming", speciesGen5)
	assertGTSMonWire(t, "exchange", exchangeOutcome, "outgoing", buyerMon)
	if head := gtsHeadSeq(t, h, buyer.AccountID, buyerPT); head != 1 {
		t.Fatalf("buyer head after exchange = %d, want 1", head)
	}
	// Exact replay returns the same decision; the same operation
	// with a different advertised set conflicts and moves nothing.
	status, data = gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/listings/"+eligibleListing+"/exchange", exchangeBody, exchangeOp)
	expectStatus(t, "exact qualified exchange replay", status, http.StatusOK, data)
	assertGTSMonWire(t, "exchange replay", gtsOutcomeOf(t, data), "incoming", speciesGen5)
	tamperedBody := qualifiedGTSExchangeBody(t, h, buyerPT, exchangeOp, "0", buyerMon.wire(), nil, speciesGen5.sha())
	status, data = gtsDoOp(t, h, buyer.DeviceToken, "/v1/gts/listings/"+eligibleListing+"/exchange", tamperedBody, exchangeOp)
	if status != http.StatusConflict || errorBodyOf(t, data).Code != "idempotency_conflict" {
		t.Fatalf("same operation with different support set = %d (%s), want 409 idempotency_conflict", status, data)
	}
	if head := gtsHeadSeq(t, h, buyer.AccountID, buyerPT); head != 1 {
		t.Fatalf("buyer head after tampered replay = %d, want 1", head)
	}

	// Restart, then the seller claims with a plain terminal body
	// (no advertised set) and both histories retain the lists.
	h = h.restartSvc(t)
	claimOp := uuidpkg.New().String()
	claimBody := gtsSimpleBody(t, h, sellerPT, claimOp, "1")
	status, data = gtsDoOp(t, h, seller.DeviceToken, "/v1/gts/listings/"+eligibleListing+"/claim", claimBody, claimOp)
	expectStatus(t, "claim after restart without a support set", status, http.StatusCreated, data)
	assertGTSMonWire(t, "claim", gtsOutcomeOf(t, data), "incoming", buyerMon)

	st, d, sellerPage := gtsTransfers(t, h, seller.DeviceToken, sellerPT, "?limit=50")
	expectStatus(t, "seller qualified history", st, http.StatusOK, d)
	if len(sellerPage.Entries) != 2 || sellerPage.Entries[0].Kind != "gts_deposit" || sellerPage.Entries[1].Kind != "gts_claim" {
		t.Fatalf("seller history = %+v, want deposit then claim", sellerPage.Entries)
	}
	assertGTSMonWire(t, "history deposit", sellerPage.Entries[0].Decision, "outgoing", speciesGen5)
	assertGTSMonWire(t, "history claim", sellerPage.Entries[1].Decision, "incoming", buyerMon)

	st, d, buyerPage := gtsTransfers(t, h, buyer.DeviceToken, buyerPT, "?limit=50")
	expectStatus(t, "buyer qualified history", st, http.StatusOK, d)
	if len(buyerPage.Entries) != 1 || buyerPage.Entries[0].Kind != "gts_exchange" {
		t.Fatalf("buyer history = %+v, want one exchange", buyerPage.Entries)
	}
	assertGTSMonWire(t, "history exchange", buyerPage.Entries[0].Decision, "incoming", speciesGen5)
	assertGTSMonWire(t, "history exchange", buyerPage.Entries[0].Decision, "outgoing", buyerMon)
}

func fmtLabel(prefix string, index int) string {
	return prefix + "-" + strconv.Itoa(index)
}

func TestGTSMalformedQueryEscapeRejected(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	acct := mustCreateAccount(t, h, "QuerySeller", "query-seller-phone")
	// The malformed escape is set after construction because the
	// request constructor itself rejects it client-side.
	req, err := http.NewRequest(http.MethodGet, h.base+"/v1/gts/listings", nil)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range readHeaders(acct.DeviceToken) {
		req.Header.Set(key, value)
	}
	req.URL.RawQuery = "species=gen4%3A25&capabilities=&wanted_species=%zz"
	resp, err := h.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body: %s)", resp.StatusCode, data)
	}
	if code := errorBodyOf(t, data).Code; code != "invalid_request" {
		t.Fatalf("code = %q, want invalid_request (body: %s)", code, data)
	}
}
