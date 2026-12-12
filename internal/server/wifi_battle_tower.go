package server

// Asynchronous Wi-Fi Battle Tower rooms. A challenge is one
// frozen, ordered snapshot of seven opponents downloaded ahead of
// local play: other accounts' published teams where eligible
// teams exist, and retail sample-room references (sample_index
// 0..6 against the client's local sample data) for the rest. The
// server never fabricates a human team, never simulates a battle,
// and never exposes a publisher's account or device identity;
// publishers appear only through their public trainer profile.

const (
	towerRankChargeBytes    = 1024
	towerRowChargeBytes     = 4096
	towerResultReserveBytes = 8192
	towerTeamReserveBytes   = 16384
	towerChallengeReserve   = towerResultReserveBytes + towerTeamReserveBytes
	towerMaxActiveTeams     = 20
	// towerMaxActiveChallenges bounds simultaneously open
	// challenges per account across all playthroughs (ranked,
	// practice, and old-epoch indeterminate alike), separately
	// from the per-playthrough single-open rule and the
	// retained-row cap below.
	towerMaxActiveChallenges = 20
	towerMaxRetained         = 256
	towerCandidateBound      = 100
	towerSnapshotMaxBytes    = 128 << 10
	towerTeamMaxBytes        = 16 << 10
	towerChallengeLifetime   = 30 * 86400
	towerTeamLifetime        = 90 * 86400
	towerSnapshotRetention   = 30 * 86400
	towerChallengeRetention  = 90 * 86400
)

const towerTeamSchema = "gen4-tower-team-v1"

var towerGenders = map[string]bool{"male": true, "female": true, "genderless": true}

// towerMonRecord is the canonical typed team record for one opponent.
// Every field needed to reconstruct the local tower record is
// carried explicitly; there are no opaque payload bytes.
type towerMonRecord struct {
	Species       int    `json:"species"`
	Form          int    `json:"form"`
	Level         int    `json:"level"`
	Moves         []int  `json:"moves"`
	HeldItem      int    `json:"held_item"`
	Nature        int    `json:"nature"`
	IVs           []int  `json:"ivs"`
	EVs           []int  `json:"evs"`
	AbilitySlot   int    `json:"ability_slot"`
	Gender        string `json:"gender"`
	Shiny         bool   `json:"shiny"`
	Friendship    int    `json:"friendship"`
	Nickname      string `json:"nickname"`
	OTName        string `json:"ot_name"`
	PID           int64  `json:"pid"`
	TrainerID     int64  `json:"trainer_id"`
	IntroPhraseID *int   `json:"intro_phrase_id,omitempty"`
	WinPhraseID   *int   `json:"win_phrase_id,omitempty"`
	LossPhraseID  *int   `json:"loss_phrase_id,omitempty"`
}

type towerTeamRecord struct {
	Schema string           `json:"schema"`
	Mons   []towerMonRecord `json:"mons"`
}

type towerMonInput struct {
	Species       *int    `json:"species"`
	Form          *int    `json:"form"`
	Level         *int    `json:"level"`
	Moves         *[]int  `json:"moves"`
	HeldItem      *int    `json:"held_item"`
	Nature        *int    `json:"nature"`
	IVs           *[]int  `json:"ivs"`
	EVs           *[]int  `json:"evs"`
	AbilitySlot   *int    `json:"ability_slot"`
	Gender        *string `json:"gender"`
	Shiny         *bool   `json:"shiny"`
	Friendship    *int    `json:"friendship"`
	Nickname      *string `json:"nickname"`
	OTName        *string `json:"ot_name"`
	PID           *int64  `json:"pid"`
	TrainerID     *int64  `json:"trainer_id"`
	IntroPhraseID *int    `json:"intro_phrase_id,omitempty"`
	WinPhraseID   *int    `json:"win_phrase_id,omitempty"`
	LossPhraseID  *int    `json:"loss_phrase_id,omitempty"`
}

type towerTeamInput struct {
	Schema *string          `json:"schema"`
	Mons   []*towerMonInput `json:"mons"`
}
