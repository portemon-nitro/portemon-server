# Backup and recovery

The durable backup interface owned by the application is a
**verified, completed local snapshot directory**:
`snapshot --output DIR` publishes exactly `portemon.db` and
`manifest.json` (format, `service_id`, `recovery_epoch`,
`schema_version`, `db_sha256`) atomically — `VACUUM INTO` a staging
database, integrity/foreign-key/metadata verification, hashing,
sync, rename. `restore --snapshot DIR --confirm-service-id ...`
verifies the same manifest/hash before installing the database
and rotating the recovery epoch.

Everything after that — where completed snapshots are copied,
how they are encrypted, how often, how long they are retained,
and how they are monitored — is the operator's choice, made
outside the application: a NAS, an independent local disk, SFTP,
an S3-compatible service, your own Backblaze B2 bucket, or an
existing backup system all work, with no application change.
The image needs only its data mount to run; a remote backup
destination is never required for startup. For any public
deployment, strongly recommend encrypted **off-host** backups
plus an independent recovery kit (below): a repository on the
same failing disk is a snapshot, not disaster recovery. Never
copy the live database/WAL pair as a substitute for the verified
snapshot.

## Copying snapshots with your own tool

A completed snapshot directory is self-contained. Copy the
whole directory with whatever tool you trust, keep the pair
together, then recover it into independent scratch storage and
run `restore` on it with the same image (see [Restore](#restore)).

For example, with [restic](https://restic.readthedocs.io/)
configured entirely through restic's own environment
(`RESTIC_REPOSITORY` / `RESTIC_REPOSITORY_FILE`, a password
file or command, and whichever credentials the chosen backend
needs — a local path, SFTP, S3-compatible storage, Azure, GCS,
rclone, …):

```sh
restic backup /path/to/completed-snapshot
```

provisioned and scheduled by the operator. `scripts/backup.sh`
below is an optional convenience composition of exactly that
idea; it is not a prerequisite for self-hosting.

## Optional restic workflow (`scripts/backup.sh`)

`scripts/backup.sh` runs in a small backup execution environment
owned by the operator's scheduler — not inside the application
container. Restic and all backup credentials live there only;
the application container has no Docker socket, no backup
credentials, and no restic. The snapshot step is the only
application contact, via a short-lived container from
`PORTEMON_IMAGE` (`PORTEMON_CONTAINER_RUNTIME` selects the
runtime binary), or directly via `PORTEMON_SERVER_BIN` for
local development. That container always runs as the image's
numeric identity (uid/gid 65532:65532, no host-uid override,
no network); the scheduler itself may be privileged on the
host (root) so it can read the validated snapshot files for
upload, but it never runs the application CLI as itself, and
it never performs ownership changes or recursive operations
through paths the application can write.

Modes: `run` (snapshot once, upload, record status),
`maintain` (retention + repository check), `status` (print the
status record as JSON; nonzero when the last success is older
than three hours or the last outcome was not success — alert on
it externally).

Configuration is the operator's environment only; there is no
Portemon backup config file and no provider modeling:

- `PORTEMON_DATA_DIR` — the data directory.
- `PORTEMON_BACKUP_REPOSITORY_ID` — the expected restic
  repository id (from `restic cat config`), required for
  `run`/`maintain`. The workflow verifies it before every
  upload and every maintenance run, and never initializes a
  missing repository implicitly: initialize the repository
  once, explicitly, as the operator, then record its id.
- `RESTIC_REPOSITORY` or `RESTIC_REPOSITORY_FILE`, plus
  restic's password/backend configuration
  (`RESTIC_PASSWORD_FILE`, `RESTIC_PASSWORD_COMMAND`, backend
  credentials in restic's own variable names) — inherited
  untouched from the backup environment. The wrapper loads no
  credential files of its own, injects no provider keys, and
  never passes scheduler secrets to the snapshot container or
  puts them in command-line arguments. See
  `deploy/backup.env.example`: copy it to a private file in the
  scheduler environment, fill in the placeholders, and load it
  with `set -a; . /path/to/backup.env; set +a` (every assignment
  in the example is explicitly exported, so plain sourcing also
  hands the settings to the `backup.sh` child process). Never
  source it in — or copy its secrets into — the serving
  container.
- `PORTEMON_IMAGE` xor `PORTEMON_SERVER_BIN` — snapshot source.
- `PORTEMON_BACKUP_STATE_DIR` / `PORTEMON_BACKUP_STAGING_DIR`
  (below), `PORTEMON_BACKUP_RESERVE_BYTES` (capacity reserve),
  `PORTEMON_BACKUP_READ_DATA=1` (force `check --read-data`).

Retention and schedule are the scheduler's policy, not the
application's. As a starting point: run hourly `backup.sh run`,
daily `backup.sh maintain` with the `forget` policy baked into
the script today (`--keep-hourly 24 --keep-daily 7
--keep-weekly 4 --prune` for this application's snapshot group,
then `restic check`, with `--read-data` weekly or on demand).
Change the policy in your scheduler copy if your needs differ;
the application snapshot format does not depend on it.

Status transition: the workflow persists a flat JSON record at
`<state>/status/restic.json` (top-level `"target": "restic"`,
`outcome`, `restic_snapshot_id`, …). The `status` command is the
consumer boundary: it prints that record wrapped as
`{"restic": {...}}` on stdout (and exits nonzero when stale or
failed) — consumers should parse the command output, not the
private file directly. A record written by the former B2-only
workflow (`status/b2.json`) is not read; rename/replace it
operator-side when migrating a live scheduler — there is
deliberately no indefinite compatibility parser.

### Scheduler/application path separation

State is split by owner, and in image mode every piece is
mandatory — there is no fallback into the app-owned tree:

- `PORTEMON_BACKUP_STATE_DIR` — scheduler-owned workflow state
  (the workflow lock and `status/restic.json`). Provision it
  owned by the scheduler's uid, mode 0700, outside the data
  mount.
- `PORTEMON_BACKUP_STAGING_DIR` — scheduler-controlled staging
  parent, owned by the scheduler's uid, mode 0700, outside the
  data mount and separate from the state directory. Its
  `runs/` child (newest two kept, pruned by the workflow, never
  while a restore is in progress) is handed to uid 65532 mode
  0700 and is the **only** staging path mounted into the
  one-off snapshot container, at `/snapshot`, with output at
  `/snapshot/<run-id>`; the serving container never sees the
  staging parent. (Mounting the parent itself would expose its
  scheduler-owned 0700 root to the non-root image user, who
  could not traverse it to reach `runs/`.)

Image-mode invocation without either directory, with one inside
the data mount or the other, with a path that is missing, a
non-directory, or contains a symlink component in a scheduler
root, or with a scheduler root owned by another uid or open to
group/other access, fails closed before any lock, directory
creation, or container run. Disjointness is judged on the
**resolved** roots — the configured data directory is
canonicalized first, so an alias (e.g. a data symlink) that
resolves onto the state or staging tree overlaps and is
refused. This establishes the configured layout under the
supported privilege model; arbitrary bind-mount aliases or a
hostile host administrator are outside what a wrapper can prove
from inside. A non-root scheduler that is neither root nor uid
65532 cannot provision `runs/` and is refused. Binary/local
mode (single principal, developer use only) defaults both
directories to the historical `<data-dir>/backup-staging/`.

Restic runs with `--no-cache` (no persistent cache on this
host) under a `GOMEMLIMIT` ceiling. Capacity is guardrailed,
not hard-reserved: under the workflow lock and after the
previous status is read, every `run` preflights the staging
filesystem's free space against twice the live database plus
its WAL (`portemon.db-wal` when present) plus the emergency
reserve (`PORTEMON_BACKUP_RESERVE_BYTES`, a positive bounded
decimal, default 256 MiB); `maintain` applies the same reserve
check against the staging filesystem before starting any work.
The preflight is one fail-closed probe: a missing or
non-regular database/WAL, a malformed reserve, or an
unreadable filesystem refuses admission instead of passing on
an empty size. A refusal records a failed attempt
(`insufficient_space` / `invalid_reserve`) preserving the last
successful snapshot, so
`status` fails immediately instead of reporting the previous
success as healthy. When the staging parent is on a different
filesystem than the data mount (the recommended layout), budget
that filesystem independently for the retained snapshot copies
plus the reserve, and size the data mount from the measured
database, WAL, and reserve. On a shared filesystem this is a
conservative check, not a guarantee: only a separate/partitioned
staging filesystem or quotas can hard-bound growth.

## Official deployment example

The author's instance at `portemon.gabrielflorio.com` uses a
restic repository in Backblaze B2 (S3-compatible endpoint),
provisioned and scheduled by the infrastructure repository that
runs that host. That is one labeled example of the operator
choices above — bucket provisioning, credentials, and schedule
for that deployment live with the infrastructure owner, not in
this repository — not a requirement for independent hosts.

## Recovery kit (outside the host — mandatory)

Keep independent copies, outside both the host and the backup
destination, of:

- the backup destination's credentials (whatever your chosen
  tool/backend needs),
- the restic repository password (if you use restic),
- the repository location/URL and repository id,
- the service id this deployment serves,
- brief restore instructions (this file).

A backup whose keys live only on the backed-up host is not a
backup.

## Restore

With any backup tool, the recovery shape is the same: get a
completed snapshot directory into independent scratch storage,
then restore it with the application image.

1. Stop the application service (the deployment owner stops the
   container; nothing in this repo stops it for you) and stop
   scheduled backup runs for the duration of the restore.
2. Restore the chosen snapshot to a scratch directory with your
   backup tool (e.g. `restic restore <snapshot-id> --target
   <scratch>`; in image mode the snapshot is then mounted
   read-only at `/snapshot`). Make the restored tree readable
   by uid 65532 before invoking the image: a restic restore run
   as root preserves the recorded app ownership; a restore as
   any other user must hand the snapshot files over (e.g.
   `chown` them to 65532:65532, keeping their 0600 modes) —
   never widen them to world-readable.
3. Run `scripts/restore.sh --snapshot <dir>
   --confirm-service-id <service_id>` (image mode:
   `PORTEMON_IMAGE=<pinned image>`; the one-off container runs
   as uid/gid 65532:65532 with `--network none`). The Go
   restore command takes the service and maintenance locks
   itself, so it refuses while the server holds the data
   directory — the lock is the fencing proof, replacing any
   host service-manager check. Restore changes the recovery
   epoch: trades created after the snapshot report
   `trade_unknown`, and nonterminal rounds resurrected from the
   older epoch report indeterminate (see
   `.agents/docs/data-integrity.md`). Terminal rows in the
   snapshot stay terminal.
4. Start the service; verify `readyz` and `db-check`.

Drill this on a disposable data directory before public traffic
and periodically after. Two committed proofs cover the
composition without any cloud account: `tests/ops/backup_test.sh`
drives the real wrapper and binary against a real local restic
repository (no fabricated provider credentials) and restores a
real snapshot through `db-check`; `scripts/image-smoke.sh` runs
the wrapper as the root scheduler against the built image —
root-owned staging parent, app-owned runs mount — then restores
the restic-restored snapshot through `scripts/restore.sh` and
asserts the service identity survives with a rotated recovery
epoch.
