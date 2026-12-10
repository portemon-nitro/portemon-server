# Backup and recovery

The server backs itself up to a single independent destination:
an encrypted [restic](https://restic.readthedocs.io/) repository
in Backblaze B2. There is exactly one configured repository; a
missing repository is never auto-initialized, and a repository-id
mismatch refuses the run before any upload.

## What a backup is

Each run asks the server binary for a consistent snapshot
(`portemon-server snapshot --output DIR`: `VACUUM INTO` a staging
database, verify integrity/foreign keys/metadata, hash it, write
`manifest.json` with `service_id`, `recovery_epoch`,
`schema_version`, and `db_sha256`, sync, publish by rename). The
snapshot directory is pre-checked against the manifest by the Go
snapshot verifier, then uploaded to B2 with restic. The database
file is never copied live.

Local staging under `<data-dir>/backup-staging/` keeps the newest
two completed run directories (pruned by the workflow, and never
while a restore is in progress), per-run status in
`status/b2.json`, and a bounded restic cache directory. The
staging area lives inside the data directory so the systemd
sandbox (`ProtectSystem=strict`, `ProtectHome=true`) can write it
with only the data path writable.

## Configuration

`/etc/portemon/backup-config` (see `deploy/backup-config.example`)
is parsed strictly — exactly these keys, no aliases:

```text
b2_repository=s3:https://<account-endpoint>/<bucket-name>
b2_repository_id=<id from restic cat config>
b2_region=<b2 region>
b2_key_id_file=b2_key_id
b2_secret_key_file=b2_secret_key
b2_password_file=b2_password
```

Credential files are root-owned `0600` files under
`/etc/portemon/credentials/`, loaded by the systemd units as
credentials (`b2_key_id`, `b2_secret_key`, `b2_password`). Scope
the B2 application key to this bucket/prefix only. No OCI
credentials exist on the host anymore; B2-only operation must work
with no other cloud credentials present (covered by
`tests/ops/backup_test.sh`).

Provision the bucket with `infra/backblaze` in this repository
(kept here temporarily; it moves with host provisioning to the
infrastructure repository later, with state/import care). Do not
create a second bucket if the account already has the intended
repository.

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

- `portemon-backup.timer`: hourly `backup.sh run`.
- `portemon-backup-maintenance.timer`: daily
  `backup.sh maintain` — `restic forget --keep-hourly 24
  --keep-daily 7 --keep-weekly 4 --prune` for this application's
  snapshot group, then `restic check` (with `--read-data` on
  Mondays or when `PORTEMON_BACKUP_READ_DATA=1`).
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

1. Stop `portemon.service`.
2. Restore the chosen snapshot with restic to a scratch directory.
3. Run `scripts/restore.sh --snapshot <dir>
   --confirm-service-id <service_id>` (it verifies the service is
   stopped and delegates to the binary's restore command as the
   `portemon` user). Restore changes the recovery epoch: trades
   created after the snapshot report `trade_unknown`, and
   nonterminal rounds resurrected from the older epoch report
   indeterminate (see `.agents/docs/data-integrity.md`). Terminal
   rows in the snapshot stay terminal.
4. Start the service; verify `readyz` and `db-check`.

Drill this on a disposable data directory before public traffic
and periodically after. The local drill in
`tests/ops/backup_test.sh` restores a real snapshot and runs the
real binary's `db-check` on it; the live B2 drill additionally
proves credentials, endpoint, and TLS from the actual host.
