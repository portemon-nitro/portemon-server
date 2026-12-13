# Game integration contract

This document records what the game client must provide before the
account, pairing, friend, and save endpoints can be used from gameplay.
The server endpoints are complete and exercised by synthetic clients;
that is not evidence of a finished native client integration. No
in-game sync, pairing, or friend UI exists until the client work below
lands in the game repository.

## Required general transport

The existing game HTTP owners were built for updates: the Lua `Http`
wrapper performs GitHub-only GET-to-file downloads, and the Android and
iOS native adapters are singletons with the restrictions of that one
job. Online features need a separate general transport boundary that
keeps the updater wrapper and its GitHub/integrity restrictions intact.
That transport must support:

- request bodies, arbitrary headers, response status and error JSON;
- independent concurrent requests, so a long poll can run alongside a
  command or an upload, with cancellation and late-result isolation;
- TLS verification against the configured service origin;
- no credential-bearing redirects (a redirect to another origin must
  not carry tokens);
- tokens and bodies kept out of shell command text and process
  arguments.

Local save success comes first. The game publishes through its local
save owner and sync observes successful publication; a server outage or
a refused upload must never fail or roll back a local save. Sync is
optional and independent of offline play.

## Identity mapping and token storage

Local save IDs are per-installation sequential values. The client maps
each local save to a fresh account-owned playthrough UUID stored in
client metadata; the server never derives a UUID from a local filename,
and two devices with the same local ID use different mapped UUIDs.
Forging a fork or a new local save creates a new mapped UUID. Account
identity, friend code, and roster are account-wide and do not change
when the client switches local saves; trainer presentation stays
with the playthrough on the client. The account read also returns a
server-minted `report_ref` (32 lowercase hex characters) identifying
the account in public projections. The client treats it as opaque
attribution metadata: it never chooses it, never sends it back as
authority, and never stores it as a credential. The same reference
appears on that player's participant, invitation, and mutual-friend
projections, so public content from one account is correlatable
across surfaces by design. If the server refuses credentials because
the account is banned, local offline play is unaffected; after an
operator unban the client recovers with the original recovery key
(devices revoked by the ban stay revoked) and resumes with the same
account and reference.

Device tokens and the recovery key are secrets. Store them in the
platform's protected storage, never in logs, fixtures, screenshots, or
ordinary save data. Show the recovery key once at registration with
clear recovery instructions. Registration cannot be replayed after a
lost response: registering again creates a new empty identity, which is
safe only because no save or trade can be attached before the first
response. Pairing uses the eight-digit code shown on the approving
device; the code alone is not a credential.

## Save codec prerequisites

Downloaded bytes are opaque to the server and must be treated as
untrusted data on the client. Network content must never reach
`loadLua`, `load`, or `loadstring`. The client needs a data-only codec
for the wire payload that:

- round-trips numeric and sparse table keys and byte strings;
- encodes and decodes without executing anything in the payload;
- is versioned through the opaque `payload_codec` and `save_schema`
  identifiers, which the client must recognize before decoding.

Do not assume an existing JSON library alone supplies this codec; the
numeric-key and byte-string round-trip properties must be proven by
client tests before any downloaded save is adopted. The server stores
and returns exactly the supplied decoded bytes and does not parse,
normalize, or merge them.

Every upload also declares `required_capabilities`: the exact
content contracts the payload bytes need in order to be
interpreted, derived from the actual resolved content and its
dependency closure — not from the installed mod list as a whole.
The serializer emits the set sorted and deduplicated (the server
refuses an unsorted or duplicated declaration rather than
repairing it), and `[]` whenever the revision is base-only, even
if cosmetic mods are installed. The needed checks, in order:

- Before decoding a downloaded save, recognize its `save_schema`
  and `payload_codec`, and confirm every entry of its
  `required_capabilities` is in the client's currently usable
  supported set. Then verify the bytes are data-only, and check
  the resolved catalog and the actual dependencies again before
  adoption: the declaration is a claim to be verified locally,
  not proof.
- An unsupported save stays visible and downloadable, but it
  must not overwrite the current valid local save. Show an
  explicit unavailable state instead; never drop unavailable
  content to force adoption, and never install mods
  automatically to make the check pass.
- The same checks apply to the client's own upload: bind the
  requirement set from the content being saved, so a receiving
  device with a different usable set can refuse or accept
  structurally before it decodes anything.

## Conflict handling

Only the user decides between local, cloud, and keep-both outcomes.
Timestamps never decide a winner. The client should surface the store
revision, trade sequence, and timestamps as information, then let the
user choose. A same-bytes upload at a new valid base revision creates a
new revision; skipping an unchanged upload is a client optimization.

Before adopting a downloaded snapshot, compare its `trade_seq` with
the returned online state and stop automatic adoption when they differ,
when an active trade is pending, or when the recovery epoch changed.
The client must reconcile the contiguous committed trade ledger and any
pending escrow journal, require matching outgoing-record identity and
digest plus a valid local journal, and preserve both candidates when
that cannot be established. Never stamp the current trade head onto
old bytes. An epoch change likewise stops automatic synchronization
until the user reviews recovery state, re-authenticates with a current
device token, and resumes manually. A 409 response means no revision
changed; re-read the head and present the conflict instead of retrying
blindly.

## Friends presentation

The server supplies the account roster. The client projects it into
its own friends UI, may keep display aliases locally, and must not
expose account IDs, device IDs, save IDs, or friend codes in public
profiles. A one-direction registration shows only the code the user
entered; a display name (and the peer's `report_ref`) appears only
when registration is mutual and the peer account is not banned.
Friendship is account-wide across saves and devices; adding a
playthrough changes nothing about the roster. This account-wide graph
is a deliberate product adaptation, not a claim about retail behavior.

## Trading and escrow

The server owns the durable bilateral decision; the game owns
record validity, escrow, and application. Server completion of the
trade endpoints is not a finished native trade integration: the
game must still implement the client obligations below before
real-player trading is enabled.

Each party record is a single opaque unit: its bytes plus the
exact `required_capabilities` list derived from the content
actually resolved inside those bytes (its dependency closure,
not the installed mod list). The client serializes qualified
semantic identities into the record itself and binds that same
closure per slot; a base-only record declares `[]`. Either party
may publish slots the negotiated contract cannot select — they
stay visible and disabled, never dropped — and only a selected
offer is checked against the frozen negotiated active/required
set. Before confirming, the client revalidates the outgoing record's
identity and digest against its current published save, and
declines locally any incoming record whose declared requirements
are outside its usable set instead of confirming into an
undecodable record. It then
journals durably (service ID, epoch, round ID, manifest digest,
own playthrough and source digest, trade head), removes the
outgoing record into escrow, and reserves its original party slot
for the incoming record, keeping at least one usable record
outside escrow. Retail restrictions (last usable member, Egg and
capsule rules, mail and special fields, applicable evolution) are
client checks; the server cannot prove them. If the exchange
cannot lawfully be applied locally, decline before confirming
rather than locking the offline game.

Application is idempotent by service, round, and manifest digest:
a known commit places the incoming record in the reserved slot,
advances the local trade sequence, persists the applied marker
with the resulting save, and only then acknowledges through
`POST /v1/trades/{id}/applied`. A known abort restores the escrowed
record with no sequence advance. An unknown or indeterminate
outcome keeps the record escrowed and the journal intact while
the rest of the game stays playable; a 404, timeout, or lost
session is never an abort. Lost confirmation responses are
recovered by querying the outcome, including after a server
restart. After a disaster restore, missing rounds report
`trade_unknown` and resurrected pending rounds report
`indeterminate`: preserve the journal and evidence and require an
explicit user recovery decision instead of guessing an outcome.
Any cloud snapshot adopted after trading must reconcile the
contiguous committed ledger and pending escrow first; the server
trade-head guards reject stale or pending uploads.

### Asynchronous exchange escrow

The asynchronous protocol reuses the journal discipline above
one-sidedly. Before depositing, the client first admits the
playthrough identity with `POST /v1/playthroughs/{id}/online-state`
(idempotent; it also returns the coherent trade head and attempt
generation). Admission is a real protocol step, not a formality:
if it refuses (identity cap, physical reserve, deleted save,
indeterminate listing), the client escrows nothing. The client
then journals the outgoing record identity/digest, service/epoch,
operation and listing ids, its local checkpoint (trade head and
attempt generation from that preflight response), its
`supported_capabilities` for the operation, and the exact
request bytes it is about to send, removes the record into local
escrow,
and keeps at least one usable record outside escrow. The server
decision at the returned sequence is the authority that the
record is now server-held: only then may the client release the
journal. Before exchanging, the buyer journals and removes its
outgoing record the same way and reserves a legal destination
for the incoming record. The wanted selector is built from the
buyer's actual local roster and vocabulary — never fabricated
from a bare species number — and the buyer presents its usable
supported set with the exchange: the server admits
the exchange only when the offered record's requirements fit
that set and the buyer's record fits the seller's snapshotted
accepted set, so different namespaces with the same number never
match and no one-sided compatibility error can commit. The
client still verifies previews, requirement lists, and opaque
content against its actual decoded records before exchange and
again before application; the server's structural checks are
claims, not proof of local decodability. An exchange decision places the offered
record locally at the new sequence and acknowledges through
`POST /v1/gts/operations/{id}/applied`. Withdrawal and claim
decisions likewise deliver exactly one incoming record (the
original deposit, or the buyer's record) for the client to place
before acknowledging. Terminal bodies carry no
capability set and are never capability-gated by the server: if
capabilities were removed while escrow was outstanding, the
committed record must still be recovered intact — keep it
pending with its journal, warn or block local use of the
missing vocabulary, and never acknowledge, discard, substitute,
or refund merely because the incoming record cannot currently
be decoded; the local head advances only through the normal
application path once it can be placed. A known fence abort (`cancel` returning
`state: "aborted"`) or a definite pre-mutation rejection is the
only server evidence that permits restoring the local escrow
with no sequence advance; a 404 outcome read, timeout, transport
failure, or a restore that lost the operation proves nothing, so
the record stays escrowed and the journal intact. The fence
request carries the journaled original request's exact bytes
(`original_request_base64`, in an envelope sized to carry any
admitted original): the server verifies their digest and
extracts the trade sequence and attempt generation from them,
then advances the playthrough's monotonic attempt generation in
place. The journal identity the client matches an abort against
is epoch, playthrough, operation id, attempt generation, and the
exact request hash -- verify all of them against the journal
before restoring anything. Fencing writes no operation row, so
it stays available at the operation cap and at exhausted logical
budgets (emergency reserve only) for a playthrough admitted
before escrow, arbitrarily many attempts can be fenced at an
unchanged head, and nothing is ever pruned: the fence is
generation-wide, so every attempt journaled at an older
generation on any paired device -- including the late original
itself -- replays its identical aborted decision and can never
commit. The client allocates a fresh operation UUID for every
fresh attempt (after an abort, and whenever it refreshes the
head or generation) and never edits or reuses a journaled
request: an aborted id has no retained row behind it, and the
server treats a reused id as a new operation rather than
detecting the reuse. A `404` operation read
is never abort evidence for a fenced attempt; the cancel
response (or the late original's abort response) is. After a
restore, an old-epoch outstanding listing is indeterminate:
preserve the journal and the server evidence, reconcile from
`/transfers` and the owner status, and never stamp a newer head
onto older local bytes or invent a refund. The server matches
on the declared preview only; the client verifies the preview
against its decoded record (ribbons, mail, last usable member,
egg state, seen species) before every send and application.

## Online facilities

Entering a facility is an explicit opt-in from the client: no
presence exists during ordinary offline field play, and the client
must not poll while online features are disabled. Admission binds
one account, device, playthrough, and facility in one presence; the
client maps its local save to the account-owned playthrough UUID
exactly as for sync, while trainer name, avatar, and game
identifiers stay playthrough presentation. Cloud saves remain
optional and independent: a presence can be created for an unsynced
playthrough identity, but the client must not replace its live
playthrough while online, and the server trade-sequence and
pending-trade guards still apply.

The client runs one long poll for its bound presence concurrently
with commands and uploads - the general transport described above
must support that concurrency, cancellation, and late-result
isolation - and refetches discovery views whenever a bare
`presence_changed` invalidation arrives. Remote avatars in the
Union Room are placed and animated locally from the public
participant profiles; the server transmits no coordinates, sprite
assets, or chat. Pal Pad projection is account-wide: the friend
roster and club rows come from the durable mutual registrations,
friend codes are shared only by an explicit targeted command or
manually outside the game, and a code is never a credential.

Facility menus, party selection, regulation choices, and the
client-side validation behind each acknowledgement are client work
that server fixtures do not prove. The server agrees only the
structural contract: format and controller topology, engine
identity for battles, the simple capability status intersection,
and the leader-ordered common ruleset. Temporary roster projections
(such as mixed-format party rules) are client-owned and never
mutate durable saves. A session ending - by completion, leaving,
expiry, revocation, or lost event history - returns participants to
their facility; durable outcomes already committed are queried
through their own account-authorized routes, never reconstructed
from a lost session.

## Mystery gift redemption

The server endpoints are complete and exercised by synthetic HTTP
clients; that is not a finished native client integration. Before a
player can receive a gift in game, the client must:

- decode the `gen4-gift-v1` template fields exactly as sent (the
  receipt carries them inline; the nested `template` member is the
  schema marker) and implement the generation policies client-side:
  fixed PIDs are used verbatim, sentinel PIDs are generated
  anti-shiny, fixed IV sets are applied stat by stat, recipient
  trainer policies take the local trainer's identity, and egg
  templates stay eggs until hatched locally;
- persist the durable receipt (gift id, variant, week, revision,
  template digest) in client metadata independent of the three
  card-album slots and of the original numeric card id, and treat
  the stored receipt — not the weekly offer — as the entitlement;
- redeem idempotently: generating or inserting the card locally may
  be retried safely, but a second claim for the same stable gift id
  on the same playthrough must never mint a second gift;
- reconcile recovery epochs explicitly: a receipt issued under an
  older epoch that a restored snapshot no longer knows about is a
  user-visible reconciliation decision, never an automatic
  re-grant.

The server does not generate PIDs, simulate the card album, or know
whether local redemption succeeded. Gift templates are a fixed
HGSS catalog: there is no capability- or mod-dependent gift
schedule, and a client whose supported content cannot interpret a
template must refuse it locally rather than the server varying
the offer by declared capabilities.

## Global Terminal display and replays

The server stores structured snapshots only; every picture is
rendered by the client from local game assets. A client that
publishes or views terminal content must:

- project a box view from the published slots (species, form,
  nickname, OT name, gender, egg flag) without importing
  anything into PC storage — a downloaded box grants no record;
- render a Dress-Up composition from its species/form, the
  accessory and backdrop identifiers, their coordinates, and
  the Easy Chat message words (bank, message, and word
  identifiers only), drawing accessories in the published
  order and escaping all published names as plain text;
- treat every terminal reference as the qualified pair it
  arrives as: map `namespace`+`id` through the local semantic
  catalog, never by numeric suffix, and render a safe
  unavailable placeholder for any species, form, wallpaper,
  backdrop, accessory, or word the local catalog cannot
  resolve. A box view is never imported into PC storage, and
  no unknown reference is coerced to a base identity.
  Publication headers carry `required_capabilities` (and, for
  videos, `engine`, `ruleset`, and
  `simulation_capabilities`) so a reader can decide before
  loading any payload; display content stays listed even when
  the reader cannot render it;
- define the canonical data-only serialization of the replay
  initial state (all teams, NPC identity/control, and
  engine-specific initial context) and of each choice batch,
  verify every digest and the declared engine version before
  decoding, and treat the payload strictly as data — never as
  code to load. Before decode or execution, refuse playback
  when the engine version or ruleset is unknown, when any
  declared `required_capabilities` entry is outside the
  configured content set, or when the configured simulation
  set is not exactly the video's `simulation_capabilities`
  (disable incompatible extra mechanics only where the engine
  supports doing so exactly, otherwise refuse). Compatibility
  with an older engine is an explicit client-side refusal, not
  a server conversion. The server validates shapes, bounds,
  and digests only; it does not simulate the battle, verify
  the claimed result, or certify that the replay came from a
  fair match. Rendering-only differences do not change
  playback compatibility; differing effective mechanics do;
- remember the twelve-digit video number of videos it saves
  locally, because numbers are the only lookup key and records
  expire ninety days after upload;
- measure its own ranking record values locally (the server
  records claims and group sums, never verified scores) and
  keep its game-data group memberships (trainer type, birth
  month, favorite species) stable within a week and within
  one competition pool: declare a `competition_ruleset` only
  for genuinely comparable rules/content/scoring, submit a
  qualified favorite-species reference (render an unfamiliar
  namespace with a placeholder rather than guessing an
  identity), and never treat pre-release weekly rows from a
  recreated database as carried over;
- take its Geonet location only from the player's explicit
  in-game selection. The server never infers a location from
  the connection and never writes encountered locations back
  into saves; the client keeps its own location history
  locally.

Publications never affect ownership: viewing, saving, or
ranking changes no trade sequence and grants no record.

## Asynchronous Wi-Fi Battle Tower

A client that plays tower rooms must:

- register the playthrough identity with an explicit challenge
  creation (the state read creates nothing); the server needs
  no cloud save bytes for any tower operation and no tower
  operation reads or writes save payloads;
- resolve each `sample` entry's `sample_index` (0..6) against
  the first seven trainers of its local sample-room data, in
  order. There is no server-side sample content to download:
  an empty or sparse deployment is a normal cold start, not an
  error, and the client must be able to play all seven sample
  entries. Sample data belongs to the declared
  `competition_ruleset`: never play a frozen room's samples
  under different competitive rules than the pool declares;
- declare the exact `competition_ruleset` for the pool being
  played and the usable `supported_capabilities` set for the
  download. The server partitions ranks, rooms, leaders,
  and submissions by that label and filters candidate teams
  to those whose `required_capabilities` the declared set
  admits, before any bound. The label is a comparability
  claim, not a mod fingerprint: same-pool clients with
  different support sets share the teams both can interpret.
  Refuse to play a downloaded challenge if the local content
  set or effective rules no longer match the frozen
  environment — abandon it instead of submitting a changed
  environment;
- reconstruct opponents from the typed published entries
  alone, resolving every qualified reference (species, form,
  moves, held item, ability, phrase ids) through the local
  catalog by its exact namespace and token — never by numeric
  suffix or a locally assigned ordinal — plus level, nature,
  IVs, EVs, ability slot, gender, shiny, friendship, nickname,
  OT name, PID, and trainer id. Verify each team's declared
  `required_capabilities` are contained in the frozen
  challenge's `supported_capabilities` before play, and
  refuse (do not guess or partially substitute content) when
  a reference cannot be resolved. Move PP and stats are
  derived client-side under the frozen pool's known rules;
  the concrete ability identity comes from the `ability`
  reference, with `ability_slot` verified against it. The
  server sends no opaque team bytes to decode. Verify
  `team_sha256` against the canonical team record before play;
- verify the challenge `snapshot_sha256` before submitting a
  result and submit the exact digest of the frozen snapshot
  actually played. The digest commits to the pool, frozen
  support set, and entries together. The server refuses any
  other digest and never re-rolls a room on a lost response:
  an exact create retry returns the same frozen challenge,
  even after restarts, publisher bans, or local content
  changes;
- run all seven battles locally (the server simulates nothing
  and awards no battle points), keep local streaks and rewards
  local, and treat a submitted result as a claim: the server
  records wins, applies this service's rank policy, and
  optionally publishes the submitted team. Not submitting is
  always allowed and changes no server rank;
- publish a team only as part of a completed ranked result,
  with the team's monsters at level 50. A published team is
  opponent data for other clients, not a transferable record;
- handle the lifecycle states explicitly: an expired challenge
  (thirty days) frees the slot with no result inferred, a
  pruned terminal snapshot (`snapshot_expired`) cannot be
  replayed, and after a restore an old open challenge is
  indeterminate — abandon it explicitly, then download a new
  room. Never treat a `404`/`409` refusal as evidence a result
  was recorded; committed results are replayable by exact
  retry from any of the account's current devices.

## Battles

The server battle relay is complete and exercised by synthetic
HTTP clients; that is not a finished native battle integration.
The game still owns every mechanic: its native session executor
(`HgssSessionExecutor.advance`, `submit`, and `capture`, with
`BattleProtocol` deciding typed shapes and `BattleRng` owning the
`gen4-lcrng` stream) must be adapted at decision boundaries so
each bound client can:

- project its team for the frozen format/topology/regulation into
  the opaque `gen4-team-v2` payload using qualified references
  for every resource identity (never bare numbers or newly
  assigned local ordinals), advertise its usable content
  capabilities as active in the existing negotiation, and
  verify each decoded team's actual content requirements are
  contained in the frozen contract before submitting, decoding,
  or executing it — refusing or aborting safely instead of
  enabling unagreed simulation effects. Diagnostic mod
  declarations are support claims only and must never be used
  as requirements or for matching. (Mix candidate selection and
  Flat/Free level scaling are temporary client projections; the
  server never alters saves or teams);
- define the canonical shared starting state and canonical
  serialization/hashing for `state_sha256` and the RNG draw count
  under the agreed explicit engine version, excluding rendering,
  wall clocks, and controller-private pending choices;
- decode every released team and choice batch, execute the agreed
  decision (including single-controller forced-switch subsets and
  multi-actor batches, with no fake passes), and report the next
  boundary descriptor or the agreed end; and
- run the one long poll concurrently with battle commands over
  the general transport, retaining local engine state so a
  same-device resume with a live presence lease and buffered
  event cursor can continue.

A boundary mismatch ends the online battle with no recorded
result ("Battle desynchronized; no result was recorded"). The
client should keep its full local replay/snapshots for that
report and let the user export them together with the bounded
server report (`GET /v1/battles/{id}/report`); nothing is
submitted automatically, and a mismatch attributes fault to no
player or mod. The scripted test kernel is not evidence of
native-engine determinism: playable online battles still require
actual two- and four-controller native-engine runs across every
advertised format, including cross-platform RNG/checksum
agreement and native Mix/Flat behavior, before the facilities
can advertise working battles.

## Cooperative Frontier challenges

A cooperative client additionally owns the deterministic
challenge executor around the same battle relay. Two humans
share side 0 (lanes `[0]` and `[2]`) and derive the NPC side,
facility state, and per-battle RNG locally from the challenge
seed and the sealed decision inputs; the server never receives
NPC choices and never simulates facility mechanics, rewards, or
streaks. The client must define a canonical shared challenge
state serialization hashed into each barrier `state_sha256`,
the agreed RNG draw count, the per-facility decision stages
from `docs/protocol.md`, and a safe codec for the opaque sealed
choice payloads (bounded discrete facility decisions only: no
cursor streams, timing relay, or arbitrary messages). Both
clients apply each released `frontier_choices` batch locally,
then report the next boundary. A normal child battle returning
to the barrier is not a challenge result; only the agreed
ended descriptor completes the challenge, and any desync,
forfeit, abort, expiry, or lost event history closes it with no
recorded reward. Synthetic protocol tests exercise the wire
shapes with opaque payloads; they do not prove a native shared
facility engine, and playable cooperative play still requires
deterministic two-client native runs in every format before a
client can advertise it.
