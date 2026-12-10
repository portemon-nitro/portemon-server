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
| `GET /v1/account` | Bearer | 200 `{account_id,display_name,device_id,friend_code}` |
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
| `GET /v1/friends` | Bearer | 200 `{friends:[{friend_code,mutual,display_name}]}` |
| `PUT /v1/friends/{friend_code}` `{}` | Bearer + epoch | 200 `{friend_code,mutual,display_name}` |
| `DELETE /v1/friends/{friend_code}` | Bearer + epoch | 204, idempotent |

ASCII lowercase codes normalize to uppercase; malformed codes return
400 `invalid_request`, well-formed unknown codes return
404 `friend_unknown`, self-registration returns 409 `self_friend`, and
the 128-registration cap returns 409 `friend_limit`. Registration is
directed: adding a code shows no peer name and is invisible to the
peer. Only reciprocal registrations are mutual, and `display_name` is
the peer account display name in that case, otherwise null. The roster
is account-wide across devices and playthroughs. Registration attempts
are limited to ten per minute per account and per IP.

## Saves

Playthrough IDs are client-supplied account-owned UUIDs. A playthrough
identity can exist without cloud payload bytes. Writes require a UUID
`Idempotency-Key` header.

`PUT /v1/saves/{id}` accepts exactly
`{base_revision,trade_seq,game_id,save_schema,payload_codec,payload_base64,sha256,metadata}`
where `metadata` is exactly `{title,player_name,play_time_seconds}`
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
| `GET /v1/playthroughs/{id}/online-state` | Bearer | 200 `{playthrough_id,trade_seq,active_trade_id,recovery_epoch}` |

List paging uses `after` (exclusive lexical save-ID cursor) and
`limit` (1–100, default 100). `next_after` is the last returned ID when
another page exists, otherwise null. List records are
`{save_id,revision,deleted,game_id,save_schema,payload_codec,sha256,metadata,trade_seq,updated_at,device_id}`;
tombstones expose only `{save_id,revision,deleted:true,updated_at}`.
Fetching a tombstoned head or any historical payload of a deleted save
returns 410 `save_deleted` with the tombstone revision in details.
Deleting advances the revision into a permanent tombstone; the ID
cannot be reused. A malformed revision query returns 400; a
well-formed absent or pruned revision returns 404.

Only the newest five payload revisions per playthrough are retained.
Per account: at most 20 live save heads, 1024 playthrough identities
(including tombstones and unsynced identities), and 64 MiB of retained
payload bytes. The configured total logical payload budget
(`PORTEMON_STORAGE_BUDGET_BYTES`, default 2147483648) also bounds
growth. Quotas are computed after proposed pruning inside the write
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
status,advertisement,group_id}`, never account, device, playthrough,
or friend-code data.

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
that friend is in the club. The Colosseum lists public presences in
the facility. Discovery is invalidated with a bare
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
| `GET /v1/presences/{id}/requests` | bound device | 200 `{incoming:[...],outgoing:[...]}` with compact `{participant_id,profile,status}` projections |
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
(`[1]`, `[3]`); trade has side null and empty battlers. Ending a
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
| `PUT /v1/sessions/{id}/trade/party` `{expected_party_revision,settled_trade_id,trade_seq,local_save_sha256,mon_schema,party:[{slot,mon_base64,sha256}]}` | Bearer + epoch + key | 200 `{party_revision,phase}` |
| `GET /v1/sessions/{id}/trade/parties/{seat}` | Bearer, bound member | 200 one seat's visible party; `parties_pending` (409) until both initial parties are in |
| `PUT /v1/sessions/{id}/trade/cursor` `{party_revision,side,slot}` | Bearer + epoch | 204; cursors are coalesced (burst 2, then 429) and carry no authority |
| `POST /v1/sessions/{id}/trades` `{trade_id,contract_id,revision}` | Bearer + epoch, `Idempotency-Key` = `trade_id` | 201 new round; 200 exact durable retry |
| `PUT /v1/trades/{id}/offer` `{expected_revision,offer:{party_revision,party_slot,sha256}}` | Bearer + epoch, bound device | 200 durable summary |
| `GET /v1/trades/{id}` and `GET /v1/trades/{id}/outcome` | Bearer, participant account | 200 durable summary |
| `POST /v1/trades/{id}/confirm` `{revision,manifest_sha256}` | Bearer + epoch, bound device | 200 current outcome |
| `POST /v1/trades/{id}/abort` `{reason:"user_cancel"}` | Bearer + epoch, participant account | 200 terminal outcome |
| `POST /v1/trades/{id}/applied` `{manifest_sha256,trade_seq,resulting_local_save_sha256}` | Bearer + epoch, participant account | 200 application receipt |
| `GET /v1/playthroughs/{id}/trades?after=0&limit=50` | Bearer, owner | committed trades ordered by resulting sequence, with `current_trade_seq`, `active_trade_id`, `next_after` |

Party submissions are 1–6 records (`gen4-mon-v1` records only, at
most 16 KiB decoded each, canonical padded base64, digest-bound).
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
shared manifest (`portemon-trade-manifest-v1`): fixed JSON bytes
and their SHA-256 binding the service, epoch, round, expiry,
public contract, and selected records. The manifest contains no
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
session closes. Retained trade bytes share the save storage
budgets: 4096 bytes of metadata per round from creation, actual
selected-record bytes, the manifest (worst-case 128 KiB reserved
while negotiating), split between the two accounts by seat.

Events to bound participants carry identifiers and state only:
`trade_parties_ready`, `trade_cursor`, `trade_created`,
`trade_offer_changed`, `trade_confirmed`, `trade_decided`, and
`trade_round_ready` (the finish payload). Party bytes and private
checkpoints never appear in event payloads.

## Rate limits

Credential issuance, recovery, and pairing creation share 5 per minute
per IP and 100 per minute globally. Normal authenticated commands allow
120 per minute per device with burst 30. Save uploads allow 12 per
minute per device with burst 3. Limited responses are 429
`rate_limited` with `Retry-After`, and a 429 never mutates state, so a
save retry with the same key and body is safe. Limiter keys use the
peer IP, coalescing IPv6 to /64, or a forwarded address only when the
peer is loopback. Limiter state holds at most 4096 entries and expires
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
`record_schema_incompatible` (409).
