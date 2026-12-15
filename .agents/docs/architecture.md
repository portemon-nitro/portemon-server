# Architecture

## Overview

One Go binary serves HTTP/JSON on an explicitly configured
listener and persists to a single SQLite database file,
`portemon.db`, inside an explicitly configured absolute data
directory. There is no ORM, cache service, or background job
framework. The binary ships as a minimal container image (the
release contract): the process runs as `serve` by default, and
the same image is the explicit one-off CLI for init/
db-check/snapshot/restore. An infra-owned reverse proxy
terminates public TLS and forwards over a private network; the
app binds any explicit IP (loopback by default for development)
and honors forwarding headers only from configured trusted
proxy peers.

## Owners

| Owner | Responsibility |
| --- | --- |
| `cmd/portemon-server` | Command selection, signals, resource lifetime, exit codes |
| `internal/config` | Strict `PORTEMON_*` schema; unknown keys fail |
| `internal/store` | SQLite open/transactions, embedded schema, lock, check, snapshot |
| `internal/server` | HTTP boundary, strict JSON, errors, core endpoints |
| `internal/uuid` | Canonical random UUIDs |

`main` owns the service lock, database handle, and listener. `Server`
borrows the database and never closes it. `Serve` does not return
until handlers drain and the maintenance worker is joined, and it
propagates the single shutdown owner's actual error — a forced
stop is a failed shutdown (nonzero exit), never a clean one; only
a completed drain proves DB/lock ownership may be relinquished.
All concurrent `Shutdown` callers observe that same completion.
The caller closes the database only after `Serve`/`Shutdown`
completes and releases the lock last. Postcommit cleanup runs
under a bounded cleanup context, never a canceled request context
and never unbounded `context.Background()` work under the identity
gate. Shutdown session closure is best-effort ephemeral marking
(TryLock, never a blocking goroutine): interrupted durable rounds
belong to startup recovery.

## Lifecycle

1. Parse the command and configuration before opening resources.
2. Mutating and lifetime commands take the exclusive `.service.lock`
   (`flock`, non-blocking). Read-only `db-check` and `snapshot` do not.
3. `init` is the only command that creates a database: it refuses an
   existing file, creates it `0600`, and removes only the files it
   created if initialization fails.
4. `serve` opens the existing database, verifies its stamped schema
   version is the one this binary implements, constructs the server,
   and only then binds traffic. It never initializes or upgrades a
   database; an unsupported version is fatal and the database must be
   recreated with `init`.
5. Maintenance starts only when `Serve` starts (a failed listener
   startup has no worker to join). On shutdown the server cancels
   process-owned waits, drains in-flight handlers within the one
   shared budget, joins maintenance, and only then returns; a
   budget expiry force-closes and reports failure instead of
   claiming a drain.

## Persistence

- One `*sql.DB` with at most one open connection. Every writable
  connection gets `journal_mode=WAL`, `synchronous=FULL`,
  `foreign_keys(1)`, and `busy_timeout=5000` through the DSN.
- `store.Write` is the only transaction helper: the callback runs once,
  errors roll back, and success is returned only after commit.
- One connection serializes statements, not multi-statement reads: an
  authoritative projection assembled from several queries (trade head
  plus outstanding listing, history page plus its fence) must be read
  from one database snapshot — a single joined statement or one read
  transaction — and detached before the response is written. Two
  individually valid queries can otherwise compose a state that never
  committed.
- Migrations are embedded SQL files (`001_core.sql`, then increasing
  numbers) applied in order, each with its ledger row in the same
  transaction. Ledger checksums are SHA-256 over the file bytes;
  altered history, gaps, and schemas newer than the binary are fatal.
- `server_meta` holds the durable `service_id` and `recovery_epoch`
  UUIDs. Ordinary restarts preserve both; each `serve` generates a fresh
  `boot_id`.
- `snapshot --output DIR` copies through `VACUUM INTO` from a read-only
  connection into a private staging directory, verifies the copy
  (integrity, foreign keys, metadata), hashes it, writes
  `manifest.json`, syncs files and directory, and publishes by rename.
  The output directory (which must not exist) contains exactly
  `portemon.db` and `manifest.json`; the manifest records
  `format` (`portemon-backup-v1`), `service_id`, `recovery_epoch`,
  `schema_version` (decimal string), `created_at`, `server_commit`, and
  `db_sha256`.

## HTTP boundary

- Core endpoints: `GET /healthz` (liveness, no storage access),
  `GET /readyz` (bounded `SELECT 1` plus schema check, 503 envelope on
  failure), and `GET /v1/info` (protocol version, durable identity,
  boot ID, build info). All responses carry `Cache-Control: no-store`
  and `X-Portemon-Recovery-Epoch`.
- Errors use `{error:{code,message,retryable,request_id,details}}` with
  stable codes (`invalid_request`, `not_found`, `method_not_allowed`,
  `payload_too_large`, `unsupported_media_type`, `unavailable`,
  `internal_error`). Internal causes are logged with the request ID and
  never returned.
- Request decoding is strict: media type and charset/encoding checks,
  per-route byte limits (64 KiB default), valid UTF-8, exactly one JSON
  object, duplicate/unknown/wrong-case members rejected, required
  fields validated by the owning handler.
- Expensive bodies are authenticated before taking shared upload
  admission, and socket I/O is deadline-bounded at the transport
  owner (60s read/write timeouts, above the 20s long poll and 30s
  request deadline) so stalled senders cannot hold slots forever.
  Concurrent large downloads are admission-bounded like uploads,
  and the same shared download admission covers expensive
  authenticated reads (trade outcome/history, battle
  report/team, party reads) from load through delivery; trade
  outcome/history also charge the ordinary authenticated read
  bucket.
  Battle commands consume only the battle rate bucket; ordinary
  commands only theirs.
- Header-read timeout 5s, idle timeout 65s, header limit 16 KiB, and a
  30s ordinary request deadline. No transaction or lock is ever held
  across a network wait.

## Resource profile and deployment boundary

Per-feature limits compose into one machine budget (see
`docs/deployment.md` for the measured envelope): live/closed
presences, sessions, battles, queued event bytes, receipts,
concurrent large transfers, and the logical item budget are
all bounded in code, evicted queue entries are cleared rather
than retained by backing arrays, and the container carries
`GOMEMLIMIT` plus operator-set memory/CPU ceilings so admission
refuses gracefully instead of relying on OOM. Admission failures
happen *before* side effects: mutation-receipt growth is
admitted inside the mutation transaction. Receipt replay
without a stored response body is reserved for operations
whose durable domain row is the immutable decision for the
request and itself binds the owner and exact request hash
(publications -- whose creation routes require the idempotency
key to equal the publication id -- and tower records); those
store no receipt row at all, the retained domain row is the
sole binding for its retention lifetime, and writeOnce
refuses a new write to them over quota in its single
post-mutation pass. `writeOnce` is the single admission owner for
every mode: callbacks never pre-admit.
Operations contracted by resource identity instead (gift
entitlements, publication tombstones, tower abandon of an
already-terminal challenge) store no receipt at all.
Mutable operations never re-execute on a retry: they keep
full bounded receipts. Save deletion, a
storage-releasing operation, admits its receipt against the
small emergency reserve and net charge reduction, so
reclamation stays possible below the discretionary floor.
`withReceipt` releases its
reservation on every exit path including panic, quota checks
cover every charged account, and the physical free-space
reserve gates every persistent-growth path (identities, friend
edges, playthroughs, save versions, trade reservations/offers)
with per-operation headroom — while revocation, recovery (small
emergency floor), save deletion (same floor), and terminal
transitions stay possible below the discretionary reserve.

The image, the persistent data mount, and every one-off
lifecycle container share one numeric identity, uid/gid
65532:65532 (distroless `nonroot`, not 65534): the data
directory is provisioned mode 0700 owned by it, backup/restore
wrappers never override it with the host caller's uid, and
the smoke test asserts the real filesystem behavior.

The privileged backup scheduler is a separate trust domain:
its workflow state and staging parent are mandatory,
scheduler-owned (scheduler uid, mode 0700) directories outside
the app-writable data mount, validated on resolved roots
free of symlink components in the scheduler roots; missing,
overlapping (including through a data-directory alias), or
misprovisioned paths fail closed in image mode. Only the
staging `runs/` child is handed to the app identity and
mounted into the one-off snapshot container — never the
scheduler-owned parent, whose mode the image user cannot
traverse — and the scheduler never chowns, reads, uploads, or
prunes through app-controlled paths; host reads accept only
the expected regular snapshot files.

Deployment ownership is split: this repository owns the image
release contract and the full data lifecycle
(init/snapshot/restore) — the application creates and
restores verified local snapshots, and that completed snapshot
directory is its only durable backup interface. Operators
choose backup destinations, tools, retention, and scheduling
outside the application (`scripts/backup.sh` is an optional
provider-neutral restic example composition driven by an
external scheduler, configured purely through restic's native
environment; no storage provider, Terraform root, or backup
credential lives in this repository). The host itself — VM,
Compose orchestration, private network, reverse proxy/TLS,
firewall, DNS, storage provisioning, scheduling, and the
backup destination — is owned by the infrastructure
repository (the official instance's Backblaze B2 repository is
one labeled example there, not an application requirement).
Nothing in this repository provisions hosts or knows provider
details.

## Configuration

| Variable | Required | Default | Rule |
| --- | --- | --- | --- |
| `PORTEMON_MODE` | yes | — | `development` or `production` |
| `PORTEMON_DATA_DIR` | yes | — | Absolute path |
| `PORTEMON_LISTEN` | no | `127.0.0.1:8080` | Explicit IP bind and numeric port (any IP; loopback default, container bind in deployments) |
| `PORTEMON_TRUSTED_PROXIES` | no | empty | Comma-separated proxy IPs/CIDRs trusted for `X-Forwarded-For` |
| `PORTEMON_PUBLIC_URL` | no | empty | HTTPS origin, no path/query/fragment/credentials |
| `PORTEMON_LOG_LEVEL` | no | `info` | `debug`, `info`, `warn`, or `error` |

Production data directories must already exist; development `init` may
create the directory it was explicitly given.

## Extending the service

New features add cohesive files to `internal/server`, register routes
through the same boundary, and make schema changes in
`internal/store/schema.sql` (bumping `currentSchemaVersion` when the
change is incompatible with existing databases). Keep
domain SQL parameterized and inside `store.Write` transactions. Do not
add config keys, endpoints, or tables without an implemented consumer,
and do not expose owner identifiers in public responses.
