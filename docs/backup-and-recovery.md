# Backup and recovery

The server backs itself up to a single independent destination:
an encrypted [restic](https://restic.readthedocs.io/) repository
in Backblaze B2. There is exactly one configured repository; a
missing repository is never auto-initialized, and a repository-id
mismatch refuses the run before any upload.

## What a backup is

Each run asks the application image for a consistent snapshot
(one-off CLI container sharing the data mount:
`snapshot --output DIR` — `VACUUM INTO` a staging database,
verify integrity/foreign keys/metadata, hash it, write
`manifest.json` with `service_id`, `recovery_epoch`,
`schema_version`, and `db_sha256`, sync, publish by rename).
The snapshot directory is pre-checked against the manifest by
the Go snapshot verifier, then uploaded to B2 with restic. The
database file is never copied live. Local development may
instead point `PORTEMON_SERVER_BIN` at a built binary; there is
no host-installed binary in the deployment contract.

`scripts/backup.sh` runs in a small backup execution
environment owned by the infrastructure scheduler — not inside
the application container. Restic and the B2 credentials live
there only; the application container has no Docker socket, no
B2 credentials, and no restic. The snapshot step is the only
application contact, via a short-lived container from
`PORTEMON_IMAGE` (`PORTEMON_CONTAINER_RUNTIME` selects the
runtime binary). That container always runs as the image's
numeric identity (uid/gid 65532:65532, no host-uid override,
no network); the scheduler itself may be privileged on the
host (root) so it can read the app-owned snapshot files for
upload, but it never runs the application CLI as itself.

State is split by owner. Scheduler-owned workflow state —
the workflow lock and `status/b2.json` — lives in
`PORTEMON_BACKUP_STATE_DIR` (provision it scheduler-owned,
separate from the app-owned data mount; binary/local mode
defaults to the historical `<data-dir>/backup-staging/`).
Snapshot run directories live under
`<data-dir>/backup-staging/runs/` (newest two kept, pruned by
the workflow, never while a restore is in progress): the
script hands that directory to uid 65532 when run as root, so
the one-off container can write there. A non-root scheduler
that is neither root nor uid 65532 cannot share it.
Restic runs with `--no-cache` (no persistent cache on this
host) under a `GOMEMLIMIT` ceiling.

Capacity is guardrailed, not hard-reserved: under the workflow
lock and after the previous status is read, every `run`
preflights free space against twice the live database plus
its WAL (`portemon.db-wal` when present) plus the emergency
reserve (`PORTEMON_BACKUP_RESERVE_BYTES`, a positive bounded
decimal, default 256 MiB); `maintain` applies the same reserve
check before starting any work. A refusal records a failed
attempt (`insufficient_space` / `invalid_reserve`) preserving
the last successful snapshot, so `status` fails immediately
instead of reporting the previous success as healthy. On a
shared filesystem this is a conservative check, not a
guarantee: only a separate/partitioned staging filesystem or
quotas can hard-bound growth. Size the data mount from the
measured database, WAL, retention, and reserve.

## Configuration

The backup config file (`PORTEMON_BACKUP_CONFIG`, see
`deploy/backup-config.example`) is parsed strictly — exactly
these keys, no aliases:

```text
b2_repository=s3:https://<account-endpoint>/<bucket-name>
b2_repository_id=<id from restic cat config>
b2_region=<b2 region>
b2_key_id_file=b2_key_id
b2_secret_key_file=b2_secret_key
b2_password_file=b2_password
```

Credential files are operator-installed (mode `0600`), readable
only by the backup execution environment. Scope the B2
application key to this bucket/prefix only.

Provision the bucket with `infra/backblaze` in this repository
(kept here temporarily as a handoff artifact for the
infrastructure repository; do not apply/destroy real state from
this repo's release process). Do not create a second bucket if
the account already has the intended repository.

Initialize the repository **once, explicitly**, by the operator
(never by the workflow):

```sh
restic -r s3:https://<account-endpoint>/<bucket-name> \
  --password-file /etc/portemon/credentials/b2-password init
restic -r s3:https://<account-endpoint>/<bucket-name> \
  --password-file /etc/portemon/credentials/b2-password cat config
# copy the "id" value into b2_repository_id
```

## Schedule and retention

Scheduling is an external contract owned by the infrastructure
repository (cron, systemd timers on the host, or a Compose
profile — this repo ships no units):

- hourly: `backup.sh run` with `PORTEMON_IMAGE`,
  `PORTEMON_DATA_DIR`, and a scheduler-owned
  `PORTEMON_BACKUP_STATE_DIR` set in the backup environment;
- daily: `backup.sh maintain` — `restic forget --keep-hourly 24
  --keep-daily 7 --keep-weekly 4 --prune` for this application's
  snapshot group, then `restic check` (with `--read-data` on
  Mondays or when `PORTEMON_BACKUP_READ_DATA=1`);
- `backup.sh status` prints the B2 status record as JSON and
  exits nonzero when the last success is older than three hours
  or the last outcome was not success. Alert on it externally.

## Recovery kit (outside the host — mandatory)

Keep independent copies, outside both the VM and B2, of:

- the B2 application key id + secret (bucket-scoped),
- the restic repository password,
- the repository URL and repository id,
- the service id this deployment serves,
- brief restore instructions (this file).

A backup whose keys live only on the backed-up host is not a
backup.

## Restore

1. Stop the application service (the deployment owner stops the
   container; nothing in this repo stops it for you).
2. Restore the chosen snapshot with restic to a scratch
   directory inside the data mount (image mode requires the
   snapshot under `PORTEMON_DATA_DIR`). Make the restored tree
   readable by uid 65532 before invoking the image: a restic
   restore run as root preserves the recorded app ownership;
   a restore as any other user must hand the snapshot files
   over (e.g. `chown` them to 65532:65532, keeping their 0600
   modes) — never widen them to world-readable.
3. Run `scripts/restore.sh --snapshot <dir>
   --confirm-service-id <service_id>` (image mode:
   `PORTEMON_IMAGE=<pinned image>`; the one-off container runs
   as uid/gid 65532:65532 with `--network none`). The Go restore command
   takes the service and maintenance locks itself, so it refuses
   while the server holds the data directory — the lock is the
   fencing proof, replacing any host service-manager check.
   Restore changes the recovery epoch: trades created after the
   snapshot report `trade_unknown`, and nonterminal rounds
   resurrected from the older epoch report indeterminate (see
   `.agents/docs/data-integrity.md`). Terminal rows in the
   snapshot stay terminal.
4. Start the service; verify `readyz` and `db-check`.

Drill this on a disposable data directory before public traffic
and periodically after. The local drill in
`tests/ops/backup_test.sh` restores a real snapshot and runs the
real binary's `db-check` on it; the live B2 drill additionally
proves credentials, endpoint, and TLS from the actual host.
