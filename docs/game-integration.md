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
with the playthrough on the client.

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
entered; a display name appears only when registration is mutual.
Friendship is account-wide across saves and devices; adding a
playthrough changes nothing about the roster. This account-wide graph
is a deliberate product adaptation, not a claim about retail behavior.
