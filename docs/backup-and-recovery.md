# Backup and recovery runbook

This runbook covers the two independent encrypted backups of the
service database, how to verify them, and how to recover when the OCI
host or account is unavailable. Backups are consistent SQLite
snapshots (`portemon.db` plus `manifest.json`, produced by the server
binary's `snapshot` command) uploaded with [restic](https://restic.io)
to two separate repositories:

- **OCI Object Storage** (S3-compatible endpoint, Customer Secret Key)
- **Backblaze B2** (S3-compatible endpoint, bucket-scoped application
  key; bucket provisioned by `infra/backblaze`)

The live data directory is never backed up directly: restic only ever
receives the two files of one completed snapshot.

**Recovery point:** backups run hourly, so the nominal RPO is one
hour *while backups succeed*. The actual possible loss extends back
to the last successful verified snapshot. A backup-age over three
hours is reported stale; nothing here promises zero data loss.

**Status:** the workflow, scripts, units, and credential-free checks
are implemented and tested locally. Live initialization on real
OCI/B2 accounts and the B2-only recovery drill below are **pending**
until those accounts exist; the steps are recorded here so they can be
executed and signed off, not faked.

## Layout

| Path | Purpose |
| --- | --- |
| `/var/lib/portemon/backup-staging/runs/<run>/` | Completed local snapshots, newest two kept |
| `/var/lib/portemon/backup-staging/status/{oci,b2}.json` | Per-destination status records |
| `/var/lib/portemon/recovery/<operation>/` | Pre-restore copies retained by restore |
| `/etc/portemon/backup-config` | Non-secret targets, repository IDs, credential file names |
| `/etc/portemon/credentials/` | Root-owned (0600) key ID / secret key / password files |
| `/usr/local/lib/portemon/backup.sh`, `restore.sh` | Installed workflow scripts |
| `portemon-backup.timer`, `portemon-backup-maintenance.timer` | Hourly backup, daily maintenance (disabled until setup completes) |

Status fields per destination: `last_attempt_at`, `last_success_at`,
`snapshot_created_at`, `restic_snapshot_id`, `outcome`, `error_code`.
A destination with no success, a failure outcome, or a success older
than three hours is stale and `backup.sh status` exits nonzero.

## Retention

Each repository keeps 24 hourly, 7 daily, and 4 weekly application
snapshots. Retention groups by the stable host `portemon-<service_id>`
and the fixed tag `application` (`--group-by host,tags`), so hostname
or staging-directory changes never create a new group. Other tags are
untouched. The B2 bucket has a lifecycle rule deleting hidden prior
versions one day after hiding; current objects never expire by age —
restic decides what content remains needed.

## One-time setup

### 1. Provision the B2 bucket

```sh
terraform -chdir=infra/backblaze init -input=false
terraform -chdir=infra/backblaze plan -out=b2.tfplan -var bucket_name=<chosen-name>
# review, then:
terraform -chdir=infra/backblaze apply b2.tfplan
```

Export the local state file (`infra/backblaze/terraform.tfstate`) and
outputs (`bucket_name`, `bucket_id`) into the recovery kit (below).
In Backblaze, create a bucket-scoped application key for the
repository and record the account's S3 endpoint (shown in the B2
console); do not guess a region or endpoint.

### 2. Provision OCI backup access

Outside this repository, create a Customer Secret Key scoped to the
backup bucket (`backup_bucket_name` in the OCI root) for the backup
workflow's identity, and record the tenancy's S3-compatible endpoint
and namespace.

### 3. Install credentials on the host (root only)

```sh
install -d -m 0700 /etc/portemon/credentials
# one 0600 file per secret, exactly these names:
#   oci-key-id  oci-secret-key  oci-password
#   b2-key-id   b2-secret-key   b2-password
```

Copy the example and fill in the real non-secret values:

```sh
cp /etc/portemon/backup-config.example /etc/portemon/backup-config
chmod 0644 /etc/portemon/backup-config
```

### 4. Initialize both repositories explicitly (operator only)

The workflow never initializes a repository. Initialize each once,
then record its ID in the config:

```sh
# OCI repository (password file holds the repository password)
AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=... \
  restic -r s3:https://<oci-endpoint>/<bucket> \
  --password-file /etc/portemon/credentials/oci-password init
AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=... \
  restic -r s3:https://<oci-endpoint>/<bucket> \
  --password-file /etc/portemon/credentials/oci-password cat config
# copy the "id" value into oci_repository_id

# Backblaze B2 repository, likewise with its endpoint, bucket,
# application key, and password; record b2_repository_id.
```

### 5. Recovery kit (outside OCI — mandatory)

Independence fails if the only copies live on the OCI VM. Keep the
following in a password manager or encrypted offline kit **outside
OCI** (never in this repository):

- Both repository passwords and both sets of bucket credentials
- Both repository URLs, repository IDs, regions/endpoints, bucket names
- The B2 Terraform state export and outputs; OCI bootstrap outputs
- This runbook's one-time setup facts (service ID, data-volume UUID)

### 6. First backup, then enable timers

```sh
/usr/local/lib/portemon/backup.sh run
/usr/local/lib/portemon/backup.sh status   # must exit 0
systemctl enable --now portemon-backup.timer portemon-backup-maintenance.timer
```

A successful manual run and status check are required before the
timers mean anything. Cloud-init installs the timers disabled.

## Day-to-day operation

```sh
/usr/local/lib/portemon/backup.sh status     # per-destination JSON, nonzero if stale
/usr/local/lib/portemon/backup.sh maintain   # retention prune + repository check
journalctl -u portemon-backup.service        # recent runs
```

Daily maintenance prunes to the policy above and runs `restic check`;
on Mondays (or with `PORTEMON_BACKUP_READ_DATA=1`) it also runs
`check --read-data`. If one destination fails, the other is still
attempted, the failed destination's last-success record does not
advance, and the run exits nonzero. Fix the cause (credentials,
endpoint, repository identity) and rerun; the workflow never creates
a fresh repository to make an error go away.

## Disaster recovery (e.g. B2-only, no OCI)

Prerequisites: the recovery kit, a trusted Linux host with the pinned
restic and a compatible server release binary, and network access to
B2 only. No OCI credential, bucket, or host is contacted.

1. Retrieve and decrypt one application snapshot from B2:

   ```sh
   AWS_ACCESS_KEY_ID=<b2-key-id> AWS_SECRET_ACCESS_KEY=<b2-secret-key> \
     restic -r s3:https://<b2-endpoint>/<bucket> \
     --password-file <b2-password-file> snapshots \
     --host portemon-<service-id> --tag application
   AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=... \
     restic -r s3:https://<b2-endpoint>/<bucket> \
     --password-file <b2-password-file> \
     restore <snapshot-id> --target /path/to/retrieved-snapshot
   ```

   This yields a directory containing exactly `portemon.db` and
   `manifest.json`. Verify `manifest.json`'s `service_id` and
   `db_sha256` against the retrieved database before continuing.

2. On the replacement host (or the original host with the service
   stopped), place the snapshot directory somewhere readable by user
   `portemon`, verify the data volume is the expected mount, then
   restore through the production wrapper:

   ```sh
   /usr/local/lib/portemon/restore.sh \
     --snapshot /path/to/retrieved-snapshot \
     --confirm-service-id <service-id-from-manifest>
   ```

   The wrapper refuses to run while `portemon.service` is active;
   the Go command additionally takes the service and maintenance
   locks and refuses while either is held. Restore preserves the
   service ID and domain rows, migrates the staged copy forward,
   installs **one new recovery epoch** with a provenance row, keeps a
   copy of the previous database under `recovery/<operation>/`, and
   prints the result as JSON (`service_id`, `source_epoch`,
   `recovery_epoch`, `recovery_directory`, `restored_at`).

3. Start the service and verify `/v1/info`: the service ID is unchanged
   and the recovery epoch differs from the snapshot's epoch (visible
   in `X-Portemon-Recovery-Epoch`). Restart once more; the epoch must
   not change again. Normal restarts never rotate the epoch.

4. Expect a rollback boundary: writes acknowledged after the
   recovered snapshot are gone, and credentials issued after it do
   not exist in the restored database. Users re-authenticate with
   their retained account recovery material and re-pair devices; the
   new epoch is what later features use to reject pre-restore
   credentials and unreconciled client state. Do not reconstruct
   missing decisions automatically.

### Interrupted restore

Restore writes a durable `.restore-in-progress` marker before it
replaces anything. While the marker exists, every ordinary storage
command (`init`, `serve`, `migrate`, `snapshot`, `db-check`) refuses
to open the database. After fixing the cause, finish the *same*
operation — same snapshot, same assigned epoch — with:

```sh
/usr/local/lib/portemon/restore.sh --resume \
  --snapshot /path/to/retrieved-snapshot \
  --confirm-service-id <service-id>
```

Resume refuses a different snapshot digest or confirmation, never
mints a second epoch, and never overwrites the retained recovery
copy. If neither the staged database nor the installed database
matches the marker, it fails with the marker retained for manual
operator recovery. Never delete the marker by hand as a shortcut.

## B2-only drill checklist (pending live accounts)

- [ ] Real B2 repository initialized; ID recorded in config and kit
- [ ] Manual backup run succeeds to both destinations; `status` exits 0
- [ ] Timers enabled; next hourly run recorded
- [ ] With OCI credentials removed and endpoints unreachable, a B2
      snapshot was retrieved on a clean host and restored with the
      release binary
- [ ] Restored service reports preserved service ID and a new epoch
- [ ] Possible loss since the snapshot was reported to the operator

Until every box is checked, independent recovery is documented and
locally tested but **not yet proven against the live account**.
