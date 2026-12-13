# Client protocol

The service exposes one HTTPS JSON API under `/v1`. Requests and
responses are strict JSON objects: unknown, duplicate, or wrong-case
members are rejected, counters are canonical decimal strings, and UUIDs
are canonical lowercase hyphenated form. Every response carries
`Cache-Control: no-store` and `X-Portemon-Recovery-Epoch`. Errors use
`{error:{code,message,retryable,request_id,details}}` and never contain
SQL text, paths, credentials, friend codes, or uploaded bytes.

Authenticated reads use `Authorization: Bearer <device-token>`.
Authenticated writes additionally require
`X-Portemon-Recovery-Epoch` equal to the current epoch; a mismatch
returns 409 `recovery_epoch_changed` with the current epoch in
`details.recovery_epoch`, before any receipt lookup or mutation.
Credential issuance, recovery, and pairing claim do not require the
epoch header. A build version is release identity only and is never a
gameplay compatibility value.

## Accounts and devices

| Method and path | Auth | Success |
| --- | --- | --- |
| `POST /v1/accounts` `{display_name,device_name}` | none | 201 `{account_id,device_id,device_token,recovery_key,recovery_epoch,friend_code}` |
| `POST /v1/accounts/recover` `{account_id,recovery_key,device_name}` | recovery key in body | 200 `{account_id,device_id,device_token,recovery_epoch,friend_code}` |
| `GET /v1/account` | Bearer | 200 `{account_id,display_name,device_id,friend_code,report_ref}` |
| `GET /v1/devices` | Bearer | 200 `{devices:[{device_id,name,created_at,revoked}]}` |
| `DELETE /v1/devices/{device_id}` | Bearer + epoch | 204; cross-account or unknown device 404 |

Names are 1–32 Unicode scalar values with control characters rejected.
Device tokens (`ptd_…`), recovery keys (`ptr_…`), and pairing claim
tokens (`ptp_…`) are 32 random bytes encoded as unpadded base64url.
Only domain-separated SHA-256 digests are stored; cleartext is returned
once. Registration is deliberately not replayable: a lost registration
response is resolved by registering again, which creates a new empty
identity. No save or trade can be attached before the first response,
so nothing is stranded by that choice.

Recovery does not rotate the recovery key. One transaction revokes all
existing devices, clears pairings approved by the account, and issues
one new device in the current epoch, so a lost recovery response can be
retried with the same key (the retry revokes the possibly lost token).
An absent account returns 401 `account_not_recoverable`; a wrong key
for an existing account returns generic 401 `invalid_credentials`.
Tokens issued under an old recovery epoch never authenticate after a
restore; the account must recover or pair again.

## Operator moderation (offline CLI)

Every account carries a server-minted `report_ref`: exactly 32
lowercase hex characters, random, unique, and immutable for the
account's lifetime. It is attribution metadata only — never a
credential, never accepted from a client, and never chosen by the
account holder. It appears in the account's own read above, in
public participant and compact invitation/group projections, and
in mutual-friend profile entries (a one-direction friend entry
carries no profile and no reference). The same reference is
reused across surfaces, so anyone who sees a player's public
content can correlate that content across rooms and invitations;
that correlation is the deliberate tradeoff that lets an operator
resolve a report to one account. Trainer and display names are
unchanged by attribution.

There is no moderation HTTP endpoint. An operator bans an account
only offline, with the same binary and the configured data
directory:

```sh
# stop the service first, then:
portemon-server moderation lookup --report-ref <ref>
portemon-server moderation ban --report-ref <ref> --reason "<1-256 chars>"
portemon-server moderation unban --report-ref <ref>
# then restart the service
```

All three commands require the exclusive storage lock and refuse
while the service is serving, leaving data untouched. Output is
operator-only JSON (`account_id`, `report_ref`, `display_name`,
`created_at`, `banned`, `banned_at`, `reason`) and never contains
device tokens, recovery keys, or hashes. Malformed references,
unknown references, and invalid reasons (empty, over 256 Unicode
scalars, or containing control characters) exit nonzero without
mutating anything. The ban reason is operator-only and never
appears in HTTP replies.

A ban records `banned_at` and the reason, revokes every active
device, and deletes the account's approved unclaimed pairings in
one transaction; repeating a ban is idempotent and keeps the
first reason. While banned, the account's bearer tokens return
401 `invalid_credentials`, recovery with the correct key returns
401 and mints nothing, and an approved pairing claim is refused
without consuming the pairing. Unbanning clears the ban fields
but devices revoked by the ban stay revoked; the account returns
by recovering with its original recovery key, keeping the same
account and reference. A ban deletes no saves, friend edges, or
trade records: a non-banned counterparty still reads a committed
trade outcome involving a banned account. Local offline play is
unaffected. `/v1/info` lists `moderation` in `features` once this
command surface is complete. Bans are durable in the database and
included in snapshots; restoring a snapshot taken before a ban
undoes that ban within the snapshot RPO, so operators must
reconcile bans taken after the snapshot they restore.
Account recreation can evade a ban; there is no IP or device
fingerprinting.

## Device pairing

| Method and path | Auth | Success |
| --- | --- | --- |
| `POST /v1/device-pairings` `{device_name}` | none | 201 `{pairing_id,code,claim_token,expires_at}` |
| `GET /v1/device-pairings/{id}` | `Pairing <claim_token>` | 200 `{state,device_name,expires_at}` |
| `POST /v1/device-pairings/approve` `{code}` | Bearer + epoch | 200 `{pairing_id,device_name,state:"approved"}` |
| `POST /v1/device-pairings/{id}/claim` `{}` | `Pairing <claim_token>` | 201 credential response without `recovery_key` |

The displayed code is eight digits, expires after five minutes, and is
single use. At most 256 live pairings exist at once. Approval binds one
account; claim atomically consumes the pairing and mints exactly one
device. A second claim returns 409 `pairing_consumed`. Failed approvals
are limited to five per five minutes per device and per IP; further
attempts return 429 with `Retry-After` and mint nothing.

## Friends

Friend codes are twelve characters from
`0123456789ABCDEFGHJKMNPQRSTVWXYZ`, allocated randomly per account and
stored unique. A code is a shareable locator, never a credential.

| Method and path | Auth | Success |
| --- | --- | --- |
| `GET /v1/friends` | Bearer | 200 `{friends:[{friend_code,mutual,display_name,report_ref}]}` |
| `PUT /v1/friends/{friend_code}` `{}` | Bearer + epoch | 200 `{friend_code,mutual,display_name,report_ref}` |
| `DELETE /v1/friends/{friend_code}` | Bearer + epoch | 204, idempotent |

ASCII lowercase codes normalize to uppercase; malformed codes return
400 `invalid_request`, well-formed unknown codes return
404 `friend_unknown`, self-registration returns 409 `self_friend`, and
the 128-registration cap returns 409 `friend_limit`. Registration is
directed: adding a code shows no peer name and is invisible to the
peer. Only reciprocal registrations are mutual, and `display_name` is
the peer account display name in that case, otherwise null.
Mutual entries also carry the peer's `report_ref`; one-direction
entries carry neither name nor reference. The roster
is account-wide across devices and playthroughs. Registration attempts
are limited to ten per minute per account and per IP.

## Saves

Playthrough IDs are client-supplied account-owned UUIDs. A playthrough
identity can exist without cloud payload bytes. Writes require a UUID
`Idempotency-Key` header, except the `POST /v1/playthroughs/{id}/online-state`
preflight below, which is contracted by playthrough identity instead.
That preflight with `{}` admits the identity if absent (under the per-account
identity cap and the physical reserve) and returns the same
online-state shape as the GET; registration is contracted by
playthrough identity, not by request key or bytes, and stores no
receipt, so a retry after a lost response simply re-reads the
current state. It refuses a deleted save and an old-epoch
indeterminate listing exactly as new ownership mutations do.

`PUT /v1/saves/{id}` accepts exactly
`{base_revision,trade_seq,game_id,save_schema,payload_codec,payload_base64,sha256,metadata,required_capabilities}`
where `metadata` is exactly `{title,player_name,play_time_seconds}`
and `required_capabilities` is the revision's declared content
requirement set (see Content capabilities and qualified
references below): a strictly ascending, duplicate-free JSON
array of at most 128 capability identifiers whose canonical
compact encoding is at most 4096 bytes, with `[]` for a base-only
revision. The member is required on every upload: omitting it,
sending `null`, sending an unsorted or duplicated list, listing
the implicit base label explicitly, or exceeding either bound is
400 `invalid_request` before any mutation. The delete request
carries no capability member, and the PUT success body is
unchanged.
(title at most 64 Unicode scalars, player_name at most 32,
play_time_seconds a canonical decimal string). The three identifiers
are 1–96 characters from `[a-z0-9:._/@-]` starting alphanumeric.
`payload_base64` is standard padded base64 and must re-encode to the
identical text; `sha256` is lowercase hex of the decoded bytes. A
digest mismatch returns 422 `hash_mismatch`; oversized decoded payloads
(over 8 MiB) return 413. First publication uses `base_revision:"0"`;
updates require the exact current revision and the current
`trade_seq`. Success is 200 `{save_id,revision,sha256,trade_seq}`.

| Method and path | Auth | Success |
| --- | --- | --- |
| `GET /v1/saves` | Bearer | 200 `{saves:[…],next_after,recovery_epoch}` |
| `GET /v1/saves/{id}` | Bearer | 200 saved envelope plus `{revision,updated_at,device_id,online_state}` |
| `GET /v1/saves/{id}/versions` | Bearer | 200 `{versions:[…]}`, newest first, at most five |
| `DELETE /v1/saves/{id}` `{base_revision,trade_seq}` | Bearer + epoch + key | 200 `{save_id,revision,deleted:true}` |
| `GET /v1/playthroughs/{id}/online-state` | Bearer | 200 `{playthrough_id,trade_seq,active_trade_id,attempt_generation,recovery_epoch}` |
| `POST /v1/playthroughs/{id}/online-state` | Bearer + epoch | 200 same state shape (admits the identity if absent; see Asynchronous exchanges) |

List paging uses `after` (exclusive lexical save-ID cursor) and
`limit` (1–100, default 100). `next_after` is the last returned ID when
another page exists, otherwise null. List records are
`{save_id,revision,deleted,game_id,save_schema,payload_codec,sha256,metadata,trade_seq,updated_at,device_id,required_capabilities}`;
tombstones expose only `{save_id,revision,deleted:true,updated_at}`.
Every nondeleted record in list, detail, and version history
carries its own revision's `required_capabilities`, with an
explicit `[]` for a base-only revision; a tombstone omits the
member. Capability requirements never gate a save read: an
unsupported save remains listed, visible, and downloadable, and
the client decides locally whether it can adopt the bytes
(`docs/game-integration.md`). The same payload bytes uploaded
again at a new base revision with a different requirement set
are a new revision with the unchanged digest; the requirement
set is part of the exact request bytes an idempotency replay
must repeat.
Fetching a tombstoned head or any historical payload of a deleted save
returns 410 `save_deleted` with the tombstone revision in details.
Deleting advances the revision into a permanent tombstone; the ID
cannot be reused. A malformed revision query returns 400; a
well-formed absent or pruned revision returns 404.

Only the newest five payload revisions per playthrough are retained.
Per account: at most 20 live save heads, 1024 playthrough identities
(including tombstones and unsynced identities), and 16384 items in
the shared account aggregate (one item per retained save version
and per row in the other charged domains). The configured total
item budget (`PORTEMON_STORAGE_BUDGET_ITEMS`, default 131072)
also bounds growth. Quotas are computed after proposed pruning inside the write
transaction; a refusal leaves the old head untouched. At most four
upload bodies are read concurrently process-wide; when full, uploads
return 503 `upload_busy` with `Retry-After: 5`.

Successful save mutations and their response receipts commit together.
Repeating the same key and exact body replays the original response
without allocating a revision; the same key with different bytes
returns 409 `idempotency_conflict`. Receipts expire after seven days
(evaluated at lookup); revision and tombstone guards remain authority
after expiry. Replay never bypasses authentication, epoch, or mutation
guards. Credential responses are never stored as receipts.

When the snapshot `trade_seq` differs from current online state, or an
`active_trade_id` is present, writes stamped with a stale trade
sequence return 409 `trade_history_conflict` or `trade_pending` and the
client must reconcile before adopting stored bytes. Timestamps never
decide conflicts.

## Content capabilities and qualified references

Capabilities are exact, versioned, provider-independent labels
for content vocabularies: independently implemented providers
can supply the same contract, and a new incompatible
interpretation gets a new label. Matching is exact and
case-sensitive — there is no prefix, version-range, or generation
implication, no registry, and no inference from mod ids, build
versions, or hashes. A record declares the capabilities its
interpretation actually needs; a client declares the sets it can
currently use. A record is structurally admissible for a client
only when every declared requirement is in the client's
supported set (`required ⊆ supported`). The server stores and
compares these claims only; it never resolves, installs, or
verifies implementations, and a successful server check is never
a substitute for the client's own catalog and dependency checks.

A capability set on the wire is a JSON array in strictly
ascending byte order with no duplicates. Every entry is an
identifier of 1–96 characters: an alphanumeric first character,
then alphanumerics and `. _ : @ / -`. A set holds at most 128
entries and its canonical compact JSON encoding is at most 4096
bytes (a per-record sidecar in a structured record holds at most
32). The base vocabulary label `gen4` is implicit and must never
appear as an explicit set member. An empty array is a valid
base-only set and is always rendered `[]`, never omitted or
`null` where a set is carried. Unsorted, duplicated, malformed,
or over-bound sets are refused with 400 `invalid_request`
rather than silently repaired; a serializer sorts and
deduplicates before sending. Reads that take a supported set
use one `capabilities` query parameter whose value is the
comma-separated ascending token list (`capabilities=` is the
valid empty set); a missing parameter, a duplicated key, a
malformed percent escape, an empty element, or an over-bound
set is 400. Reads partitioned by a competition class take one
`competition_ruleset` parameter holding exactly one nonempty
identifier. A syntactically valid exchange or team whose actual
requirements are not admitted by the supported set is refused
409 `content_capability_incompatible` with no mutation; that
code never replaces the existing conflict outcomes for committed
replays, stale heads, or closed ownership.

A qualified reference is the two-member object
`{"namespace":"gen4","id":"25"}`. The namespace is a capability
identifier (1–96 characters, exact case) naming the vocabulary
that defines the token; the reserved base namespace is `gen4`,
and unknown non-base namespaces are admitted as labels — the
server keeps no registry. The `id` is a stable
vocabulary-local token of 1–64 bytes matching
`[A-Za-z0-9][A-Za-z0-9._-]*`: numeric tokens and named semantic
keys are both first-class, and the token is never a runtime
catalog ordinal. All-decimal tokens must be canonical (no
leading zero) and within 0–65535; `0` appears only in the base
namespace where a field documents a zero sentinel, never in a
non-base namespace. The base namespace admits only canonical
decimal tokens within the owning field's base range. The
canonical storage and query key is `namespace:id`, split at the
last colon (at most 161 bytes); colons, spaces, and non-ASCII
bytes inside an id are refused, as are null or numeric JSON ids
and extra members. Equality is the whole pair: `species.gen5@1`
token `494`, `species.gen9@1` token `906`, and
`species.aurora@1` token `494` are three different resources,
and supporting one generation never implies another. A
reference in a non-base namespace is admissible in a record only
when that exact namespace appears in the record's declared
requirements; a base reference needs no declaration. The kind
of a field decides the comparison domain; no comparison crosses
kinds.

## Online presence and facilities

Presence is boot-scoped and optional: entering a facility never
creates cloud save bytes, and ordinary offline play and save sync are
unaffected. One account has at most one live presence across
devices, playthroughs, and facilities. A second admission returns
409 `account_online` without revealing the live presence; the bound
device discovers its own binding with `GET /v1/presence`, another
device sees only `presence: null` with `account_online: true`.
Switching facility or playthrough requires an explicit leave and a
fresh admission. A presence lease lasts 120 seconds from the last
valid poll or live command for its bound device and never revives
after expiry. All ephemeral mutations require the recovery-epoch
header and a UUID `Idempotency-Key`; replaying a join with the same
key and body returns the original live presence, while replaying it
after the presence closed returns 409 `presence_expired`.

Profiles are `{game_id,trainer_name,avatar_id}` and advertisements
are `{engine:{id,version},capabilities:{name:state},accepted_rulesets}`;
identifiers use `[A-Za-z0-9][A-Za-z0-9._:@/-]*` (at most 96
characters), trainer names are 1-32 Unicode scalars without
controls, capability states are `supported|active|required` (at most
128), and accepted rulesets are 1-16 distinct identifiers. Public
participant views carry only `{participant_id,plaza_slot,profile,
report_ref,status,advertisement,group_id}`, never account, device,
playthrough, or friend-code data. Compact invitation and group
projections carry `{participant_id,profile,report_ref,status}`.
The `report_ref` is always the server-owned reference captured
when the presence was admitted; a client-supplied `report_ref`
member in a profile is rejected as an unknown field and can never
be selected.

| Method and path | Auth | Success |
| --- | --- | --- |
| `POST /v1/presences` `{facility,playthrough_id,trade_seq,profile,advertisement}` | Bearer + epoch + key | 201 `{presence_id,boot_id,facility,plaza_id}` |
| `GET /v1/presence` | Bearer | 200 `{boot_id,presence,account_online}` |
| `GET /v1/presences/{id}` | bound device | 200 own snapshot with `presence`, `own_binding`, `boot_id`, `last_event_seq`, `group_id`, `session_id`, `playthrough_id` |
| `PUT /v1/presences/{id}/advertisement` `{advertisement}` | Bearer + epoch + key | 200 `{presence_id,group_revision}` |
| `DELETE /v1/presences/{id}` | bound device + epoch + key | 204; retryable for the known retained own id |
| `GET /v1/presences/{id}/participants?after&limit` | bound device | 200 `{participants,next_after}` (Union shard or Colosseum; Wi-Fi Club returns 409) |
| `GET /v1/presences/{id}/friends?after&limit` | bound device | 200 `{friends:[{friend_code,display_name,participant}],next_after}` (Wi-Fi Club only) |
| `POST /v1/presences/{id}/friend-code-shares` `{recipient_id}` | Bearer + epoch + key | 204; targeted `friend_code_shared` event, at most 5 per minute per account |
| `GET /v1/presences/{id}/events?after&wait` | bound device | 200 `{events,next_after,boot_id}`; one poll per device, `wait` 0-20 seconds |

The Union Room is a public plaza of at most 16 seats: joins take the
oldest non-full shard and its lowest free slot, empty shards are
destroyed, rosters never cross shards, and slot numbers are not
identities. The Wi-Fi Club roster lists only current mutual friend
registrations, sorted by friend code, with a participant only while
that friend is in the club. The Colosseum and the Battle Frontier
list public presences in the facility. Discovery is invalidated with a bare
`presence_changed` event; the client refetches the current view
under fresh authorization. Lists use lexical UUID cursors (`after`
exclusive, `limit` 1-20, default 10); an invalid limit or cursor is
400.

| Facility | Kind | Formats | Controllers | Admission |
| --- | --- | --- | --- | --- |
| `union_room` | trade | `trade` | 2 | targeted invite |
| `union_room` | battle | `single` | 2 | targeted invite |
| `wifi_club` | trade | `trade` | 2 | mutual invite or application |
| `wifi_club` | battle | `single`, `double` | 2 | mutual invite or application |
| `colosseum` | battle | `single`, `double`, `mix`, `flat_single`, `flat_double` | 2 | public application or targeted invite |
| `colosseum` | battle | `multi` | 4 | public application or targeted invite |
| `battle_frontier` | frontier | `tower`, `factory_lv50`, `factory_open`, `hall`, `castle`, `arcade` | 2 | public application or targeted invite |
| `wifi_club` | frontier | `tower`, `factory_lv50`, `factory_open`, `hall`, `castle`, `arcade` | 2 | mutual invite or application |

Ruleset identifiers are opaque client-chosen labels (conventionally
`gen4-trade-v1`, `gen4-union-single`, `gen4-wifi-<format>-<regulation>`,
and `gen4-colosseum-<format>-<regulation>`) and are not validated
against a registry. Invalid facility/kind/format combinations are
400.

## Recruitment, negotiation, and sessions

A group fixes facility, kind, and format at creation; the leader is
seat 0 and open seats fill at the lowest vacant index. Invitations
and applications expire after 60 seconds, groups have an absolute
ten-minute preparation deadline, at most 8 pending requests may
target one presence and 8 may be outstanding per group, and one
presence belongs to at most one group or session. Group revision
(a decimal string) increments on membership, advertisement, and
renegotiation changes, not on acknowledgements, requests, or polls.

| Method and path | Auth | Success |
| --- | --- | --- |
| `POST /v1/presences/{id}/groups` `{kind,format,visibility,target_id}` | Bearer + epoch + key | 201 `{group_id,revision}` |
| `GET /v1/presences/{id}/groups?after&limit` | bound device | 200 `{groups:[{group_id,leader,kind,format,member_count,capacity,revision}],next_after}` (eligible recruiting public groups) |
| `POST /v1/groups/{id}/invitations` `{recipient_id,revision}` | leader + epoch + key | 201 `{request_id,expires_at}` |
| `POST /v1/groups/{id}/applications` `{revision}` | Bearer + epoch + key | 201 `{request_id,expires_at}` |
| `GET /v1/presences/{id}/requests` | bound device | 200 `{incoming:[...],outgoing:[...]}` with compact `{participant_id,profile,report_ref,status}` projections |
| `POST /v1/requests/{id}/reply` `{accept}` | exact recipient + epoch + key | 200 `{request_id,group_id,accepted}` |
| `DELETE /v1/requests/{id}` | sender + epoch + key | 204 |
| `GET /v1/groups/{id}` | admitted member | 200 snapshot with `members`, `acks`, `rejections`, `candidate`, `negotiation_error` |
| `DELETE /v1/groups/{id}/members/{participant_id}` | self or leader + epoch + key | 204; leader self-departure disbands |
| `POST /v1/groups/{id}/renegotiate` `{revision}` | leader + epoch + key | 200 `{group_id,revision}` |
| `POST /v1/groups/{id}/ack` `{revision,contract_id,accept,reason}` | member + epoch + key | 200 `{group_id,revision}`; `reason` null on accept, 1-256 bytes on reject |
| `POST /v1/groups/{id}/start` `{revision,contract_id}` | leader + epoch + key | 201 `{session_id,contract_id}`; a lost response replays the same session |
| `GET /v1/sessions/{id}` | exact bound member | 200 `{session_id,boot_id,state,contract,operation_id,close_reason}` |
| `DELETE /v1/sessions/{id}` | bound member + epoch + key | 204 |

Negotiation is unanimous over the full group of detached
advertisements. Battles require identical explicit engine id and
version; trade carries `engine: null`. A capability marked
`required` by anyone must be present in every advertisement and is
then selected `required`; a capability present everywhere is
selected (`active`) only when someone marks it `active` or
`required`, and all-`supported` means off. The selected ruleset is
the first entry in the leader's accepted list present in every
list. Failures surface in the group snapshot as
`negotiation_error {code,capability}` (`negotiation_incompatible`
names the lexically first missing required capability; disjoint
rulesets are `no_common_ruleset`). Membership or advertisement
changes and renegotiation regenerate the candidate and clear
acknowledgements and rejections; rejection records a bounded
reason and blocks start without substituting another ruleset. The
frozen contract is `{id,revision,facility,kind,format,engine,
ruleset,capabilities,participants}` with participants ordered by
seat as `{seat,participant_id,side,battlers}`: two-controller
single/mix/flat formats map seats to sides 0/1 with lanes `[0]` and
`[1]`; double/flat_double use `[0,2]` and `[1,3]`; multi seats
0,2 are side 0 (lanes `[0]`, `[2]`) and seats 1,3 are side 1
(`[1]`, `[3]`); frontier formats map both human seats to side 0
with lanes `[0]` and `[2]` (the opposing side has no network seat);
trade has side null and empty battlers. Ending a
session returns participants to their facility; presence outlives
sessions, and a rematch needs a new group.

## Events

`GET /v1/presences/{id}/events?after&wait` is the single ordered
per-presence stream. Event sequences are canonical decimal strings
starting at 0; `after` is required and a future cursor is 400, a
cursor behind the retained window is 410 `event_cursor_expired`,
and losing live activity history closes that activity while the
presence survives. Queues retain at most 512 events and 512 KiB per
presence with events of at most 64 KiB, and one page is at most
256 KiB, stopping before the cap with `next_after` at the last
returned sequence. Events are `{seq,type,payload}` with these
types `presence_changed` (empty payload), `group_changed`,
`session_started`, `session_closed`, `presence_closed`,
`friend_code_shared`, and `operation_reserved`. No event carries a
roster, private identifiers, or another account's friend code
except an explicitly targeted share to its intended recipient.
Only one poll per device may be in flight (409
`poll_in_progress`); the poll runs concurrently with commands, holds
no lock across its wait, and re-authenticates before copying its
page, so revocation or friend removal mid-poll cannot deliver a
stale authorized view. Shutdown cancels waits.

## Trades

A frozen trade session (Union Room or Wi-Fi Club) first exchanges
complete inspectable party snapshots. Snapshots are ephemeral and
memory-only; the durable round below copies exactly one selected
record per seat. Live trade commands require the bound device, the
current recovery epoch, and a live session. Durable reads,
aborts, and application acknowledgements are account-authorized
and remain available after the session or boot is gone.

| Method and path | Auth | Success |
| --- | --- | --- |
| `GET /v1/sessions/{id}/trade` | Bearer, bound member | 200 `{session_id,phase,visible_revisions,submitted_seats,staged_seats,cursors,trade_id}` |
| `PUT /v1/sessions/{id}/trade/party` `{expected_party_revision,settled_trade_id,trade_seq,local_save_sha256,mon_schema,party:[{slot,mon_base64,sha256,required_capabilities}]}` | Bearer + epoch + key | 200 `{party_revision,phase}` |
| `GET /v1/sessions/{id}/trade/parties/{seat}` | Bearer, bound member | 200 one seat's visible party; `parties_pending` (409) until both initial parties are in |
| `PUT /v1/sessions/{id}/trade/cursor` `{party_revision,side,slot}` | Bearer + epoch | 204; cursors are coalesced (burst 2, then 429) and carry no authority |
| `POST /v1/sessions/{id}/trades` `{trade_id,contract_id,revision}` | Bearer + epoch, `Idempotency-Key` = `trade_id` | 201 new round; 200 exact durable retry |
| `PUT /v1/trades/{id}/offer` `{expected_revision,offer:{party_revision,party_slot,sha256}}` | Bearer + epoch, bound device | 200 durable summary |
| `GET /v1/trades/{id}` and `GET /v1/trades/{id}/outcome` | Bearer, participant account | 200 durable summary |
| `POST /v1/trades/{id}/confirm` `{revision,manifest_sha256}` | Bearer + epoch, bound device | 200 current outcome |
| `POST /v1/trades/{id}/abort` `{reason:"user_cancel"}` | Bearer + epoch, participant account | 200 terminal outcome |
| `POST /v1/trades/{id}/applied` `{manifest_sha256,trade_seq,resulting_local_save_sha256}` | Bearer + epoch, participant account | 200 application receipt |
| `GET /v1/playthroughs/{id}/trades?after=0&limit=50` | Bearer, owner | committed trades ordered by resulting sequence, with `current_trade_seq`, `active_trade_id`, `next_after` |

Party submissions are 1–6 records (`gen4-mon-v2` records only, at
most 16 KiB decoded each, canonical padded base64, digest-bound).
Each slot also carries `required_capabilities`: the exact content
contracts that record needs (at most 32 entries, `[]` for a
base-only record), derived from the record's actual resolved
content. The list is part of the snapshot identity — changing
only a list is a different snapshot (`409 party_conflict` on a
fresh submission, never a silent replay) — and every slot's list
is returned on the party read. A party is never refused for an
unrelated incompatible slot: peers may browse unavailable slots
without decoding them and simply do not select them.
The server assigns a per-seat `party_revision` starting at 1; an
exact replay does not advance it. Neither party is visible until
both are submitted. The peer view carries no private checkpoint;
the own view carries `{playthrough_id,trade_seq,local_save_sha256}`.
Party bodies are capped at 160 KiB and share the four-slot upload
admission (503 `upload_busy`).

A round is created only from both visible snapshots. Each seat then
offers one frozen slot; changing an offer before any confirmation
revises the round, and the first confirmation freezes offers
(409 `trade_frozen`). When both offers exist the server persists a
shared manifest (`portemon-trade-manifest-v2`): fixed JSON bytes
and their SHA-256 binding the service, epoch, round, expiry,
public contract, and selected records with each selected record's
`required_capabilities`. A newly selected offer is refused
`409 content_capability_incompatible` with no revision, manifest,
or head change when any declared requirement is not a selected
active or required capability of the frozen negotiated contract;
the check runs only for a new selection, after exact replay and
the existing revision/state guards, and never re-negotiates a
committed round. Selected offers carry `required_capabilities`
in summaries before a manifest exists and inside every manifest
offer. The manifest contains no
account, device, playthrough, local-save digest, or trade-sequence
values; clients hash the exact received bytes and never execute
them. A confirmation must present the exact current revision and
manifest digest. The second confirmation commits atomically: both
playthrough trade sequences advance by one and both reservations
clear in the same transaction. There is no persisted
both-confirmed nonterminal state.

The durable summary is `{trade_id,session_id,contract_id,state,
creation_epoch,revision,expires_at,manifest_sha256,terminal_reason,
participants,offers,manifest_base64,own_checkpoint}`. States are
`negotiating`, `prepared`, `committed`, `aborted`; a nonterminal
round restored from an older epoch reports `indeterminate` and
refuses mutations (409 `trade_indeterminate`) instead of inventing
an abort. Once a manifest exists the summary returns it as
`manifest_base64` and `offers:[]`. `own_checkpoint` is exactly
`{playthrough_id,local_save_sha256,expected_trade_seq,
resulting_trade_seq,applied_save_sha256}` with decimal-string
sequences or null, and is visible only to its owner. Unknown or
non-participant trade IDs return 404 `trade_unknown`; a missing
record never implies an abort. Uncertain persistence failures
return 503 `trade_outcome_unknown` with the trade ID: query the
outcome and keep escrow until it resolves.

After a terminal decision the session settles: each seat publishes
one fresh party naming `settled_trade_id`. A commit requires that
seat's application receipt at the resulting sequence; an abort
requires the unchanged sequence. Both fresh parties replace the
visible rosters together and clear the round; one-sided refreshes
are staged invisibly, and no new round starts before the barrier.
Negotiation expires fifteen minutes after creation; settlement
must complete within five minutes of the terminal decision or the
session closes. Retained trade rows share the item budgets: one
item per trade participant row from creation (including empty,
aborted, and indeterminate rounds), charged to that seat's account.

Events to bound participants carry identifiers and state only:
`trade_parties_ready`, `trade_cursor`, `trade_created`,
`trade_offer_changed`, `trade_confirmed`, `trade_decided`, and
`trade_round_ready` (the finish payload). Party bytes and private
checkpoints never appear in event payloads. When maintenance or
an exact retry repairs a live projection whose first publication
was lost, the same events are emitted for the recovered state:
a restored live round re-emits `trade_created` with its trade ID
and current revision, a restored decision emits `trade_decided`
once, and an exact offer/first-confirmation retry republishes
`trade_offer_changed`/`trade_confirmed` if that publication never
landed (each at most once per round per revision/seat). Clients
should treat these events as refresh hints and reload trade
state; duplicates by revision are harmless.

## Battles

A frozen battle session (two or four controllers, every supported
format) coordinates one volatile battle. The server relays opaque
team and choice payloads, supplies one shared seed, and compares
client-reported boundary commitments; it never simulates gameplay,
validates rosters, writes battle state to SQLite, or records
rankings or rewards. Battles belong to one boot: a restart loses
them (404 `battle_unknown`) and never rolls back local saves.

| Method and path | Auth | Success |
| --- | --- | --- |
| `POST /v1/sessions/{id}/battles` `{battle_id,contract_id,revision}` | Bearer + epoch + key | 201 new battle; 200 same-battle acknowledgement from another bound member |
| `PUT /v1/battles/{id}/setup` `{team_schema,team_base64,sha256,diagnostics}` | Bearer + epoch, bound device | 200 safe snapshot |
| `GET /v1/battles/{id}` | Bearer | 200 safe snapshot |
| `GET /v1/battles/{id}/teams/{seat}` | Bearer, bound member | 200 `{seat,team_schema,team_base64,sha256}`; 409 `setup_pending` before the barrier |
| `POST /v1/battles/{id}/boundaries` `{boundary,state_sha256,rng_calls,next}` | Bearer + epoch, bound device | 200 safe snapshot (terminal on desync) |
| `POST /v1/battles/{id}/choices` `{boundary,batch_id,choices_base64,sha256}` | Bearer + epoch, required seat | 200 safe snapshot |
| `POST /v1/battles/{id}/forfeit` `{}` | Bearer + epoch, bound device | 200 terminal snapshot; opposing side wins |
| `POST /v1/battles/{id}/abort` `{reason}` | Bearer + epoch, bound device | 200 terminal snapshot, no winner |
| `GET /v1/battles/{id}/report` | Bearer | 200 bounded diagnostic report; 404 `report_expired` after retention |

Creation requires a frozen `kind:"battle"` session with its exact
contract (a trade session returns 409 `session_kind_mismatch`
before any reservation). Any bound controller may start; the
caller-generated battle UUID reserves the single session operation.
A different battle ID for the same session conflicts and never
displaces the installed battle.

Each controller submits exactly one opaque `gen4-team-v2` payload
(at most 64 KiB decoded, 96 KiB body, canonical base64 bound to its
SHA-256) plus a diagnostics declaration `{client_version,
client_commit,mods}` (`client_commit` null or a lowercase
40-character commit; at most 32 distinct mods). Until every setup
is accepted, no team bytes or digests appear in any snapshot,
event, report, or error. The last setup releases one
cryptographically random uint32 seed (zero is valid) and publishes
`battle_setup` with metadata only; teams are then fetched one seat
at a time through the teams route. The snapshot exposes
`setup:{team_schema,teams:[{seat,team_schema,sha256,diagnostics}],
rng:{algorithm:"gen4-lcrng",seed}}` after the barrier and
`setup:null` before it.

At every boundary (starting at `"0"`) every controller reports
`state_sha256`, the RNG draw count as a canonical decimal string,
and the typed `next` descriptor. All reports are compared against
the canonical seat-0 report; any differing field ends the battle
as `desync` with no winner and no blamed seat. A decision
descriptor `{kind:"decision",batch_id,required_slots,
choice_schema:"gen4-choice-batch-v1",descriptor_sha256}` carries a
nonempty ascending unique subset of the frozen controller seats;
its hash commits to the canonical descriptor bytes `{"batch_id":
%q,"choice_schema":%q,"kind":"decision","required_slots":[...]}`
(sorted keys, no whitespace). Only required seats submit choices
(at most 8 KiB decoded each); no pending choice or digest is
visible before the whole subset is accepted, and the completing
submission publishes exactly one `battle_choices` release event in
seat order and advances the boundary. Nonrequired seats never
submit a forced pass. An ended descriptor `{kind:"ended",
winner_side,reason}` requires `winner_side` 0/1 with
`reason:"win"` or null with `reason:"draw"`.

Exact retries of the current or immediately previous boundary's
setup, report, or choice are inert 200s; changed bytes for the
same identity return 409 `submission_conflict`, and future or
older boundaries return 409 `boundary_out_of_order`. After
termination those routes return 409 `battle_terminal` with the
frozen result. The first terminal transition wins; an exact retry
returns its outcome. Results are `{status,reason,winner_side,
boundary}` with statuses `finished|forfeit|aborted|desync`. Only
an agreed win and an explicit forfeit name a winner side;
timeout, abort, session loss, history loss, and desync never
infer one. Terminal snapshots have `setup:null`,
`agreed_next:null`, `submitted_slots:[]`, and
`boundary` equal to `result.boundary`.

Each phase (setup, boundary agreement, choice release) has a
120-second deadline that only a successful phase transition
resets; incomplete submissions, duplicates, and polls do not
extend it. The hard lifetime is two hours from creation. Expiry
aborts with no winner (`battle_timeout` or
`battle_lifetime_exceeded`). A poll that finds the retained event
cursor stranded terminates the battle as `battle_history_lost`
before answering 410; fetching a snapshot never substitutes for
lost engine history. Session close, presence expiry, and device
revocation abort the volatile battle as `session_closed`.
Normal termination closes the battle session and returns each
still-valid presence to its facility.

Live reads and commands require the exact bound device; unknown
or nonparticipant battles answer 404 `battle_unknown`. Terminal
snapshots and reports remain readable for ten minutes by any
current device of a participant account (at most 256 retained,
oldest evicted), then answer 404 `report_expired` for reports.
The report `{battle_id,session_id,boot_id,contract,participants,
rng,result,mismatch,boundaries,released_choices,truncation}`
preserves setup declarations, the released seed, the last 128
jointly compared boundaries (at most 64 KiB encoded) and released
batches (at most 128 KiB encoded) with explicit truncation flags,
and a mismatch record `{boundary,differing_fields,reports}` whose
field names come from the closed set `state_sha256`, `rng_calls`,
`next.kind`, `next.batch_id`, `next.required_slots`,
`next.descriptor_sha256`, `next.winner_side`, `next.reason`. It
never contains team bytes, unreleased choices, credentials, or
whole saves, and it attributes divergence to no seat or mod.
Battle commands are bounded in their own per-device bucket at the
normal command rate (burst 30, 120 per minute); a 429 mutates
nothing.

Events to bound participants: `battle_created`, `battle_setup`,
`battle_boundary`, `battle_choices`, and `battle_terminal`
(`{session_id,battle_id,result,report_available:true}`).

## Mystery gifts

The server distributes a static catalog of historical Generation IV
gift templates (`gen4-gift-v1`) on a weekly rotation. Templates are
factual generation fields only (species/form, level, ball, trainer
policy, PID/IV/shiny policies, moves, held item, ribbons, locations,
or item/course ids); the server never generates a Pokemon, never
simulates redemption, and never returns raw wondercard bytes or card
presentation text. One gift is offered per week, shared by both
games: the week is `floor((UTC now - 2026-01-05T00:00:00Z) / 7 days)`,
no gift is offered before that epoch Monday, and the schedule cycles
through the active revision's ordered gift ids. `/v1/info` lists
`mystery_gift` in `features`.

- `GET /v1/gifts/active?game_id=heartgold&language=eng&playthrough_id=<uuid>`
  (authenticated, no mutation) returns the current `gift_id`, the
  selected `variant_id`, the `week` as a canonical decimal string,
  `rotation_revision`, `week_start`/`week_end` (RFC 3339 UTC), the
  template SHA-256, and `already_received` for that playthrough.
  `game_id` is `heartgold` or `soulsilver`; `language` is one of
  `eng`, `jpn`, `kor`, `fre`, `ger`, `ita`, `spa`. Unknown values are
  `400 invalid_request`; before the epoch Monday the answer is
  `404 not_found`. The variant is the archived template matching the
  requested language when one exists, otherwise the gift's canonical
  variant (English when available, else the original source).
- `POST /v1/playthroughs/{id}/gifts/{gift_id}` with body
  `{game_id, language, week, rotation_revision}` (the values from the
  active response) plus the current recovery epoch and a UUID
  `Idempotency-Key` claims the currently offered gift. The first
  claim returns `201`; replaying the same gift for the same
  playthrough under a fresh key returns the exact stored receipt
  with `200`, even after the week ends and in another language (the
  variant frozen at first claim wins). The entitlement
  (account, playthrough, gift) is the idempotency contract: a
  claim key creates no key/body binding and never conflicts, at
  any capacity level, so lost-response recovery reads the
  entitlement `GET` below rather than replaying the claim. A new claim that is not the
  current offer — wrong gift, stale week, or stale revision — is
  `409 gift_not_active` and creates nothing. Claiming works for a
  playthrough with no cloud save bytes and never changes the trade
  checkpoint.
- `GET /v1/playthroughs/{id}/gifts/{gift_id}` returns the caller's
  own stored receipt (404 for another account's playthrough), and
  `GET /v1/playthroughs/{id}/gifts?limit=20&after=<cursor>` lists
  receipt headers in claim order (`limit` 1-20, default 20;
  `next_after` continues the list).

A receipt declares an entitlement, not delivery: the client persists
the receipt, tracks the stable `gift_id` in its own save, and redeems
idempotently into its local card album. Receipts are never changed
by schedule edits and survive restart and save deletion (a deleted
save takes no new claim). After a restore whose recovery epoch
predates a claim, the client reconciles explicitly; the server never
grants a duplicate silently. Example payloads live under
`testdata/protocol/gifts/`.

## Asynchronous exchanges

The Global Trade Station is a durable, asynchronous exchange
ledger. `/v1/info` lists `gts` in `features`. One playthrough may
have at most one outstanding listing (open or fulfilled but
unclaimed), and every operation advances the same per-playthrough
trade sequence as synchronous trades, so `/transfers` is the
complete contiguous history. No cloud save bytes are involved:
saves stay optional, and an ordinary save upload at the current
head is accepted while a listing is open. A listing never becomes
the synchronous `active_trade_id`.

Every mutation carries `operation_id` (also the `Idempotency-Key`
header), `creation_epoch`, `playthrough_id`, the expected head as
`trade_seq` (canonical decimal string), the playthrough's current
`attempt_generation` (canonical decimal string, read with the
head from `/transfers` or online-state before escrow), and
`local_save_sha256`. Before journaling or escrowing anything,
the client admits the playthrough identity with
`POST /v1/playthroughs/{id}/online-state` and reads `trade_seq`
and `attempt_generation` from that coherent response; an
ownership mutation or cancel for a playthrough with no admitted
identity is `404` -- a definitive pre-mutation refusal, never an
implicit generation-zero creation inside the mutation -- so the
recovery identity whose generation fences an attempt always
exists before the client removes its record. The first
committed decision returns `201`; resending the exact original
bytes under the same operation returns the stored decision with
`200` and no second effect, from any current paired device of
the same account. Against a retained operation row, the same
operation id with different bytes is `409 idempotency_conflict`;
another account's operation is `404`. An aborted attempt writes
no operation row, so its id carries no retained binding: the
client allocates a fresh operation UUID for every fresh
attempt -- after an abort, and whenever it refreshes the head or
generation -- and never reuses an operation id or edits a
journaled request in place. A journal's identity is its
`(creation_epoch, playthrough_id, operation_id,
attempt_generation, request_sha256)`; the client verifies a
returned abort against all of them before restoring escrow.
Reusing an aborted id is unsupported client behavior the server
cannot detect (there is no abort row to detect it with): a
fresh valid request under a reused id is treated as a new
operation at the current generation, and a retained committed
row then takes precedence over any delayed older-generation
original under that id (`409 idempotency_conflict`), so the
older bytes can still never commit. The outcome object carries `operation_id`, `listing_id`,
`kind` (`gts_deposit`, `gts_exchange`, `gts_withdraw`,
`gts_claim`), `state` (`committed`), `playthrough_id`,
`service_id`, `creation_epoch`, `expected_trade_seq`,
`resulting_trade_seq`, `attempt_generation`, `local_save_sha256`, `request_sha256`,
`decision_sha256`, and the `outgoing`/`incoming` records (or
`null`). A record is `{mon_schema, mon_base64, sha256, preview,
required_capabilities}` under the `gen4-mon-v2` schema: decoded
bytes are 1-16384 canonical base64 with the stated digest,
`required_capabilities` is the record's declared requirement list
(at most 32 entries), and `preview` is the bounded projection
`{species, form, level, gender, shiny, is_egg, nickname, ot_name,
held_item}` whose `species`, `form`, and `held_item` are qualified
references (`{"namespace":"gen4","id":"25"}`; base species
1-493, base form 0-31, base held item 0-65535, with `gen4:0` the
documented form/held-item sentinel only). A non-base preview
namespace must appear in the record's own `required_capabilities`
or the request is `400`. Eggs cannot be deposited
or offered. The server validates shape and matches criteria on
the declared preview only; the client must verify the preview
against its own codec before depositing, offering, or applying,
and no legality of the record is promised.

- `POST /v1/gts/listings` deposits one record. The body adds
  `listing_id`, `game_id`, `profile {game_id, trainer_name,
  avatar_id, language, country, region}`, `mon`, `wanted
  {species, gender, min_level, max_level}`, and
  `supported_capabilities` (the seller's accepted content set for
  this operation, at most 128 entries, `[]` for base-only).
  `wanted.species` is a qualified reference (base 1-493, gender
  `any|male|female|genderless`, inclusive levels 1-100). The
  deposit is refused `409 content_capability_incompatible` with
  no listing or head movement when the outgoing record's
  requirements leave the seller's supported set, or when a
  non-base wanted namespace is not in it; the accepted set is
  snapshotted immutably on the listing and cannot be edited
  afterwards. The
  profile is the shared public trainer profile (trainer name
  1-32 scalars with no control or bidirectional-control code
  points; a region requires a country; `report_ref` is
  server-derived, never client-supplied) — the same validation
  Terminal and Tower apply. The
  deposit advances the depositor's head by one and stores the
  record as the listing's exclusive escrow; a second outstanding
  listing is `409 gts_deposit_exists`.
- `GET /v1/gts/listings?species=gen4:25&capabilities=species.gen5@1&gender=male&min_level=5&max_level=20&country=1&region=2&limit=10`
  searches open listings in the current recovery epoch from
  non-banned publishers. `species` is required and is a canonical
  qualified key (`namespace:id`, e.g. `gen4:25` or
  `species.gen5@1:494`; a bare number is `400`), and
  `capabilities` is required (the buyer's supported set as one
  comma-separated parameter, `capabilities=` for base-only).
  Only listings whose offered requirements are a subset of that
  set are eligible, filtered in the query before the page limit
  so incompatible listings never consume page slots. `gender`,
  levels, `country`, `region`, `wanted_species` (also a canonical
  qualified key), an opaque
  `cursor`, and `limit` 1-20 (default 10) are optional; unknown
  or malformed parameters are `400`. Results are preview-only
  (never record bytes), ascending by listing id, and carry the
  publisher `profile` including the server-derived 32-hex
  `report_ref` (never the account id or the record's OT), plus
  `offered_required_capabilities` and the immutable
  `seller_capabilities` snapshot. The same numeric token under
  different namespaces never matches.
  `GET /v1/gts/listings/{id}` returns one such public preview, or
  `404` once the listing is fulfilled, withdrawn, claimed,
  banned, stale-epoch, or unknown. Both public shapes carry
  `offered_sha256`, the offered record's digest commitment the
  buyer must present to exchange, and both requirement lists;
  record bytes and private identifiers never appear. Detail is
  readable without an advertised set; exchange is authoritative.
- `POST /v1/gts/listings/{id}/exchange` fulfils an open listing.
  The body adds `mon`, `offered_sha256` (the exact offered
  digest), and `supported_capabilities` (the buyer's usable set
  for this operation). The buyer's record must satisfy the wanted
  qualified species, gender, and level band, or the exchange is
  `409 gts_mismatch` and the listing stays open; the same number
  in another namespace is a mismatch, never a match. Admission
  is reciprocal and atomic: the buyer's outgoing requirements
  must fit the buyer's supported set, the offered record's
  requirements must fit it too, and the buyer's record must fit
  the seller's snapshotted set — any miss is
  `409 content_capability_incompatible` with no listing, head,
  or ledger change. Self-exchange through any
  playthrough of the same account is refused. On commit the
  listing leaves public view, the buyer advances one sequence
  and receives the offered record as `incoming`, and the
  seller's head does not move (it advanced at deposit). The
  seller needs no presence or cloud save.
- `POST /v1/gts/listings/{id}/withdraw` (owner, open listing)
  returns the original record as `incoming` and advances the
  owner one sequence. `POST /v1/gts/listings/{id}/claim` (owner,
  fulfilled listing) delivers the buyer's record as `incoming`
  and advances the owner one sequence. Neither terminal body
  carries a capability set, and neither is ever refused for
  capability reasons: committed escrow always settles with its
  stored record and requirement lists, even if the client's
  usable set has since changed. Each moves exactly one
  head; racing operations produce exactly one committed
  transition. Stale expected sequences are
  `409 trade_history_conflict`, a pending synchronous trade is
  `409 trade_pending`, and a listing that has moved on is
  `409 gts_listing_changed`.
- `GET /v1/gts/operations/{id}` returns the caller's own stored
  outcome (404 for another account or an unknown id).
- `POST /v1/gts/operations/{id}/cancel` with `{creation_epoch,
  playthrough_id, request_sha256, original_request_base64}` and
  `Idempotency-Key` equal to the id is the durable fence. The
  original request's exact journaled bytes travel in
  `original_request_base64` (canonical base64, at most the
  96 KiB operation body limit). The cancel envelope's own body
  bound derives from that limit -- the base64 length of a
  maximal original plus a small allowance for the envelope
  members -- so every original the ownership endpoints admit
  can be carried, while the inner original keeps the 96 KiB
  limit unchanged. The server recomputes their
  digest against `request_sha256` and extracts the operation,
  playthrough, epoch, trade sequence, and attempt generation
  from those verified bytes, so no fenced field is ever merely
  asserted by the caller. In the current epoch the cancel
  advances the playthrough's monotonic attempt generation by
  one (an in-place update of the existing playthrough row) and
  returns the deterministic `aborted` decision for that exact
  original request. The fence is generation-wide, not
  per-operation: it aborts every attempt journaled at the
  older generation, from any paired device of the account, and
  every such attempt -- including the late original itself,
  whenever it arrives -- replays its own identical abort
  decision and can never commit, at any trade head and at any
  capacity. A cancel for a playthrough with no admitted
  identity (no preflight ever succeeded) is `404` and fences
  nothing. No operation
  row is written for a fence, so fencing is never refused by
  the operation cap or the item budgets (the counter bump
  is admitted under the emergency physical reserve), and
  arbitrarily many attempts may be fenced at an unchanged head.
  Against an existing operation with a matching hash the cancel
  returns that exact stored decision instead. A stale-epoch
  fence for a missing operation is `409 gts_unknown`, never an
  abort, and an attempt generation ahead of the server's is
  `409 gts_attempt_unknown`. Re-cancelling re-derives the
  identical abort decision without another bump. A generation
  fence creates no operation row, so `GET /v1/gts/operations/{id}`
  stays `404` for a fenced attempt: the cancel response (or the
  late original's abort response) is the known-abort evidence,
  never the 404. Decisions stored before the generation fence
  existed carry no `attempt_generation` member and remain
  readable verbatim through the outcome and history reads. The
  generation-bearing request shape is the first supported
  write format: no deployed client has ever journaled a
  pre-generation request, so exact retries of such requests
  and their cancels are unsupported rather than adapted to.
  A missing generation is never defaulted to zero for a new
  ownership mutation.
- `POST /v1/gts/operations/{id}/applied` with
  `{decision_sha256, trade_seq, resulting_local_save_sha256}`
  records local application of a committed outcome. The first
  exact acknowledgement wins; a different resulting save is
  `409`. Acknowledgement never changes ownership or the head.
- `GET /v1/playthroughs/{id}/gts` returns the owner's outstanding
  listing (with its full records) or a null listing.
  `GET /v1/playthroughs/{id}/transfers?after=<seq>&limit=50`
  returns `{entries, current_trade_seq, attempt_generation,
  active_trade_id, gts_state, next_after}`; each entry is `{kind,
  resulting_trade_seq, decision}` with `kind` one of
  `direct_trade`, `gts_deposit`, `gts_exchange`, `gts_withdraw`,
  `gts_claim`, the synchronous decision embedded exactly as the
  legacy trade summary. A GTS entry's decision is the stored
  canonical outcome encoding verbatim — byte-identical to the
  operation endpoint's response in its outcome fields — and its
  `decision_sha256` is the lowercase hex SHA-256 of that same
  canonical encoding with the `decision_sha256` member empty
  (no trailing whitespace), verifiable by blanking the member
  and hashing the bytes. The legacy
  `GET /v1/playthroughs/{id}/trades` keeps its original shape
  while a playthrough has no committed asynchronous operations,
  and otherwise refuses with `409 transfer_protocol_required`.
  `GET /v1/playthroughs/{id}/online-state` additively carries
  `gts_state` (null, or `{listing_id, state, creation_epoch}`).

Recovery is explicit, never automatic. After a restore, a
nonterminal listing from the snapshot epoch projects as
`indeterminate` in the owner status and online state, disappears
from public view, and blocks new deposits, exchanges, claims,
withdrawals, synchronous trade admission, and save
upload/deletion for its playthrough (`409 gts_indeterminate`)
until the user reconciles outside the automatic protocol;
committed outcomes and history remain readable. A missing
operation is unknown, not an abort: neither a fence nor a late
original request against a restored-away operation may commit,
and the client keeps the record escrowed. Client escrow duties
(journal before sending, apply only on the known decision,
restore local escrow only on a known abort/fence or a definite
pre-mutation rejection) are described with the synchronous
protocol in `docs/game-integration.md`. Example payloads live
under `testdata/protocol/gts/`.

Quota: one item per listing row (charged to its owner) and per
operation row (charged to the acting account) against the shared
account and aggregate budgets; a deposit additionally reserves
the operation slot its eventual completion will take. Exchanges
charge the buyer. Committed terminal claims and withdrawals are
never refused for a new discretionary item, and neither is the
generation fence for a request that never committed (an
in-place attempt-generation bump under the emergency physical
reserve; it writes no row). A banned publisher's
listing is invisible and cannot be matched, while a
counterparty's already-committed outcome stays readable.

## Global Terminal publications

Authenticated players publish three kinds of display snapshot —
PC box data, Dress-Up compositions, and battle videos — and
read one another's snapshots. Publications are display data
only: reading one never grants a record or any ownership, and
no endpoint here advances a trade sequence. `/v1/info` lists
`global_terminal` in `features`. Example payloads live under
`testdata/protocol/terminal/`.

Every publication carries the caller's profile, and creates
under `Idempotency-Key` equal to its `publication_id` (any other
key is `400`): the immutable publication row -- id, owner, exact
request hash -- is then the whole replay binding at every
capacity level, with no separate alias-key semantics. An exact
retry returns the stored publication; the same publication id
with different bytes is `409 idempotency_conflict`.
`{game_id, trainer_name, avatar_id, language, country, region}`
(`game_id` heartgold/soulsilver; trainer name 1-32 scalars with
no control or bidirectional-control code points, preserved
verbatim; avatar identifier in the shared opaque identifier
grammar; language one of the supported set; country and region
0-255 with a region requiring a country). The server copies the
profile into the record and fills `report_ref` from the
account's moderation row; clients never supply it. No account,
device, or playthrough identifier appears in any publication
response. A banned publisher's publications, rankings
contributions, location count, and videos are hidden from every
public read, including direct retrieval by number, until an
operator unbans the account; the publisher's own prior
snapshots are then visible again while unexpired.

- `POST /v1/terminal/boxes` `{publication_id, profile,
  box_name, category, wallpaper, slots, required_capabilities}`
  publishes a box under schema `gen4-box-v2`: `box_name` 1-20
  scalars; `category` one of the six box display categories
  (0-5); `wallpaper` a qualified reference (base wallpapers are
  the default set 0-15 and bonus set 32-39; the gap between is
  refused for the base namespace, while a non-base namespace
  admits named keys such as
  `{"namespace":"wallpaper.aurora@1","id":"glimmer"}`); exactly
  30 slots, each null or `{species, form, shiny, is_egg,
  nickname (0-32), ot_name (0-32), gender
  (male|female|genderless)}` with `species` and `form` qualified
  references (base species 1-493 and base forms 0-31; the base
  default form `{"namespace":"gen4","id":"0"}` is valid for any
  species). Slots carry no record bytes, items, or moves.
  `required_capabilities` is a required top-level set (at most
  128 entries, 4096 canonical bytes, `[]` for base-only) and
  every non-base reference in the box must have its namespace
  declared there entry-for-entry.
- `POST /v1/terminal/dress-up` `{publication_id, profile,
  composition, required_capabilities}` publishes under schema
  `gen4-dress-up-v2` a composition whose `species`, `form`,
  `backdrop`, every accessory `asset_id`, and — when `message`
  is present — its `bank_id`, `message_id`, and each of its at
  most two `word_ids` are qualified references. Base ranges stay
  as before (backdrop 0-17, asset 0-99, bank 0-4, message
  0-255, word 0-65535, with base zero allowed for these resource
  indices; species 1-493, form 0-31), and `pokemon_position
  {x, y (0-255), z (-128..127)}`, accessory coordinates, draw
  order (at most 10), names, gender, and shiny are unchanged.
  `required_capabilities` is the same required top-level set
  and must declare every non-base reference the composition
  uses. No image bytes or free text beyond names is accepted;
  the client renders the assets.
- `POST /v1/terminal/videos` `{publication_id, profile,
  facility, format, engine {id, version}, ruleset,
  participants, species, required_capabilities,
  simulation_capabilities, replay}` publishes a battle video.
  `facility` is one of `colosseum`, `union_room`, `wifi_club`,
  `tower`, `factory`, `hall`, `castle`, `arcade`; `format` one
  of the negotiated battle formats (`single`, `double`, `mix`,
  `flat_single`, `flat_double`, `multi`); `participants` 1-4
  display records `{trainer_name, avatar_id, side (0|1)}` with
  no account identifiers; `species` holds 1-24 qualified species
  references (base species 1-493), distinct by canonical key and
  stored in canonical key order, so `species.gen5@1` token
  `494` and `species.gen9@1` token `494` are two entries, never
  one. `required_capabilities` declares the content contracts
  the replay's species and opaque state/choice bytes actually
  need, and `simulation_capabilities` separately declares the
  exact effective non-base simulation contracts the replay was
  produced under; both are required sets with the shared
  128/4096 bounds, kept distinct because the same content under
  different mechanics is a different replay. The response
  carries a server-generated twelve-digit `video_number`
  (leading zeros preserved). `replay` is the
  data-only `gen4-replay-v2` envelope: canonical base64
  `initial_state_base64` (at most 64 KiB decoded) with
  `initial_state_sha256`, `rng {algorithm: "gen4-lcrng", seed}`,
  1-4096 `batches` whose `boundary` numbers increase
  contiguously from 0, whose `required_slots` are ordered and
  unique, and whose choices match the required slots exactly
  (each at most 8 KiB decoded with its `sha256`), plus `end
  {winner_side, reason (win|draw), final_state_sha256}` where a
  win requires a side and a draw carries none. The canonical
  replay JSON is at most 256 KiB and the request body at most
  512 KiB. The server validates this structure and its digests;
  it does not simulate the battle or verify the claimed result,
  and a video need not originate from a relayed battle.

`publication_id` is a caller-chosen UUID unique across kinds.
Repeating the exact request — the same idempotency key and
body, or the same publication id and bytes while the record is
retained — returns the stored record with no second effect;
the same id with different bytes is `409 idempotency_conflict`.
No receipt row is stored for a publication: this guarantee
lasts exactly while the publication row is retained, and after
retention purge the same id is simply a new publication.
Creation charges one item for the publication row against the
shared account and aggregate budgets and the physical reserve;
refusals publish nothing.
Each account holds at most 20 active publications per kind
(90-day retention from upload, never extended by views) and at
most 256 retained rows in total.

- `GET /v1/terminal/boxes?category&sort=recent|name|popular&after&limit`,
  `GET /v1/terminal/dress-up?species&backdrop&sort=recent|popular&after&limit`,
  and `GET /v1/terminal/videos?facility&species&country&region&sort=recent|popular&after&limit`
  return `{entries, next_after}` headers (id, profile, kind,
  schema label, qualified wallpaper/species/backdrop
  projections, `required_capabilities`, view/save counts,
  creation time) with no replay payload; a video header
  additionally carries its `engine`, `ruleset`,
  `simulation_capabilities`, and sorted qualified species.
  The `species` and `backdrop` list filters take the canonical
  qualified key (`namespace:id`, for example `gen4:25` or
  `species.gen5@1:494`, URL-encoded); a bare number is `400`,
  the other namespace's key never matches, and the full key is
  part of the cursor binding. Discovery takes no capability
  advertisement and never hides a publication because the
  reader lacks a declared capability: headers and details are
  display data rendered with safe placeholders where local
  catalogs cannot resolve a reference. `limit` defaults to 10
  and caps at 20, and `after`
  is a keyset cursor bound to the filter and sort; a cursor
  that does not match is `400`. Lists are live views: ordering
  may drift as new publications and views land between pages.
- `GET /v1/terminal/boxes/{id}` and
  `GET /v1/terminal/dress-up/{id}` return the full snapshot.
  `GET /v1/terminal/videos/{video_number}` returns the full
  video including its replay, under the shared download
  admission. Unknown, deleted, expired, or banned-owned records
  are `404` everywhere, including a well-formed unused number.
- `DELETE` on a box, dress-up, or video route is owner-only
  (another account's record is `404`), hides the record
  immediately, and is idempotent for the owner. The tombstone
  row itself owns the deletion decision (no receipt row is
  required), so hiding a publication stays possible at
  exhausted storage capacity. Payloads are
  reclaimed by bounded cleanup after a seven-day tombstone;
  expired records are reclaimed the same way.
- `POST /v1/terminal/boxes/{id}/view`,
  `POST /v1/terminal/dress-up/{id}/view`, and
  `POST /v1/terminal/videos/{video_number}/view` record the
  first view by an account (one item charged to the viewer,
  at most 1000 distinct viewers per item and 4096 viewer rows
  per account); repeats and the publisher's own view change
  nothing, and a view refused for quota records nothing.
  Reading a detail never counts as a view.
- `POST /v1/terminal/videos/{video_number}/saved` records the
  first save mark per account, reported separately from views.
- `GET /v1/terminal/videos/top?scope=colosseum|frontier`
  returns the 30 most-viewed videos of the scope (frontier is
  tower/factory/hall/castle/arcade), ordered by distinct views,
  then recency, then id.

## Weekly rankings and location

`GET /v1/terminal/rankings?competition_ruleset=<id>` (the
ruleset parameter is required, with no default) returns the
current UTC week (the same Monday anchor as the gift
rotation), its three selected record identifiers, the current
group standings, and last week's group results, all scoped
to that one competition pool. The three records rotate deterministically
(`(week * 3) mod 71` over the supported record identifiers in
ascending order) over the game's ranked-record list: records
the game defines without a statistic are never selected. The
record-to-statistic mapping is committed in
`internal/server/terminal_records.go`. Standings are group
totals only — trainer type (16 groups), birth month (12), and
favorite species (top 20) — ordered by score descending, then
by group identifier ascending (species groups tie-break by
their canonical qualified key), with zero-filled trainer-type
and birth-month groups. There is no individual leaderboard, and the
aggregation is this service's documented adaptation rather than
the original service's algorithm. Last week's results are
computed on read, so banning a contributor changes visible
totals there too.

- `PUT /v1/terminal/rankings/{week}` with `{profile,
  trainer_type (0-15), birth_month (1-12),
  competition_ruleset (required identifier),
  favorite_species (a qualified reference; base ids 0..493,
  where `gen4:0` is the egg/no-species sentinel and stands in
  no species group), records: [{record_id, value}]}` submits
  the week's three selected records exactly, inside the one
  named competition pool. `value` is a canonical decimal
  uint32 string. The week must be the current week
  (`409 ranking_week_changed` for any other, including closed
  weeks). Group memberships freeze at the first submission
  for the week and pool (`409 ranking_group_changed`
  afterwards), and a resubmission keeps the largest value per
  record, so one account contributes at most once per record,
  week, and pool; the same account may contribute
  independently to a different pool. Rows
  charge one item each against the shared budgets; the
  current and three previous weeks are retained and older rows
  are removed by bounded cleanup.
- `PUT /v1/terminal/geonet` `{country, region}` records the
  account's voluntary location, or clears it with `{0, 0}`.
  Countries use the game's enumeration (0 unset, 1-233 named)
  and regions the 64-wide history space (0-63); a region
  requires a country, and unsupported pairs are `400`. Nothing
  is inferred from the connection. `GET /v1/terminal/geonet`
  returns the caller's own selection plus aggregated counts of
  non-banned opted-in locations; no account appears by name.
  A publication's profile location is exactly what its
  uploader submitted. The location row is one item; clearing
  it deletes that row and stores one receipt item, so clearing
  stays possible at exhausted capacity while a
  delayed retry of an earlier clear still cannot undo a newer
  location.

## Wi-Fi Battle Tower rooms

Players download a frozen seven-opponent room, play it locally
against the game's own tower opponents, and may optionally
submit the outcome. The server never runs a battle, awards
battle points, or checks a claimed score; a submitted result is
a claim recorded against the frozen snapshot. `/v1/info` lists
`wifi_battle_tower` in `features`. Example payloads live under
`testdata/protocol/wifi-tower/` (the result fixture's
`__SNAPSHOT_SHA256__` placeholder is replaced with the digest of
the challenge created in the same session).

Ranks run 1..10 and each rank holds fifty virtual rooms
(1..50); HeartGold and SoulSilver share one pool. Every
competitive record is additionally partitioned by an explicit
`competition_ruleset` identifier (1-96 characters, exact
case): it keys the playthrough's rank row, the published-team
slot, candidate selection, and room/leader visibility. It is
an opaque comparable-pool label, not a hash of installed
mods — clients must declare the same ruleset only when the
rules, allowed competitive content, scoring, and sample data
are genuinely comparable, and a different label otherwise
(e.g. a mod that changes battle mechanics or the allowed
roster); cosmetic or unused content does not split a pool.
Base retail clients use the conventional label
`gen4-retail@1`. A playthrough's rank starts at 1 in each pool. The adapted rank policy is:
seven wins promote one rank (capped at 10), two or fewer wins
demote one rank (floored at 1), and three to six wins keep the
rank. This is this service's documented policy, not a
reconstruction of any earlier service's ranking algorithm.

- `GET /v1/playthroughs/{id}/wifi-tower?competition_ruleset=<id>`
  (Bearer; the ruleset parameter is required) returns that
  pool's `rank` and `current_challenge_id` (null when none is
  open), plus `current_challenge_ruleset` naming the open
  challenge's own pool when one exists in any pool. An
  identity that has never created a challenge is `404`; the
  read creates nothing. State is not content-filtered: it
  takes no capability set, and an open challenge stays
  discoverable (and abandonable) whichever pool is queried.
- `GET /v1/wifi-tower/rooms?rank=N&competition_ruleset=<id>&capabilities=<set>`
  and `GET /v1/wifi-tower/leaders?rank=N&competition_ruleset=<id>&capabilities=<set>`
  both require the ruleset and one capability set (possibly
  empty). Rooms returns all fifty rooms with the count of
  eligible published teams the caller's set can interpret in
  that pool. Leaders returns at most thirty room leaders
  (wins = 7 only; earliest achieved wins a room, then team
  id), each with room, rank, wins, team id, the publisher's
  public trainer profile (its `report_ref` is the only
  attribution), and the team's species as qualified
  references in team order. Both responses carry the
  `competition_ruleset`. An empty rank returns no leaders;
  none are fabricated.
- `POST /v1/playthroughs/{id}/wifi-tower/challenges`
  `{challenge_id, game_id, rank, room, mode,
  competition_ruleset, supported_capabilities}` (Bearer + epoch;
  `challenge_id` must equal the `Idempotency-Key`) freezes a
  challenge and returns `201`. `mode` is `ranked` or
  `practice`. A ranked creation must name the playthrough's
  current rank in that pool (`409 tower_rank_changed`
  otherwise); practice may name any rank and room. Only one
  challenge is open per playthrough across every pool
  (`409 tower_challenge_active`). No cloud save
  bytes are needed or read. The challenge row itself (owner,
  playthrough, exact request hash) is the whole replay
  binding -- no receipt row is stored -- for exactly its
  retention lifetime; an exact replay returns the stored
  challenge and changed bytes under the same id conflict.
- `GET /v1/wifi-tower/challenges/{id}` (Bearer, owner only)
  returns the exact frozen snapshot. Other accounts get
  `404`.
- `POST /v1/wifi-tower/challenges/{id}/result`
  `{snapshot_sha256, wins, completed, publish, profile?, team?}`
  (Bearer + epoch + key) records the outcome once and returns
  `{challenge_id, competition_ruleset, wins, old_rank,
  new_rank, published_team_id, completed_at}`; the pool is
  the frozen challenge's own, never caller-supplied. `wins`
  is 0..7 and `completed` must be true. A publishing team's
  `required_capabilities` must be a subset of the support set
  frozen at download, otherwise `409
  content_capability_incompatible` with no mutation; a
  non-publishing result needs no capabilities.
  With `publish: false`, `profile` and `team` must be absent;
  practice results never publish and never move rank. A
  publishing result must be ranked and carries the shared
  trainer profile plus a typed team (below). An exact replay
  (same key and same request) returns the committed outcome;
  changed bytes under the same key are `409
  idempotency_conflict`, and any second decision is `409
  tower_challenge_closed`.
- `POST /v1/wifi-tower/challenges/{id}/abandon` `{}` (Bearer +
  epoch + key) closes an open challenge with no rank change.
  Abandon is contracted by challenge identity: no key or
  request hash is recorded for it (a challenge closed by
  maintenance expiry has no closing key at all), and any
  abandon -- fresh key, re-spaced body, exhausted quota --
  observes or records the challenge's single terminal
  transition and returns the same terminal challenge at every
  capacity level.
  Abandoning a completed challenge is `409 tower_challenge_closed`.

Each frozen snapshot holds exactly seven ordered entries. A
`published` entry is `{kind, team_id, profile, team,
team_sha256}` copied from another account's eligible team in
the requested room at download time; candidates are the
newest teams in the requested pool and room whose declared
`required_capabilities` are a subset of the caller's
`supported_capabilities` — the exact-pool and subset
predicates apply in SQL before the candidate bound, so
incompatible newer teams never crowd out older compatible
ones — deduplicated by publisher account (the requester's
own teams and banned publishers' teams are excluded),
ordered by a deterministic digest of the challenge and team
ids, capped at seven. Remaining slots are `sample`
entries `{kind:"sample", sample_index}` using the lowest
unused indices in 0..6. A sample index names the sample-room
trainer at that position in the client's local sample data, in
order; the server stores no sample team bytes and invents no
human records to fill a sparse room. The challenge response
carries `competition_ruleset` and the frozen
`supported_capabilities`, and `snapshot_sha256` is the
SHA-256 of the canonical frozen object
`{competition_ruleset, supported_capabilities, entries}`
held on the challenge row. It never changes for a retained
challenge: later publications, replacements, publisher bans,
or a client changing its local content set do not rewrite a
frozen snapshot, although banned teams disappear from new
downloads, room counts, and leader lists. A pruned snapshot
keeps its ruleset, digest, and outcome summary, reports
`snapshot_expired: true`, and omits both entries and
`supported_capabilities`.

An open challenge expires thirty days after creation; expiry
frees the slot with no inferred result. Terminal snapshots are
retained for thirty days past the terminal decision, then
pruned to the digest and outcome summary (reads then carry
`snapshot_expired: true`) for ninety days in total. After a
disaster restore, committed results remain readable and
replayable, while an open challenge from the lost epoch
reports `409 tower_indeterminate` and refuses results until
the owner explicitly abandons it; no result is ever inferred.
An unknown, expired, or pruned-away challenge is never proof
of a result (`404 tower_unknown`).

A published tower team is
`{schema:"gen4-tower-team-v2", required_capabilities:[...],
mons:[...]}` with exactly three monsters.
`required_capabilities` is a sorted, distinct capability set
(at most 128 entries, at most 4096 canonical bytes) declaring
every non-base content vocabulary the team's references
resolve through. Each monster carries qualified references
(shared identity contract) for `species` (base 1..493;
distinct by full qualified key, so the same numeric token in
two namespaces may coexist), `form` (base sentinel `gen4:0`
or 0..31), `moves` (exactly four; `gen4:0` only as trailing
unused slots, at least one real move), `held_item`
(`gen4:0` means none; distinct by full key when present),
`ability` (a required qualified reference, base 1..65535)
and optional structured phrase references
(`intro_phrase_id`, `win_phrase_id`, `loss_phrase_id`; base
0..65535), plus `level` (exactly 50), `nature` (0..24),
`ivs` and `evs` (six each; IVs 0..31, EVs 0..255 with a total
of at most 510), `ability_slot` (0..255; an index the client
verifies against the resolved ability, not a content
identity), `gender` (`male`, `female`, or `genderless`),
`shiny`, `friendship` (0..255), `nickname` and `ot_name`
(bounded display names, no controls), and `pid` and
`trainer_id` (uint32). Every visible non-base namespace must
appear in `required_capabilities`. Teams are typed data only
— no opaque bytes. Publication happens only inside a ranked
result, under the frozen challenge's pool and support set:
one active team per publisher, playthrough, pool, and room,
at most twenty active teams per account across every pool
(a new publication at the cap replaces the oldest own team
in the same transaction), visible for ninety days. Teams are
display and local-battle data, never collectible records;
publishing moves no ownership and no trade sequence.

Item charges (shared account and aggregate budgets): one item
per rank row, per challenge row, and per published team row.
Creating a challenge additionally passes the physical
free-space reserve; the terminal result adds no new row and is
never refused a new discretionary item, so
rank update, optional publication, and the committed outcome
land atomically or not at all.

## Cooperative Frontier challenges

A frozen `kind:"frontier"` session (Battle Frontier public
recruitment or mutual-friend Wi-Fi Club, formats `tower`,
`factory_lv50`, `factory_open`, `hall`, `castle`, `arcade`) owns
one boot-scoped challenge. Both humans are side 0 in lanes `[0]`
and `[2]`; the opposing NPC side has no network seat and sends no
choices. The server never simulates the NPC side, facility
mechanics, rewards, or streaks, and writes no challenge state to
SQLite: a restart loses the challenge and its session (404), and
no result is inferred after boot loss.

| Method and path | Auth | Success |
| --- | --- | --- |
| `POST /v1/sessions/{id}/frontier` `{challenge_id,contract_id,revision}` | Bearer + epoch + key, `Idempotency-Key` equals `challenge_id` | 201 new challenge; 200 exact repeat by either bound member with the same seed |
| `GET /v1/sessions/{id}/frontier` | exact bound member | 200 `{challenge_id,session_id,contract_id,format,phase,barrier,seed,agreed_next,submitted_slots,battle_count,active_battle_id,last_battle_result,result}` (`seed` is a bare uint32; counters are decimal strings; unavailable fields are null) |
| `POST /v1/sessions/{id}/frontier/boundaries` `{challenge_id,barrier,state_sha256,rng_calls,next}` | Bearer + epoch + key, bound device | 200 safe snapshot (terminal on report mismatch) |
| `POST /v1/sessions/{id}/frontier/choices` `{challenge_id,barrier,batch_id,choices_base64,sha256}` | Bearer + epoch + key, required seat | 200 safe snapshot |
| `POST /v1/sessions/{id}/frontier/abort` `{challenge_id,reason}` | Bearer + epoch + key, bound device | 200 terminal snapshot; `reason` is `user_cancel` or `client_error` |

Start allocates one cryptographically random uint32 seed and
publishes `frontier_started` once. A different challenge ID for
the same session conflicts. Child battles use the unchanged
`POST /v1/sessions/{id}/battles` route and battle relay, but the
battle ID and zero-based `battle_index` must be the pair both
reports agreed; any other ID returns 409
`frontier_battle_not_agreed`. A normal child finish publishes
`battle_terminal`, `operation_finished`, and
`frontier_battle_finished`, releases the reservation, advances
`barrier` and `battle_count`, resets the progress deadline, and
leaves the session active; it does not close the challenge. A
child forfeit, desync, abort, or timeout instead terminates the
challenge and closes the session with no inferred winner.

At every barrier (starting at `"0"`) both humans report
`state_sha256`, the RNG draw count, and one typed `next`
descriptor; every field must agree or the challenge desync-closes
with no result. Decision descriptors are
`{kind:"decision",batch_id,stage,required_slots,
choice_schema:"gen4-frontier-choice-v1",descriptor_sha256}` with
`required_slots` a nonempty ascending subset of `[0,1]` and a
digest over the canonical descriptor bytes `{"batch_id":%q,
"choice_schema":%q,"kind":"decision","required_slots":[...],
"stage":%q}`. Common stages are `lobby_party`, `setup`,
`between_battles`, `retire`, and `finish_round`; `tower` adds
`tower_opponents`, both factory formats add `factory_rentals`
and `factory_swap`, `hall` adds `hall_type`, `castle` adds
`castle_service`, and `arcade` adds `arcade_roulette`. Battle
descriptors are `{kind:"battle",battle_id,battle_index,
descriptor_sha256}` (index equal to `battle_count`) and ended
descriptors are `{kind:"ended",result,descriptor_sha256}` with
`result` one of `completed`, `defeated`, or `retired`; a
`completed` end requires at least one finished child. Only
required seats submit sealed choices (at most 8 KiB decoded
each, canonical base64 bound to SHA-256); the completing
submission publishes exactly one `frontier_choices` event in
required-seat order and advances the barrier. Agreement publishes
`frontier_boundary_agreed` with metadata only. No pending report
hash or choice bytes appear in snapshots or events before
release.

Exact retries of the current or immediately previous barrier are
inert 200s; changed bytes return 409 `submission_conflict`, and
future or older barriers return 409 `boundary_out_of_order`.
Barriers after the terminal return 409 `frontier_terminal` with
the frozen result. A finished child ID can never be agreed again;
its creation retry is still acknowledged from its retained
terminal record without reopening it. Each completed transition
(start, barrier agreement, choice release, child creation, and
normal child finish) resets a 120-second progress deadline;
incomplete submissions and polls do not extend it. The hard
lifetime is two hours from start. At most 64 decision barriers
may precede one child, at most 32 child battles and 512 barriers
may occur per challenge. Events to bound participants:
`frontier_started`, `frontier_boundary_agreed`,
`frontier_choices`, `frontier_battle_finished`, and
`frontier_terminal` (`{challenge_id,session_id,result}`).
Terminal snapshots remain readable by the bound members while
the closed session is retained, then return 404. The terminal
`result` is `completed`, `defeated`, or `retired` for an agreed
end and `aborted` otherwise; `last_battle_result` carries the
last child battle result object when one finished or terminated.

## Rate limits

Credential issuance, recovery, and pairing creation share 5 per minute
per IP and 100 per minute globally. Normal authenticated commands allow
120 per minute per device with burst 30. Save uploads allow 12 per
minute per device with burst 3. Limited responses are 429
`rate_limited` with `Retry-After`, and a 429 never mutates state, so a
save retry with the same key and body is safe. Limiter keys use the
peer IP, coalescing IPv6 to /64, or a forwarded address only when the
peer is loopback or an exact configured trusted proxy
(`PORTEMON_TRUSTED_PROXIES`). Limiter state holds at most 4096 entries and expires
after ten idle minutes.

## Error codes

`invalid_request` (400), `invalid_credentials` (401),
`account_not_recoverable` (401), `not_found` (404),
`method_not_allowed` (405), `payload_too_large` (413),
`unsupported_media_type` (415), `hash_mismatch` (422), `rate_limited`
(429), `unavailable` (503, retryable), `internal_error` (500),
`recovery_epoch_changed` (409), `pairing_consumed` (409),
`pairing_not_approved` (409), `pairing_not_approvable` (409),
`pairing_expired` (409), `pairing_pool_full` (503),
`friend_unknown` (404), `self_friend` (409), `friend_limit` (409),
`save_deleted` (409 or 410), `trade_pending` (409),
`trade_history_conflict` (409), `revision_conflict` (409),
`idempotency_conflict` (409), `quota_exceeded` (409), and
`upload_busy` (503, retryable), `account_online` (409),
`presence_expired` (409), `presence_busy` (409), `group_full` (409),
`group_revision_conflict` (409), `invite_expired` (409),
`contract_conflict` (409), `session_busy` (409),
`negotiation_incompatible` (409), `no_common_ruleset` (409),
`poll_in_progress` (409), `event_cursor_expired` (410), and
`online_full` (503, retryable), `trade_unknown` (404),
`trade_indeterminate` (409), `trade_frozen` (409),
`trade_expired` (409), `trade_outcome_unknown` (503, retryable),
`parties_pending` (409), `wrong_device` (403), and
`record_schema_incompatible` (409), `battle_unknown` (404),
`session_kind_mismatch` (409), `submission_conflict` (409),
`boundary_out_of_order` (409), `battle_terminal` (409),
`setup_pending` (409), `report_expired` (404),
`gift_not_active` (409),
`gts_deposit_exists` (409), `gts_listing_changed` (409),
`gts_mismatch` (409), `gts_indeterminate` (409), `gts_unknown`
(409), and `transfer_protocol_required` (409),
`ranking_week_changed` (409), and `ranking_group_changed`
(409), `tower_challenge_active` (409),
`tower_rank_changed` (409), `tower_challenge_closed` (409),
`tower_indeterminate` (409), `tower_unknown` (404),
`frontier_terminal` (409), `frontier_battle_not_agreed` (409),
and `frontier_barrier_limit` (409).
