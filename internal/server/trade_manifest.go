package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
)

// The shared trade manifest binds one prepared round revision to the
// exact public session contract and the exact selected record bytes.
// It carries public seat identities only: no account, device,
// playthrough, local-save digest, or trade-sequence value is ever
// encoded here, so a peer can verify agreement without learning
// private ownership checkpoints.

const (
	tradeManifestFormat   = "portemon-trade-manifest-v2"
	maxTradeManifestBytes = 128 << 10
	maxTradeRecordBytes   = 16 << 10
	tradeRecordSchema     = "gen4-mon-v2"
)

// manifestOfferInput is one detached public offer: values copied out
// of the durable rows, with record bytes owned by the caller.
type manifestOfferInput struct {
	Seat                 int
	PartyRevision        int64
	PartySlot            int
	MonSchema            string
	MonBlob              []byte
	RequiredCapabilities []string
}

type manifestOfferWire struct {
	Seat                 int      `json:"seat"`
	PartyRevision        string   `json:"party_revision"`
	PartySlot            int      `json:"party_slot"`
	MonSchema            string   `json:"mon_schema"`
	MonBase64            string   `json:"mon_base64"`
	SHA256               string   `json:"sha256"`
	RequiredCapabilities []string `json:"required_capabilities"`
}

type tradeManifestWire struct {
	Format        string              `json:"format"`
	ServiceID     string              `json:"service_id"`
	RecoveryEpoch string              `json:"recovery_epoch"`
	TradeID       string              `json:"trade_id"`
	Revision      string              `json:"revision"`
	ExpiresAt     string              `json:"expires_at"`
	Contract      sessionContract     `json:"contract"`
	Offers        []manifestOfferWire `json:"offers"`
}

// encodeTradeManifest renders the immutable manifest bytes for one
// prepared revision and returns their SHA-256. Inputs are detached
// public values only; the private participant checkpoint travels in
// its own SQL rows and never enters these bytes.
func encodeTradeManifest(serviceID, recoveryEpoch, tradeID string, revision int64, expiresAt string, contract sessionContract, offers []manifestOfferInput) ([]byte, [32]byte, error) {
	var zero [32]byte
	if serviceID == "" || recoveryEpoch == "" || !canonicalUUID(tradeID) || revision < 0 || expiresAt == "" {
		return nil, zero, errors.New("trade manifest identity is incomplete")
	}
	if contract.ID == "" || contract.Revision == "" {
		return nil, zero, errors.New("trade manifest contract is incomplete")
	}
	if len(offers) != 2 {
		return nil, zero, errors.New("trade manifest needs exactly two offers")
	}
	ordered := slices.Clone(offers)
	slices.SortFunc(ordered, func(a, b manifestOfferInput) int {
		return a.Seat - b.Seat
	})
	wire := tradeManifestWire{
		Format:        tradeManifestFormat,
		ServiceID:     serviceID,
		RecoveryEpoch: recoveryEpoch,
		TradeID:       tradeID,
		Revision:      strconv.FormatInt(revision, 10),
		ExpiresAt:     expiresAt,
		Contract:      cloneContract(contract),
	}
	for seat, offer := range ordered {
		if offer.Seat != seat {
			return nil, zero, fmt.Errorf("trade manifest offer seats must be 0 and 1")
		}
		if offer.PartyRevision < 1 || offer.PartySlot < 0 || offer.PartySlot > 5 ||
			offer.MonSchema == "" || len(offer.MonBlob) == 0 || len(offer.MonBlob) > maxTradeRecordBytes {
			return nil, zero, fmt.Errorf("trade manifest offer %d is malformed", seat)
		}
		required, capsErr := validateCapabilitySet(offer.RequiredCapabilities, maxRecordCapabilities)
		if capsErr != nil {
			return nil, zero, fmt.Errorf("trade manifest offer %d requirements are malformed", seat)
		}
		sum := sha256.Sum256(offer.MonBlob)
		wire.Offers = append(wire.Offers, manifestOfferWire{
			Seat:                 seat,
			PartyRevision:        strconv.FormatInt(offer.PartyRevision, 10),
			PartySlot:            offer.PartySlot,
			MonSchema:            offer.MonSchema,
			MonBase64:            base64.StdEncoding.EncodeToString(offer.MonBlob),
			SHA256:               hex.EncodeToString(sum[:]),
			RequiredCapabilities: required,
		})
	}
	body, err := json.Marshal(wire)
	if err != nil {
		return nil, zero, fmt.Errorf("encode trade manifest: %w", err)
	}
	if len(body) > maxTradeManifestBytes {
		return nil, zero, errors.New("trade manifest exceeds the byte bound")
	}
	// Guard the privacy boundary mechanically: the encoded bytes must
	// never contain a private identity field name.
	for _, banned := range [][]byte{
		[]byte("account_id"), []byte("device_id"), []byte("playthrough_id"),
		[]byte("local_save_sha256"), []byte("expected_trade_seq"), []byte("resulting_trade_seq"),
	} {
		if bytes.Contains(body, banned) {
			return nil, zero, errors.New("trade manifest would leak a private field")
		}
	}
	return body, sha256.Sum256(body), nil
}
