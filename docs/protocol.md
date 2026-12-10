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
`upload_busy` (503, retryable).
