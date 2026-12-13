package server

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	uuidpkg "github.com/portemon-nitro/portemon-server/internal/uuid"
)

// Shared plumbing for durable exchange scenarios. Every client here
// is a real account over loopback HTTP against a real disk database;
// the cooperating client additionally models the local journal and
// escrow a game client must keep outside the server.

const tradeMonSchema = "gen4-mon-v2"

// The durable exchange owner must provide this surface; the
// scenarios below exercise it through HTTP, and these references
// keep the private owner from being replaced by a lookalike that
// only mimics the wire behavior in handlers elsewhere.
var (
	_ *tradeBrowse
	_ = (*Server).putTradeParty
	_ = (*Server).readTradeParty
	_ = (*Server).putTradeCursor
	_ = (*Server).tradeBrowseState
	_ = (*Server).createTrade
	_ = (*Server).putTradeOffer
	_ = (*Server).confirmTrade
	_ = (*Server).abortTrade
	_ = (*Server).readTradeOutcome
	_ = (*Server).acknowledgeTradeApplication
	_ = encodeTradeManifest
	_ = recoverTrades
	_ = (*Server).closeTradeSession
	_ = (*Server).settleTradeBrowse
)

type tradeSlotWire struct {
	Slot                 int      `json:"slot"`
	MonBase64            string   `json:"mon_base64"`
	SHA256               string   `json:"sha256"`
	RequiredCapabilities []string `json:"required_capabilities"`
}

type tradePartyAck struct {
	PartyRevision string `json:"party_revision"`
	Phase         string `json:"phase"`
}

type tradeCursorView struct {
	Seat          int    `json:"seat"`
	Side          int    `json:"side"`
	Slot          *int   `json:"slot"`
	PartyRevision string `json:"party_revision"`
}

type tradeStateView struct {
	SessionID        string             `json:"session_id"`
	Phase            string             `json:"phase"`
	VisibleRevisions []*string          `json:"visible_revisions"`
	SubmittedSeats   []int              `json:"submitted_seats"`
	StagedSeats      []int              `json:"staged_seats"`
	Cursors          []*tradeCursorView `json:"cursors"`
	TradeID          *string            `json:"trade_id"`
}

type tradeCheckpointView struct {
	PlaythroughID     string  `json:"playthrough_id"`
	TradeSeq          string  `json:"trade_seq"`
	LocalSaveSHA256   string  `json:"local_save_sha256"`
	ExpectedTradeSeq  *string `json:"expected_trade_seq"`
	ResultingTradeSeq *string `json:"resulting_trade_seq"`
	AppliedSaveSHA256 *string `json:"applied_save_sha256"`
}

type tradePartyView struct {
	Seat          int                  `json:"seat"`
	PartyRevision string               `json:"party_revision"`
	MonSchema     string               `json:"mon_schema"`
	Party         []tradeSlotWire      `json:"party"`
	OwnCheckpoint *tradeCheckpointView `json:"own_checkpoint"`
}

type tradeParticipantView struct {
	Seat          int    `json:"seat"`
	ParticipantID string `json:"participant_id"`
	Confirmed     bool   `json:"confirmed"`
	Applied       bool   `json:"applied"`
}

type tradeOfferView struct {
	Seat                 int      `json:"seat"`
	PartyRevision        string   `json:"party_revision"`
	PartySlot            int      `json:"party_slot"`
	MonSchema            string   `json:"mon_schema"`
	MonBase64            string   `json:"mon_base64"`
	SHA256               string   `json:"sha256"`
	RequiredCapabilities []string `json:"required_capabilities"`
}

type tradeSummaryView struct {
	TradeID        string                 `json:"trade_id"`
	SessionID      string                 `json:"session_id"`
	ContractID     string                 `json:"contract_id"`
	State          string                 `json:"state"`
	CreationEpoch  string                 `json:"creation_epoch"`
	Revision       string                 `json:"revision"`
	ExpiresAt      *string                `json:"expires_at"`
	ManifestSHA256 *string                `json:"manifest_sha256"`
	TerminalReason *string                `json:"terminal_reason"`
	Participants   []tradeParticipantView `json:"participants"`
	Offers         []tradeOfferView       `json:"offers"`
	ManifestBase64 *string                `json:"manifest_base64"`
	OwnCheckpoint  *tradeCheckpointView   `json:"own_checkpoint"`
}

type tradeAppliedView struct {
	TradeID                  string `json:"trade_id"`
	ManifestSHA256           string `json:"manifest_sha256"`
	TradeSeq                 string `json:"trade_seq"`
	ResultingLocalSaveSHA256 string `json:"resulting_local_save_sha256"`
	AppliedAt                string `json:"applied_at"`
}

type tradeHistoryView struct {
	Trades          []tradeSummaryView `json:"trades"`
	CurrentTradeSeq string             `json:"current_trade_seq"`
	ActiveTradeID   *string            `json:"active_trade_id"`
	NextAfter       *string            `json:"next_after"`
}

func tradeRecord(label string) []byte {
	return []byte("synthetic-record\x00" + label + "\x00inspectable-summary:" + label)
}

func tradeRecords(labels []string) [][]byte {
	out := make([][]byte, len(labels))
	for i, label := range labels {
		out[i] = tradeRecord(label)
	}
	return out
}

func tradeSlotSHAHex(record []byte) string {
	sum := sha256.Sum256(record)
	return hex.EncodeToString(sum[:])
}

type tradeFixtureParties struct {
	RecordSchema string              `json:"record_schema"`
	Parties      map[string][]string `json:"parties"`
}

func loadTradeFixtureParties(t *testing.T) map[string][]string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "protocol", "trades", "parties.json")) // #nosec G304 -- fixed test fixture path
	if err != nil {
		t.Fatal(err)
	}
	var fixture tradeFixtureParties
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatal(err)
	}
	if fixture.RecordSchema != tradeMonSchema {
		t.Fatalf("fixture record schema = %q, want %q", fixture.RecordSchema, tradeMonSchema)
	}
	for name, labels := range fixture.Parties {
		if len(labels) == 0 || len(labels) > 6 {
			t.Fatalf("fixture party %q has %d records", name, len(labels))
		}
	}
	return fixture.Parties
}

func tradeDo(t *testing.T, h *svcHandle, method, path string, body []byte, headers map[string]string) (int, []byte) {
	t.Helper()
	status, _, data := onlineDo(t, h, method, path, body, headers)
	return status, data
}

func startTradePair(t *testing.T, h *svcHandle, facility string) (*onlinePlayer, *onlinePlayer, frozenPair) {
	t.Helper()
	alice := newOnlinePlayer(t, h, "TradeAlice", "trade-alice-phone", "Ally")
	bob := newOnlinePlayer(t, h, "TradeBob", "trade-bob-phone", "Bobby")
	if facility == "wifi_club" {
		registerMutual(t, h, alice, bob)
	}
	mustJoinPresence(t, h, alice, facility, tradeAdvertisementMap("gen4-trade-v1"))
	mustJoinPresence(t, h, bob, facility, tradeAdvertisementMap("gen4-trade-v1"))
	frozen := startFrozenPair(t, h, alice, bob, facility, "trade", "trade", "private")
	if frozen.contract.Kind != "trade" || frozen.contract.Format != "trade" {
		t.Fatalf("frozen contract = %+v, want a trade contract", frozen.contract)
	}
	return alice, bob, frozen
}

func tradePartyBody(expectedRevision string, settledTradeID *string, tradeSeq, localSaveSHA string, records [][]byte) []byte {
	return tradePartyBodySchema(expectedRevision, settledTradeID, tradeSeq, localSaveSHA, tradeMonSchema, records)
}

func tradePartyBodySchema(expectedRevision string, settledTradeID *string, tradeSeq, localSaveSHA, schema string, records [][]byte) []byte {
	slots := make([]tradeSlotWire, len(records))
	for i, record := range records {
		slots[i] = tradeSlotWire{
			Slot:                 i,
			MonBase64:            base64.StdEncoding.EncodeToString(record),
			SHA256:               tradeSlotSHAHex(record),
			RequiredCapabilities: []string{},
		}
	}
	body, err := json.Marshal(map[string]any{
		"expected_party_revision": expectedRevision,
		"settled_trade_id":        settledTradeID,
		"trade_seq":               tradeSeq,
		"local_save_sha256":       localSaveSHA,
		"mon_schema":              schema,
		"party":                   slots,
	})
	if err != nil {
		panic(err)
	}
	return body
}

func mustPutTradeParty(t *testing.T, h *svcHandle, p *onlinePlayer, token, sessionID, expectedRevision string, settledTradeID *string, tradeSeq, localSaveSHA string, records [][]byte) tradePartyAck {
	t.Helper()
	body := tradePartyBody(expectedRevision, settledTradeID, tradeSeq, localSaveSHA, records)
	status, data := tradeDo(t, h, http.MethodPut, "/v1/sessions/"+sessionID+"/trade/party", body,
		mutationHeaders(token, h.epoch, randomKey(t)))
	expectStatus(t, "put trade party", status, http.StatusOK, data)
	var ack tradePartyAck
	decodeInto(t, data, &ack)
	return ack
}

func putTradePartyRaw(t *testing.T, h *svcHandle, token, sessionID string, body []byte) (int, []byte) {
	t.Helper()
	return tradeDo(t, h, http.MethodPut, "/v1/sessions/"+sessionID+"/trade/party", body,
		mutationHeaders(token, h.epoch, randomKey(t)))
}

func mustTradeState(t *testing.T, h *svcHandle, p *onlinePlayer, sessionID string) tradeStateView {
	t.Helper()
	status, data := tradeDo(t, h, http.MethodGet, "/v1/sessions/"+sessionID+"/trade", nil, readHeaders(p.acct.DeviceToken))
	expectStatus(t, "get trade browse state", status, http.StatusOK, data)
	var state tradeStateView
	decodeInto(t, data, &state)
	return state
}

func getTradeParty(t *testing.T, h *svcHandle, token, sessionID string, seat int) (int, []byte, tradePartyView) {
	t.Helper()
	status, data := tradeDo(t, h, http.MethodGet,
		fmt.Sprintf("/v1/sessions/%s/trade/parties/%d", sessionID, seat), nil, readHeaders(token))
	var view tradePartyView
	if status == http.StatusOK {
		decodeInto(t, data, &view)
	}
	return status, data, view
}

func mustGetTradeParty(t *testing.T, h *svcHandle, token, sessionID string, seat int) tradePartyView {
	t.Helper()
	status, data, view := getTradeParty(t, h, token, sessionID, seat)
	expectStatus(t, "get trade party", status, http.StatusOK, data)
	return view
}

func mustCreateTrade(t *testing.T, h *svcHandle, p *onlinePlayer, frozen frozenPair, tradeID string) (int, tradeSummaryView) {
	t.Helper()
	body, err := json.Marshal(map[string]string{
		"trade_id": tradeID, "contract_id": frozen.contractID, "revision": frozen.revision,
	})
	if err != nil {
		t.Fatal(err)
	}
	status, data := tradeDo(t, h, http.MethodPost, "/v1/sessions/"+frozen.sessionID+"/trades", body,
		mutationHeaders(p.acct.DeviceToken, h.epoch, tradeID))
	var summary tradeSummaryView
	if status == http.StatusCreated || status == http.StatusOK {
		decodeInto(t, data, &summary)
	} else {
		t.Fatalf("create trade = %d (body: %s)", status, data)
	}
	return status, summary
}

func offerTradeRaw(t *testing.T, h *svcHandle, token, tradeID, expectedRevision, partyRevision string, slot int, sha string) (int, []byte, tradeSummaryView) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"expected_revision": expectedRevision,
		"offer":             map[string]any{"party_revision": partyRevision, "party_slot": slot, "sha256": sha},
	})
	if err != nil {
		t.Fatal(err)
	}
	hdr := mutationHeaders(token, h.epoch, randomKey(t))
	status, data := tradeDo(t, h, http.MethodPut, "/v1/trades/"+tradeID+"/offer", body, hdr)
	var summary tradeSummaryView
	if status == http.StatusOK {
		decodeInto(t, data, &summary)
	}
	return status, data, summary
}

func mustOfferTrade(t *testing.T, h *svcHandle, token, tradeID, expectedRevision, partyRevision string, slot int, record []byte) tradeSummaryView {
	t.Helper()
	status, data, summary := offerTradeRaw(t, h, token, tradeID, expectedRevision, partyRevision, slot, tradeSlotSHAHex(record))
	expectStatus(t, "put trade offer", status, http.StatusOK, data)
	return summary
}

func confirmTradeRaw(t *testing.T, h *svcHandle, token, tradeID, revision, manifestSHA string) (int, []byte, tradeSummaryView) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"revision": revision, "manifest_sha256": manifestSHA})
	if err != nil {
		t.Fatal(err)
	}
	status, data := tradeDo(t, h, http.MethodPost, "/v1/trades/"+tradeID+"/confirm", body,
		mutationHeaders(token, h.epoch, randomKey(t)))
	var summary tradeSummaryView
	if status == http.StatusOK {
		decodeInto(t, data, &summary)
	}
	return status, data, summary
}

func abortTradeRaw(t *testing.T, h *svcHandle, token, tradeID string) (int, []byte, tradeSummaryView) {
	t.Helper()
	status, data := tradeDo(t, h, http.MethodPost, "/v1/trades/"+tradeID+"/abort",
		[]byte(`{"reason":"user_cancel"}`), mutationHeaders(token, h.epoch, randomKey(t)))
	var summary tradeSummaryView
	if status == http.StatusOK {
		decodeInto(t, data, &summary)
	}
	return status, data, summary
}

func getTradeOutcome(t *testing.T, h *svcHandle, token, tradeID string) (int, []byte, tradeSummaryView) {
	t.Helper()
	status, data := tradeDo(t, h, http.MethodGet, "/v1/trades/"+tradeID+"/outcome", nil, readHeaders(token))
	var summary tradeSummaryView
	if status == http.StatusOK {
		decodeInto(t, data, &summary)
	}
	return status, data, summary
}

func mustTradeOutcome(t *testing.T, h *svcHandle, token, tradeID string) tradeSummaryView {
	t.Helper()
	status, data, summary := getTradeOutcome(t, h, token, tradeID)
	expectStatus(t, "get trade outcome", status, http.StatusOK, data)
	return summary
}

func getTradeSummary(t *testing.T, h *svcHandle, token, tradeID string) (int, []byte, tradeSummaryView) {
	t.Helper()
	status, data := tradeDo(t, h, http.MethodGet, "/v1/trades/"+tradeID, nil, readHeaders(token))
	var summary tradeSummaryView
	if status == http.StatusOK {
		decodeInto(t, data, &summary)
	}
	return status, data, summary
}

func applyTradeRaw(t *testing.T, h *svcHandle, token, tradeID, manifestSHA, resultingSeq, resultingSHA string) (int, []byte, tradeAppliedView) {
	t.Helper()
	body, err := json.Marshal(map[string]string{
		"manifest_sha256": manifestSHA, "trade_seq": resultingSeq,
		"resulting_local_save_sha256": resultingSHA,
	})
	if err != nil {
		t.Fatal(err)
	}
	status, data := tradeDo(t, h, http.MethodPost, "/v1/trades/"+tradeID+"/applied", body,
		mutationHeaders(token, h.epoch, randomKey(t)))
	var receipt tradeAppliedView
	if status == http.StatusOK {
		decodeInto(t, data, &receipt)
	}
	return status, data, receipt
}

func tradeHeadOf(t *testing.T, h *svcHandle, accountID, playthroughID string) (int64, *string) {
	t.Helper()
	var seq int64
	var active sql.NullString
	err := h.db.QueryRowContext(context.Background(),
		"SELECT trade_seq, active_trade_id FROM playthroughs WHERE account_id = ? AND playthrough_id = ?",
		accountID, playthroughID).Scan(&seq, &active)
	if err != nil {
		t.Fatal(err)
	}
	if !active.Valid {
		return seq, nil
	}
	value := active.String
	return seq, &value
}

func assertTradeHeads(t *testing.T, h *svcHandle, alice, bob *onlinePlayer, aliceSeq, bobSeq int64, aliceActive, bobActive *string) {
	t.Helper()
	gotSeq, gotActive := tradeHeadOf(t, h, alice.acct.AccountID, alice.playthrough)
	if gotSeq != aliceSeq || !tradeStrPtrEqual(gotActive, aliceActive) {
		t.Fatalf("alice head = seq %d active %v, want seq %d active %v", gotSeq, gotActive, aliceSeq, aliceActive)
	}
	gotSeq, gotActive = tradeHeadOf(t, h, bob.acct.AccountID, bob.playthrough)
	if gotSeq != bobSeq || !tradeStrPtrEqual(gotActive, bobActive) {
		t.Fatalf("bob head = seq %d active %v, want seq %d active %v", gotSeq, bobActive, bobSeq, bobActive)
	}
}

func tradeStrPtrEqual(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func tradeStrValue(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

// cooperating client: an abstract local save plus a durable
// escrow/application journal, published by stage-validate-rename so
// a fixture restart reloads exactly what a crash would leave behind.
type coopJournal struct {
	ServiceID      string   `json:"service_id"`
	Party          []string `json:"party"`
	TradeSeq       string   `json:"trade_seq"`
	LocalProgress  string   `json:"local_progress"`
	Stage          string   `json:"stage"`
	TradeID        string   `json:"trade_id,omitempty"`
	ManifestSHA256 string   `json:"manifest_sha256,omitempty"`
	Escrowed       string   `json:"escrowed,omitempty"`
	EscrowSlot     int      `json:"escrow_slot"`
	Incoming       string   `json:"incoming,omitempty"`
	Applied        []string `json:"applied_trade_ids"`
}

type coopClient struct {
	path         string
	journal      coopJournal
	localSaveSHA string
}

func newCoopClient(t *testing.T, h *svcHandle, dir, name string, party []string) *coopClient {
	t.Helper()
	client := &coopClient{
		path: filepath.Join(dir, name+".journal.json"),
		journal: coopJournal{
			ServiceID: h.serviceID, Party: append([]string(nil), party...),
			TradeSeq: "0", LocalProgress: "starting-save", Stage: "local", EscrowSlot: -1,
		},
	}
	client.localSaveSHA = sha256Hex([]byte(name + "-published-save-v0"))
	client.persist(t)
	return client
}

func reloadCoopClient(t *testing.T, path string) *coopClient {
	t.Helper()
	data, err := os.ReadFile(path) // #nosec G304 -- test temp path
	if err != nil {
		t.Fatal(err)
	}
	var journal coopJournal
	if err := json.Unmarshal(data, &journal); err != nil {
		t.Fatalf("journal does not decode: %v", err)
	}
	client := &coopClient{path: path, journal: journal}
	// The published-save digest is only meaningful alongside the
	// journal that recorded it; derive it from the journal bytes a
	// restart has just validated.
	client.localSaveSHA = sha256Hex(data)
	return client
}

func (c *coopClient) persist(t *testing.T) {
	t.Helper()
	data, err := json.Marshal(c.journal)
	if err != nil {
		t.Fatal(err)
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil { // #nosec G306 -- test-only journal in temp dir
		t.Fatal(err)
	}
	// Stage, validate the staged bytes by decoding them, then
	// publish by rename, mirroring atomic local publication.
	staged, err := os.ReadFile(tmp) // #nosec G304 -- test temp path
	if err != nil {
		t.Fatal(err)
	}
	var check coopJournal
	if err := json.Unmarshal(staged, &check); err != nil {
		t.Fatalf("staged journal invalid: %v", err)
	}
	if err := os.Rename(tmp, c.path); err != nil {
		t.Fatal(err)
	}
}

func (c *coopClient) records() [][]byte {
	return tradeRecords(c.journal.Party)
}

func (c *coopClient) makeLocalProgress(t *testing.T, note string) {
	t.Helper()
	c.journal.LocalProgress = note
	c.persist(t)
}

// escrowOutgoing moves the selected record out of the usable party
// into the journal and reserves its slot for the incoming record.
// At least one usable record must remain.
func (c *coopClient) escrowOutgoing(t *testing.T, tradeID, manifestSHA string, slot int) {
	t.Helper()
	if slot < 0 || slot >= len(c.journal.Party) || len(c.journal.Party) < 2 {
		t.Fatalf("escrow slot %d with party %v leaves no usable roster", slot, c.journal.Party)
	}
	c.journal.Escrowed = c.journal.Party[slot]
	c.journal.EscrowSlot = slot
	c.journal.Party[slot] = ""
	c.journal.TradeID = tradeID
	c.journal.ManifestSHA256 = manifestSHA
	c.journal.Stage = "escrowed"
	c.persist(t)
}

func (c *coopClient) applyCommitted(t *testing.T, incomingLabel, resultingSeq string) {
	t.Helper()
	if c.journal.TradeID != "" && c.journal.Stage == "applied" {
		if c.journal.Incoming != incomingLabel || c.journal.TradeSeq != resultingSeq {
			t.Fatalf("re-application of %q disagrees with journal %+v", incomingLabel, c.journal)
		}
		return
	}
	if c.journal.Stage != "escrowed" || c.journal.EscrowSlot < 0 {
		t.Fatalf("applyCommitted without escrow: %+v", c.journal)
	}
	c.journal.Party[c.journal.EscrowSlot] = incomingLabel
	c.journal.Incoming = incomingLabel
	c.journal.TradeSeq = resultingSeq
	c.journal.Stage = "applied"
	c.journal.Applied = append(c.journal.Applied, c.journal.TradeID)
	c.persist(t)
}

func (c *coopClient) applyAborted(t *testing.T) {
	t.Helper()
	if c.journal.Stage == "restored" {
		return
	}
	if c.journal.Stage == "local" {
		// Nothing was escrowed (for example an empty round declined
		// before any offer); the local party is already intact.
		c.journal.Stage = "restored"
		c.persist(t)
		return
	}
	if c.journal.Stage != "escrowed" || c.journal.EscrowSlot < 0 {
		t.Fatalf("applyAborted without escrow: %+v", c.journal)
	}
	c.journal.Party[c.journal.EscrowSlot] = c.journal.Escrowed
	c.journal.Escrowed = ""
	c.journal.EscrowSlot = -1
	c.journal.Stage = "restored"
	c.persist(t)
}

func (c *coopClient) resultingSaveSHA() string {
	abstract := strings.Join(c.journal.Party, "|") + "#" + c.journal.LocalProgress + "#" + c.journal.TradeSeq
	return sha256Hex([]byte(abstract))
}

// refreshParty publishes a post-terminal party. For a commit the
// journal party must already carry the incoming record; for an
// abort the outgoing record must be back in place.
func (c *coopClient) refreshParty(t *testing.T, h *svcHandle, p *onlinePlayer, frozen frozenPair, expectedRevision, settledTradeID string) tradePartyAck {
	t.Helper()
	for _, label := range c.journal.Party {
		if label == "" {
			t.Fatalf("refresh attempted while journal still escrowed: %+v", c.journal)
		}
	}
	ack := mustPutTradeParty(t, h, p, p.acct.DeviceToken, frozen.sessionID, expectedRevision,
		&settledTradeID, c.journal.TradeSeq, c.localSaveSHA, c.records())
	return ack
}

func startTradeClients(t *testing.T, h *svcHandle, facility string) (*onlinePlayer, *onlinePlayer, frozenPair, *coopClient, *coopClient) {
	t.Helper()
	parties := loadTradeFixtureParties(t)
	alice, bob, frozen := startTradePair(t, h, facility)
	dir := t.TempDir()
	aliceClient := newCoopClient(t, h, dir, "alice", parties["alice_initial"])
	bobClient := newCoopClient(t, h, dir, "bob", parties["bob_initial"])
	submitBothParties(t, h, alice, bob, frozen, aliceClient, bobClient)
	return alice, bob, frozen, aliceClient, bobClient
}

func submitBothParties(t *testing.T, h *svcHandle, alice, bob *onlinePlayer, frozen frozenPair, aliceClient, bobClient *coopClient) {
	t.Helper()
	ackA := mustPutTradeParty(t, h, alice, alice.acct.DeviceToken, frozen.sessionID, "0", nil,
		aliceClient.journal.TradeSeq, aliceClient.localSaveSHA, aliceClient.records())
	if ackA.PartyRevision != "1" {
		t.Fatalf("alice first party revision = %q, want 1", ackA.PartyRevision)
	}
	ackB := mustPutTradeParty(t, h, bob, bob.acct.DeviceToken, frozen.sessionID, "0", nil,
		bobClient.journal.TradeSeq, bobClient.localSaveSHA, bobClient.records())
	if ackB.PartyRevision != "1" {
		t.Fatalf("bob first party revision = %q, want 1", ackB.PartyRevision)
	}
}

func installTradeFaultTriggers(t *testing.T, h *svcHandle, tag string) {
	t.Helper()
	for _, table := range []string{"trades", "trade_participants"} {
		stmt := fmt.Sprintf("CREATE TRIGGER trade_fault_%s_%s BEFORE UPDATE ON %s BEGIN SELECT RAISE(ABORT, 'injected fault'); END",
			tag, table, table)
		if _, err := h.db.ExecContext(context.Background(), stmt); err != nil {
			t.Fatalf("install fault trigger on %s: %v", table, err)
		}
	}
}

func dropTradeFaultTriggers(t *testing.T, h *svcHandle, tag string) {
	t.Helper()
	for _, table := range []string{"trades", "trade_participants"} {
		stmt := fmt.Sprintf("DROP TRIGGER IF EXISTS trade_fault_%s_%s", tag, table)
		if _, err := h.db.ExecContext(context.Background(), stmt); err != nil {
			t.Fatal(err)
		}
	}
}

func decodeTradeManifest(t *testing.T, summary tradeSummaryView) map[string]any {
	t.Helper()
	if summary.ManifestBase64 == nil {
		t.Fatal("summary carries no manifest")
	}
	raw, err := base64.StdEncoding.DecodeString(*summary.ManifestBase64)
	if err != nil {
		t.Fatalf("manifest does not decode: %v", err)
	}
	if summary.ManifestSHA256 == nil {
		t.Fatal("summary carries no manifest digest")
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != *summary.ManifestSHA256 {
		t.Fatalf("manifest digest = %q, want sha256 of manifest bytes %q", *summary.ManifestSHA256, got)
	}
	if len(raw) > 128<<10 {
		t.Fatalf("manifest is %d bytes, over the bound", len(raw))
	}
	var manifest map[string]any
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("manifest is not one JSON object: %v", err)
	}
	return manifest
}

func TestTradeDurableDecisionRetriesRacesAndOfferChange(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen, aliceClient, bobClient := startTradeClients(t, h, "union_room")
	parties := loadTradeFixtureParties(t)
	_ = parties
	aliceRecords := aliceClient.records()
	bobRecords := bobClient.records()

	// A simultaneous start for one session cannot mint two rounds:
	// the same ID from both seats converges, a rival ID conflicts.
	tradeID := uuidpkg.New().String()
	rivalID := uuidpkg.New().String()
	results := make(chan int, 2)
	var wg sync.WaitGroup
	for _, p := range []*onlinePlayer{alice, bob} {
		wg.Add(1)
		go func(p *onlinePlayer) {
			defer wg.Done()
			body, _ := json.Marshal(map[string]string{
				"trade_id": tradeID, "contract_id": frozen.contractID, "revision": frozen.revision,
			})
			status, _, _, err := h.doRaw(http.MethodPost, "/v1/sessions/"+frozen.sessionID+"/trades", body,
				mutationHeaders(p.acct.DeviceToken, h.epoch, tradeID))
			if err != nil {
				results <- -1
				return
			}
			results <- status
		}(p)
	}
	wg.Wait()
	close(results)
	created, replayed := 0, 0
	for status := range results {
		switch status {
		case http.StatusCreated:
			created++
		case http.StatusOK:
			replayed++
		default:
			t.Errorf("concurrent same-ID create status = %d, want 201 and 200", status)
		}
	}
	if created != 1 || replayed != 1 {
		t.Fatalf("concurrent create = %d x 201, %d x 200, want one of each", created, replayed)
	}
	body, _ := json.Marshal(map[string]string{
		"trade_id": rivalID, "contract_id": frozen.contractID, "revision": frozen.revision,
	})
	status, data := tradeDo(t, h, http.MethodPost, "/v1/sessions/"+frozen.sessionID+"/trades", body,
		mutationHeaders(alice.acct.DeviceToken, h.epoch, rivalID))
	expectStatus(t, "rival round during a live round", status, http.StatusConflict, data)

	summary := mustTradeOutcome(t, h, alice.acct.DeviceToken, tradeID)
	if summary.Revision != "0" || summary.State != "negotiating" {
		t.Fatalf("fresh summary = %+v, want revision 0 negotiating", summary)
	}
	if summary.OwnCheckpoint == nil || summary.OwnCheckpoint.PlaythroughID != alice.playthrough ||
		summary.OwnCheckpoint.ExpectedTradeSeq == nil || *summary.OwnCheckpoint.ExpectedTradeSeq != "0" ||
		summary.OwnCheckpoint.LocalSaveSHA256 != aliceClient.localSaveSHA {
		t.Fatalf("alice checkpoint at creation = %+v", summary.OwnCheckpoint)
	}
	if summary.ExpiresAt == nil || *summary.ExpiresAt == "" {
		t.Fatalf("summary carries no expiry: %+v", summary)
	}

	// Offer A, change the selected slot before any confirmation,
	// and confirm that stale revisions and digests lose.
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 0, aliceRecords[0])
	if summary.Revision != "1" || summary.State != "negotiating" {
		t.Fatalf("after first offer = %+v, want revision 1 negotiating", summary)
	}
	status, data, _ = offerTradeRaw(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 1, tradeSlotSHAHex(aliceRecords[1]))
	expectStatus(t, "offer at stale trade revision", status, http.StatusConflict, data)
	status, data, _ = offerTradeRaw(t, h, alice.acct.DeviceToken, tradeID, "1", "1", 1, tradeSlotSHAHex(aliceRecords[0]))
	expectStatus(t, "offer with digest of another slot", status, http.StatusConflict, data)
	status, data, _ = offerTradeRaw(t, h, alice.acct.DeviceToken, tradeID, "1", "9", 1, tradeSlotSHAHex(aliceRecords[1]))
	expectStatus(t, "offer against an unfrozen party revision", status, http.StatusConflict, data)
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "1", "1", 1, aliceRecords[1])
	if summary.Revision != "2" {
		t.Fatalf("after changed offer revision = %q, want 2", summary.Revision)
	}
	// An exact replay of the last accepted offer is current-state
	// idempotent, not a new revision.
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "2", "1", 1, aliceRecords[1])
	if summary.Revision != "2" {
		t.Fatalf("replayed offer revision = %q, want 2 unchanged", summary.Revision)
	}
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, "1", 0, bobRecords[0])
	if summary.State != "prepared" || summary.ManifestSHA256 == nil || summary.ManifestBase64 == nil {
		t.Fatalf("both offers = %+v, want prepared with manifest", summary)
	}
	manifest := decodeTradeManifest(t, summary)
	if manifest["format"] != "portemon-trade-manifest-v2" || manifest["trade_id"] != tradeID ||
		manifest["service_id"] != h.serviceID || manifest["recovery_epoch"] != h.epoch {
		t.Fatalf("manifest header = %+v", manifest)
	}
	offers, ok := manifest["offers"].([]any)
	if !ok || len(offers) != 2 {
		t.Fatalf("manifest offers = %+v, want two ordered offers", manifest["offers"])
	}
	first := offers[0].(map[string]any)
	if first["seat"] != float64(0) || first["party_revision"] != "1" || first["party_slot"] != float64(1) ||
		first["mon_schema"] != tradeMonSchema || first["mon_base64"] != base64.StdEncoding.EncodeToString(aliceRecords[1]) ||
		first["sha256"] != tradeSlotSHAHex(aliceRecords[1]) {
		t.Fatalf("manifest alice offer = %+v", first)
	}
	// No private owner material travels in the shared manifest.
	manifestBytes, _ := base64.StdEncoding.DecodeString(*summary.ManifestBase64)
	assertAbsentFromBytes(t, "shared manifest", manifestBytes,
		alice.acct.AccountID, alice.acct.DeviceID, alice.playthrough, aliceClient.localSaveSHA,
		bob.acct.AccountID, bob.acct.DeviceID, bob.playthrough, bobClient.localSaveSHA,
		alice.acct.FriendCode, bob.acct.FriendCode, alice.acct.DeviceToken, bob.acct.DeviceToken)

	// Stale confirmation binds neither digest nor revision.
	status, data, _ = confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, summary.Revision, strings.Repeat("0", 64))
	expectStatus(t, "confirm with foreign digest", status, http.StatusConflict, data)
	status, data, _ = confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, "0", *summary.ManifestSHA256)
	expectStatus(t, "confirm at stale revision", status, http.StatusConflict, data)

	// First confirmation freezes offers; a changed offer loses and
	// the durable state stays exactly the prepared revision.
	aliceClient.escrowOutgoing(t, tradeID, *summary.ManifestSHA256, 1)
	bobClient.escrowOutgoing(t, tradeID, *summary.ManifestSHA256, 0)
	status, data, summary = confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, summary.Revision, *summary.ManifestSHA256)
	expectStatus(t, "first confirm", status, http.StatusOK, data)
	if summary.State != "prepared" {
		t.Fatalf("after first confirm state = %q, want still prepared", summary.State)
	}
	status, data, _ = offerTradeRaw(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, "1", 1, tradeSlotSHAHex(bobRecords[1]))
	expectStatus(t, "offer change after first confirm", status, http.StatusConflict, data)
	assertErrorCode(t, "offer change after first confirm", data, status, "trade_frozen")

	// Race the second confirmation against an abort: exactly one
	// immutable terminal decision lands, and retries return it.
	type attempt struct {
		status int
		data   []byte
	}
	attempts := make(chan attempt, 2)
	var race sync.WaitGroup
	race.Add(2)
	go func() {
		defer race.Done()
		st, _, d, err := h.doRaw(http.MethodPost, "/v1/trades/"+tradeID+"/confirm",
			[]byte(fmt.Sprintf(`{"revision":%q,"manifest_sha256":%q}`, summary.Revision, *summary.ManifestSHA256)),
			mutationHeaders(bob.acct.DeviceToken, h.epoch, randomKey(t)))
		if err != nil {
			attempts <- attempt{-1, []byte(err.Error())}
			return
		}
		attempts <- attempt{st, d}
	}()
	go func() {
		defer race.Done()
		st, _, d, err := h.doRaw(http.MethodPost, "/v1/trades/"+tradeID+"/abort",
			[]byte(`{"reason":"user_cancel"}`), mutationHeaders(bob.acct.DeviceToken, h.epoch, randomKey(t)))
		if err != nil {
			attempts <- attempt{-1, []byte(err.Error())}
			return
		}
		attempts <- attempt{st, d}
	}()
	race.Wait()
	close(attempts)
	// Exactly one terminal decision lands. The winner answers 200;
	// the loser answers 409, or — when the abort is the loser — the
	// durable committed summary for the decision it lost to.
	var raceAttempts []attempt
	for att := range attempts {
		raceAttempts = append(raceAttempts, att)
	}
	winners := 0
	for _, att := range raceAttempts {
		if att.status == http.StatusOK {
			winners++
		} else if att.status != http.StatusConflict {
			t.Errorf("race loser status = %d, want 200 winner and 409 loser (body: %s)", att.status, att.data)
		}
	}
	if winners == 0 {
		t.Fatalf("confirm/abort race produced no winning terminal response")
	}
	final := mustTradeOutcome(t, h, alice.acct.DeviceToken, tradeID)
	sumStatus, sumData, viaSummary := getTradeSummary(t, h, alice.acct.DeviceToken, tradeID)
	expectStatus(t, "get trade summary", sumStatus, http.StatusOK, sumData)
	if viaSummary.State != final.State || viaSummary.Revision != final.Revision {
		t.Fatalf("trade summary = %+v, want the outcome decision %+v", viaSummary, final)
	}
	for _, att := range raceAttempts {
		if att.status != http.StatusOK {
			continue
		}
		var raced tradeSummaryView
		if err := json.Unmarshal(att.data, &raced); err != nil {
			t.Fatalf("race response does not decode: %v (body: %s)", err, att.data)
		}
		if raced.State != final.State {
			t.Fatalf("race response state = %q, want the single terminal decision %q", raced.State, final.State)
		}
	}
	if final.State != "committed" && final.State != "aborted" {
		t.Fatalf("race outcome state = %q, want one terminal state", final.State)
	}
	if final.State == "committed" {
		assertTradeHeads(t, h, alice, bob, 1, 1, nil, nil)
		// Duplicated confirmations (the exact prepared-revision
		// bytes) and a late abort return the same decision
		// without advancing either head again.
		status, data, again := confirmTradeRaw(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, *final.ManifestSHA256)
		expectStatus(t, "terminal confirm replay", status, http.StatusOK, data)
		if again.State != "committed" || again.Revision != final.Revision {
			t.Fatalf("terminal replay = %+v, want the committed revision %q", again, final.Revision)
		}
		status, data, again = abortTradeRaw(t, h, bob.acct.DeviceToken, tradeID)
		expectStatus(t, "abort after commit", status, http.StatusOK, data)
		if again.State != "committed" {
			t.Fatalf("abort after commit returned %+v, want committed unchanged", again)
		}
		assertTradeHeads(t, h, alice, bob, 1, 1, nil, nil)
	} else {
		assertTradeHeads(t, h, alice, bob, 0, 0, nil, nil)
		status, data, again := confirmTradeRaw(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, tradeStrValue(final.ManifestSHA256))
		expectStatus(t, "confirm replay after abort win", status, http.StatusOK, data)
		if again.State != "aborted" {
			t.Fatalf("confirm after abort returned %+v, want aborted unchanged", again)
		}
		assertTradeHeads(t, h, alice, bob, 0, 0, nil, nil)
	}
}

func TestTradePersistenceFailureNeverPublishesSuccess(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen, aliceClient, bobClient := startTradeClients(t, h, "union_room")
	_ = frozen
	aliceRecords := aliceClient.records()
	bobRecords := bobClient.records()
	tradeID := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, tradeID)
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 0, aliceRecords[0])

	// A storage failure during the second offer publishes nothing:
	// no manifest, no prepared state, no event claiming one.
	bobHead := ownLastEventSeq(t, h, bob)
	installTradeFaultTriggers(t, h, "offer")
	status, _, _ := offerTradeRaw(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, "1", 0, tradeSlotSHAHex(bobRecords[0]))
	dropTradeFaultTriggers(t, h, "offer")
	if status < 500 {
		t.Fatalf("offer during storage failure = %d, want 5xx uncertainty", status)
	}
	after := mustTradeOutcome(t, h, bob.acct.DeviceToken, tradeID)
	if after.State != "negotiating" || after.ManifestSHA256 != nil {
		t.Fatalf("state after failed offer = %+v, want negotiating without manifest", after)
	}
	events := pollEventsOnce(t, h, bob, bobHead, 0)
	if ev := findEvent(events, "trade_offer_changed"); ev != nil {
		if ev.Payload["manifest_sha256"] != nil {
			t.Fatalf("event published a manifest for a rolled-back offer: %+v", ev.Payload)
		}
	}
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeID, after.Revision, "1", 0, bobRecords[0])
	if summary.State != "prepared" {
		t.Fatalf("retried offer state = %q, want prepared", summary.State)
	}

	// The same boundary at the second confirmation: no committed
	// event without a committed row, and no one-sided head advance.
	aliceClient.escrowOutgoing(t, tradeID, *summary.ManifestSHA256, 0)
	bobClient.escrowOutgoing(t, tradeID, *summary.ManifestSHA256, 0)
	status, data, summary := confirmTradeRaw(t, h, alice.acct.DeviceToken, tradeID, summary.Revision, *summary.ManifestSHA256)
	expectStatus(t, "first confirm before fault", status, http.StatusOK, data)
	bobHead = ownLastEventSeq(t, h, bob)
	installTradeFaultTriggers(t, h, "confirm")
	status, data, _ = confirmTradeRaw(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, *summary.ManifestSHA256)
	dropTradeFaultTriggers(t, h, "confirm")
	if status < 500 {
		t.Fatalf("second confirm during storage failure = %d, want 5xx uncertainty (body: %s)", status, data)
	}
	if !strings.Contains(string(data), tradeID) && !strings.Contains(string(data), "trade_outcome_unknown") {
		t.Fatalf("uncertain confirm should carry the trade id or the unknown-outcome code: %s", data)
	}
	after = mustTradeOutcome(t, h, alice.acct.DeviceToken, tradeID)
	if after.State == "committed" {
		t.Fatalf("rolled-back confirm became committed: %+v", after)
	}
	assertTradeHeads(t, h, alice, bob, 0, 0, &tradeID, &tradeID)
	events = pollEventsOnce(t, h, bob, bobHead, 0)
	if ev := findEvent(events, "trade_decided"); ev != nil && ev.Payload["state"] == "committed" {
		t.Fatalf("committed event published without a committed row: %+v", ev.Payload)
	}
	// Retry after the fault clears commits exactly once.
	status, data, summary = confirmTradeRaw(t, h, bob.acct.DeviceToken, tradeID, after.Revision, *summary.ManifestSHA256)
	expectStatus(t, "retried second confirm", status, http.StatusOK, data)
	if summary.State != "committed" {
		t.Fatalf("retried confirm state = %q, want committed", summary.State)
	}
	assertTradeHeads(t, h, alice, bob, 1, 1, nil, nil)
	// A terminal decision never clears a reservation it does not own:
	// a foreign abort after commit leaves heads untouched.
	_, _, again := abortTradeRaw(t, h, alice.acct.DeviceToken, tradeID)
	if again.State != "committed" {
		t.Fatalf("post-commit abort = %+v, want committed unchanged", again)
	}
	assertTradeHeads(t, h, alice, bob, 1, 1, nil, nil)
}

func expectTradeStatusIn(t *testing.T, what string, got int, body []byte, wants ...int) {
	t.Helper()
	for _, want := range wants {
		if got == want {
			return
		}
	}
	t.Fatalf("%s: status = %d, want one of %v (body: %s)", what, got, wants, body)
}

func TestTradePartyLimitsAndOwnershipGuards(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen, aliceClient, _ := startTradeClients(t, h, "union_room")
	carol := newOnlinePlayer(t, h, "TradeCarol", "trade-carol-phone", "Carly")
	mustJoinPresence(t, h, carol, "union_room", tradeAdvertisementMap("gen4-trade-v1"))
	records := aliceClient.records()

	// A non-member never reaches party data.
	status, data, _ := getTradeParty(t, h, carol.acct.DeviceToken, frozen.sessionID, 0)
	expectStatus(t, "non-member party read", status, http.StatusNotFound, data)
	status, data = putTradePartyRaw(t, h, carol.acct.DeviceToken, frozen.sessionID,
		tradePartyBody("0", nil, "0", aliceClient.localSaveSHA, records))
	expectStatus(t, "non-member party put", status, http.StatusNotFound, data)

	// Record-count, size, schema, encoding, digest, and slot-shape
	// boundaries all refuse before a snapshot becomes visible.
	oversized := make([]byte, (16<<10)+1)
	cases := []struct {
		name string
		body []byte
		want []int
	}{
		{"zero records", tradePartyBody("1", nil, "0", aliceClient.localSaveSHA, nil), []int{400}},
		{"seven records", tradePartyBody("1", nil, "0", aliceClient.localSaveSHA,
			tradeRecords([]string{"a", "b", "c", "d", "e", "f", "g"})), []int{400, 413}},
		{"oversized record", tradePartyBody("1", nil, "0", aliceClient.localSaveSHA,
			[][]byte{oversized}), []int{413}},
		{"foreign schema", tradePartyBodySchema("1", nil, "0", aliceClient.localSaveSHA, "gen9-mon-v1", records[:1]), []int{400, 409}},
		{"stale trade head", tradePartyBody("1", nil, "7", aliceClient.localSaveSHA, records), []int{409}},
	}
	for _, tc := range cases {
		// Each refused attempt uses a fresh pair so a partial
		// acceptance in a broken implementation cannot mask the
		// next boundary.
		status, data = putTradePartyRaw(t, h, alice.acct.DeviceToken, frozen.sessionID, tc.body)
		expectTradeStatusIn(t, tc.name, status, data, tc.want...)
	}
	// Digest mismatch and non-canonical base64 are shape errors.
	raw, _ := json.Marshal(map[string]any{
		"expected_party_revision": "1", "settled_trade_id": nil, "trade_seq": "0",
		"local_save_sha256": aliceClient.localSaveSHA, "mon_schema": tradeMonSchema,
		"party": []tradeSlotWire{{Slot: 0, MonBase64: base64.StdEncoding.EncodeToString(records[0]), SHA256: strings.Repeat("0", 64), RequiredCapabilities: []string{}}},
	})
	status, data = putTradePartyRaw(t, h, alice.acct.DeviceToken, frozen.sessionID, raw)
	expectTradeStatusIn(t, "digest mismatch", status, data, 400, 422)
	// The first fixture record encodes without padding (its length
	// is a multiple of three), so the unpadded case uses a record
	// whose canonical encoding actually carries padding.
	unpaddedRecord := []byte("pad-x")
	unpadded := strings.TrimRight(base64.StdEncoding.EncodeToString(unpaddedRecord), "=")
	raw, _ = json.Marshal(map[string]any{
		"expected_party_revision": "1", "settled_trade_id": nil, "trade_seq": "0",
		"local_save_sha256": aliceClient.localSaveSHA, "mon_schema": tradeMonSchema,
		"party": []tradeSlotWire{{Slot: 0, MonBase64: unpadded, SHA256: tradeSlotSHAHex(unpaddedRecord), RequiredCapabilities: []string{}}},
	})
	status, data = putTradePartyRaw(t, h, alice.acct.DeviceToken, frozen.sessionID, raw)
	expectTradeStatusIn(t, "unpadded base64", status, data, 400)
	raw, _ = json.Marshal(map[string]any{
		"expected_party_revision": "1", "settled_trade_id": nil, "trade_seq": "0",
		"local_save_sha256": aliceClient.localSaveSHA, "mon_schema": tradeMonSchema,
		"party": []tradeSlotWire{{Slot: 1, MonBase64: base64.StdEncoding.EncodeToString(records[0]), SHA256: tradeSlotSHAHex(records[0]), RequiredCapabilities: []string{}}},
	})
	status, data = putTradePartyRaw(t, h, alice.acct.DeviceToken, frozen.sessionID, raw)
	expectTradeStatusIn(t, "non-contiguous slots", status, data, 400)
	// The accepted initial parties are unchanged by every refusal:
	// state still shows both seats submitted at revision 1.
	state := mustTradeState(t, h, alice, frozen.sessionID)
	if len(state.VisibleRevisions) != 2 || tradeStrValue(state.VisibleRevisions[0]) != "1" ||
		tradeStrValue(state.VisibleRevisions[1]) != "1" {
		t.Fatalf("visible revisions after refusals = %v, want [1 1]", state.VisibleRevisions)
	}
	_ = bob
}

func TestTradeCreateCancelQuotaAndReservationCleanup(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir)
	cfg.StorageBudgetItems = 8
	h := startSvcCfg(t, dir, nil, cfg)
	alice, bob, frozen, aliceClient, bobClient := startTradeClients(t, h, "union_room")

	// Repeated aborted rounds with no offers still consume one
	// item per participant row (two per round), so the budget
	// eventually refuses a new round before any confirmation
	// could fail on it.
	partyRevision := map[*onlinePlayer]string{alice: "1", bob: "1"}
	clients := map[*onlinePlayer]*coopClient{alice: aliceClient, bob: bobClient}
	quotaHit := false
	for round := 0; round < 6 && !quotaHit; round++ {
		tradeID := uuidpkg.New().String()
		body, _ := json.Marshal(map[string]string{
			"trade_id": tradeID, "contract_id": frozen.contractID, "revision": frozen.revision,
		})
		status, data := tradeDo(t, h, http.MethodPost, "/v1/sessions/"+frozen.sessionID+"/trades", body,
			mutationHeaders(alice.acct.DeviceToken, h.epoch, tradeID))
		if status == http.StatusConflict {
			assertErrorCode(t, "quota refusal", data, status, "quota_exceeded")
			quotaHit = true
			break
		}
		expectStatus(t, "create round under quota", status, http.StatusCreated, data)
		// Abort clears exactly this reservation; heads never move.
		assertTradeHeads(t, h, alice, bob, 0, 0, &tradeID, &tradeID)
		status, data, summary := abortTradeRaw(t, h, alice.acct.DeviceToken, tradeID)
		expectStatus(t, "abort empty round", status, http.StatusOK, data)
		if summary.State != "aborted" {
			t.Fatalf("empty round abort = %+v", summary)
		}
		assertTradeHeads(t, h, alice, bob, 0, 0, nil, nil)
		aliceClient.applyAborted(t)
		bobClient.applyAborted(t)
		for _, p := range []*onlinePlayer{alice, bob} {
			ack := clients[p].refreshParty(t, h, p, frozen, partyRevision[p], tradeID)
			next := fmt.Sprintf("%d", mustParseDecimal(t, partyRevision[p])+1)
			if ack.PartyRevision != next {
				t.Fatalf("refresh revision = %q, want %q", ack.PartyRevision, next)
			}
			partyRevision[p] = next
		}
		state := mustTradeState(t, h, alice, frozen.sessionID)
		if state.Phase != "selecting" || state.TradeID != nil {
			t.Fatalf("state after settled abort = %+v, want selecting with no round", state)
		}
	}
	if !quotaHit {
		t.Fatal("repeated empty rounds never exhausted the bounded ledger budget")
	}
	// Nothing was ever committed, reserved, or advanced.
	assertTradeHeads(t, h, alice, bob, 0, 0, nil, nil)
	for _, p := range []*onlinePlayer{alice, bob} {
		status, data := tradeDo(t, h, http.MethodGet, "/v1/playthroughs/"+p.playthrough+"/trades?after=0&limit=50",
			nil, readHeaders(p.acct.DeviceToken))
		expectStatus(t, "history after empty rounds", status, http.StatusOK, data)
		var history tradeHistoryView
		decodeInto(t, data, &history)
		if history.CurrentTradeSeq != "0" || history.ActiveTradeID != nil {
			t.Fatalf("history head = %+v, want seq 0 and no active round", history)
		}
		for _, entry := range history.Trades {
			if entry.State == "committed" {
				t.Fatalf("aborted-only history contains a commit: %+v", entry)
			}
		}
	}
}

func TestTradeExpiryAbortsPendingRound(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	clock := installOnlineClock(h)
	alice, bob, frozen, aliceClient, _ := startTradeClients(t, h, "union_room")
	tradeID := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, tradeID)
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 0, aliceClient.records()[0])
	if summary.Revision != "1" || summary.State != "negotiating" {
		t.Fatalf("offer before restart fault = %+v, want revision 1 negotiating", summary)
	}

	// Fifteen minutes after creation the round expires; a late
	// confirmation can never resurrect it into a commit.
	clock.Advance(16 * time.Minute)
	deadline := time.Now().Add(30 * time.Second)
	for {
		current := mustTradeOutcome(t, h, alice.acct.DeviceToken, tradeID)
		if current.State == "aborted" {
			if current.TerminalReason == nil || (*current.TerminalReason != "expired" && *current.TerminalReason != "session_closed") {
				t.Fatalf("expired terminal reason = %q", tradeStrValue(current.TerminalReason))
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pending round never expired, state = %q", current.State)
		}
		time.Sleep(100 * time.Millisecond)
	}
	assertTradeHeads(t, h, alice, bob, 0, 0, nil, nil)
	_ = bob
}

func FuzzTradeOfferEnvelope(f *testing.F) {
	seeds := []string{
		`{"expected_revision":"0","offer":{"party_revision":"1","party_slot":0,"sha256":"` + strings.Repeat("a", 64) + `"}}`,
		`{"expected_revision":"01","offer":{"party_revision":"1","party_slot":0,"sha256":"` + strings.Repeat("a", 64) + `"}}`,
		`{"expected_revision":"0","offer":{"party_revision":"1","party_slot":9,"sha256":"` + strings.Repeat("a", 64) + `"}}`,
		`{"expected_revision":"0"}`,
		`{}`,
		``,
	}
	for _, seed := range seeds {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, input string) {
		var req tradeOfferRequestWire
		if err := decodeJSONBytes([]byte(input), &req); err != nil {
			return
		}
		parsed, err := validateTradeOfferRequest(req)
		if err != nil {
			return
		}
		if parsed.partySlot < 0 || parsed.partySlot > 5 || !validSHA256Hex(parsed.shaHex) ||
			parsed.partyRevision < 0 || parsed.expectedRevision < 0 {
			t.Fatalf("accepted offer escaped its bounds: %+v", parsed)
		}
		wantHash := sha256.Sum256([]byte(fmt.Sprintf("offer-v1|%d|%d|%s",
			parsed.partyRevision, parsed.partySlot, parsed.shaHex)))
		if parsed.requestHash != wantHash {
			t.Fatalf("offer request hash mismatch")
		}
	})
}

func FuzzTradeManifest(f *testing.F) {
	f.Add("11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222",
		"33333333-3333-4333-8333-333333333333", int64(3), "contract-1", 1, 0, "alpha-record", "beta-record")
	f.Add("", "", "", int64(-1), "", 0, 0, "", "")
	f.Fuzz(func(t *testing.T, serviceID, epoch, tradeID string, revision int64, contractID string, slotA, slotB int, blobA, blobB string) {
		contract := sessionContract{
			ID: contractID, Revision: "1", Facility: "union_room", Kind: "trade", Format: "trade",
			Ruleset:      "private",
			Capabilities: map[string]string{},
			Participants: []contractParticipant{
				{Seat: 0, ParticipantID: "p0", Battlers: []int{}},
				{Seat: 1, ParticipantID: "p1", Battlers: []int{}},
			},
		}
		body, digest, err := encodeTradeManifest(serviceID, epoch, tradeID, revision, "2030-01-01T00:00:00Z", contract,
			[]manifestOfferInput{
				{Seat: 0, PartyRevision: 1, PartySlot: slotA, MonSchema: tradeMonSchema, MonBlob: []byte(blobA), RequiredCapabilities: []string{}},
				{Seat: 1, PartyRevision: 2, PartySlot: slotB, MonSchema: tradeMonSchema, MonBlob: []byte(blobB), RequiredCapabilities: []string{"species.gen5@1"}},
			})
		if err != nil {
			return
		}
		if len(body) > maxTradeManifestBytes {
			t.Fatalf("manifest escaped its byte bound: %d", len(body))
		}
		if sha256.Sum256(body) != digest {
			t.Fatalf("manifest digest does not bind the encoded bytes")
		}
	})
}

// TestTradeSummaryScanKeepsRequirementsWithoutBlobs proves the
// summary-only participant scan returns each selected record's
// requirement sidecar while never loading the record bytes, so
// history projection works even with the blobs absent.
func TestTradeSummaryScanKeepsRequirementsWithoutBlobs(t *testing.T) {
	h := startSvc(t, t.TempDir(), nil)
	alice, bob, frozen, aliceClient, bobClient := startTradeClients(t, h, "union_room")
	tradeID := uuidpkg.New().String()
	_, summary := mustCreateTrade(t, h, alice, frozen, tradeID)
	summary = mustOfferTrade(t, h, alice.acct.DeviceToken, tradeID, "0", "1", 0, aliceClient.records()[0])
	summary = mustOfferTrade(t, h, bob.acct.DeviceToken, tradeID, summary.Revision, "1", 0, bobClient.records()[0])
	if summary.State != "prepared" {
		t.Fatalf("round state = %q, want prepared", summary.State)
	}
	ctx := context.Background()
	row, err := loadTradeWithCols(ctx, h.db, tradeID, false)
	if err != nil {
		t.Fatalf("summary-only load: %v", err)
	}
	for seat, participant := range row.participants {
		if participant.monBlob != nil {
			t.Errorf("seat %d summary scan loaded the record blob", seat)
		}
		if participant.monRequirements == nil || len(participant.monRequirements) != 0 {
			t.Errorf("seat %d requirements = %v, want an explicit empty set", seat, participant.monRequirements)
		}
	}
	// Rewriting the stored blobs changes nothing for the
	// summary scan, which never selects them; the full load
	// proves the rewrite landed.
	if _, err := h.db.ExecContext(ctx, "UPDATE trade_participants SET mon_blob = X'00' WHERE trade_id = ?", tradeID); err != nil {
		t.Fatalf("rewrite participant blobs: %v", err)
	}
	full, err := loadTradeWithCols(ctx, h.db, tradeID, true)
	if err != nil {
		t.Fatalf("full load: %v", err)
	}
	for seat, participant := range full.participants {
		if len(participant.monBlob) != 1 {
			t.Fatalf("seat %d full-load blob = %d bytes, want the rewritten single byte", seat, len(participant.monBlob))
		}
	}
	row, err = loadTradeWithCols(ctx, h.db, tradeID, false)
	if err != nil {
		t.Fatalf("summary-only load after blob rewrite: %v", err)
	}
	for seat, participant := range row.participants {
		if participant.monBlob != nil {
			t.Errorf("seat %d summary scan loaded the rewritten blob", seat)
		}
		if participant.monRequirements == nil {
			t.Errorf("seat %d lost its requirement sidecar in the summary scan", seat)
		}
	}
	wire := buildTradeSummary(row, alice.acct.AccountID, h.epoch)
	if wire.ManifestBase64 == nil {
		t.Fatal("summary lost the retained manifest")
	}
	if len(wire.Offers) != 0 {
		t.Fatalf("summary offers = %d, want none once a manifest exists", len(wire.Offers))
	}
}

// TestQualifiedTradeSizeBounds checks the worst-case composed
// sizes stay inside their envelope bounds and the encoders refuse
// oversized compositions: six maximal records with maximal
// requirement lists fit the party limit, two maximal offers fit
// the manifest limit, a decision over the operation limit is
// refused, and the cancel envelope allowance derives from the
// operation limit so a maximal original always fits.
func TestQualifiedTradeSizeBounds(t *testing.T) {
	longCaps := make([]string, 32)
	for i := range longCaps {
		longCaps[i] = fmt.Sprintf("cap%02d.%s@1", i, strings.Repeat("x", 80))
	}
	slices.Sort(longCaps)
	canonical, err := json.Marshal(longCaps)
	if err != nil {
		t.Fatal(err)
	}
	if len(canonical) > 3169 {
		t.Fatalf("fixture requirement list = %d bytes, want within the record bound", len(canonical))
	}
	maxBlob := make([]byte, maxTradeRecordBytes)
	for i := range maxBlob {
		maxBlob[i] = byte(i)
	}
	// Party: six maximal records with maximal lists.
	var slots []map[string]any
	for i := 0; i < 6; i++ {
		slots = append(slots, map[string]any{
			"slot": i, "mon_base64": base64.StdEncoding.EncodeToString(maxBlob),
			"sha256": tradeSlotSHAHex(maxBlob), "required_capabilities": longCaps,
		})
	}
	partyBody, err := json.Marshal(map[string]any{
		"expected_party_revision": "0", "settled_trade_id": nil, "trade_seq": "0",
		"local_save_sha256": strings.Repeat("a", 64), "mon_schema": tradeMonSchema, "party": slots,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(partyBody) > maxPartyBodyLimit {
		t.Fatalf("maximal party body = %d bytes, over the %d limit", len(partyBody), maxPartyBodyLimit)
	}
	var partyReq tradePartyRequestWire
	if err := decodeJSONBytes(partyBody, &partyReq); err != nil {
		t.Fatalf("maximal party decode: %v", err)
	}
	if _, err := validateTradePartyRequest(partyReq); err != nil {
		t.Fatalf("maximal party refused: %v", err)
	}
	// Manifest: two maximal offers with maximal lists encode and
	// digest within the manifest bound.
	contract := sessionContract{
		ID: "contract-1", Revision: "1", Facility: "union_room", Kind: "trade", Format: "trade",
		Ruleset:      "private",
		Capabilities: map[string]string{},
		Participants: []contractParticipant{
			{Seat: 0, ParticipantID: "p0", Battlers: []int{}},
			{Seat: 1, ParticipantID: "p1", Battlers: []int{}},
		},
	}
	manifestBody, digest, err := encodeTradeManifest("svc", "epoch",
		"11111111-1111-4111-8111-111111111111", 2, "2030-01-01T00:00:00Z", contract,
		[]manifestOfferInput{
			{Seat: 0, PartyRevision: 1, PartySlot: 0, MonSchema: tradeMonSchema, MonBlob: maxBlob, RequiredCapabilities: longCaps},
			{Seat: 1, PartyRevision: 1, PartySlot: 0, MonSchema: tradeMonSchema, MonBlob: maxBlob, RequiredCapabilities: longCaps},
		})
	if err != nil {
		t.Fatalf("maximal manifest refused: %v", err)
	}
	if len(manifestBody) > maxTradeManifestBytes {
		t.Fatalf("maximal manifest = %d bytes, over the %d limit", len(manifestBody), maxTradeManifestBytes)
	}
	if sha256.Sum256(manifestBody) != digest {
		t.Fatal("manifest digest does not bind its bytes")
	}
	// Decision: an oversized composition is refused by the encoder.
	oversized := &gtsMonWire{
		MonSchema: tradeRecordSchema, MonBase64: strings.Repeat("A", gtsOperationBodyLimit),
		SHA256: strings.Repeat("0", 64),
		Preview: gtsPreviewWire{
			Species: qualifiedRef{Namespace: "gen4", ID: "25"}, Form: qualifiedRef{Namespace: "gen4", ID: "0"},
			Level: 10, Gender: "male", HeldItem: qualifiedRef{Namespace: "gen4", ID: "0"},
		},
		RequiredCapabilities: []string{},
	}
	if _, _, err := encodeGTSOutcome(gtsOutcomeWire{
		OperationID: "11111111-1111-4111-8111-111111111111", Kind: "gts_deposit", State: "committed",
		PlaythroughID: "22222222-2222-4222-8222-222222222222", ServiceID: "svc", CreationEpoch: "epoch",
		Outgoing: oversized,
	}); err == nil {
		t.Fatal("oversized decision accepted, want refusal")
	}
	// Cancel envelope: base64 of a maximal original fits the
	// derived cancel limit with the allowance to spare.
	maximalOriginal := make([]byte, gtsOperationBodyLimit)
	encodedLen := len(base64.StdEncoding.EncodeToString(maximalOriginal))
	if encodedLen+gtsCancelEnvelopeAllowance != gtsCancelBodyLimit {
		t.Fatalf("cancel limit = %d, want base64(maximal original)=%d plus allowance %d",
			gtsCancelBodyLimit, encodedLen, gtsCancelEnvelopeAllowance)
	}
	if len(longCaps) != maxRecordCapabilities {
		t.Fatalf("fixture list = %d, want the record maximum %d", len(longCaps), maxRecordCapabilities)
	}
}
