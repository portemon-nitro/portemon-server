# Deployment runbook

This runbook provisions one small OCI VM, initializes its data
volume explicitly, builds verified release artifacts, and deploys
them by hand. The application is a single Go binary behind Caddy on
one host; SQLite data lives on a separate mounted volume.

**Status:** the code and credential-free checks are ready. Live
deployment is **pending** the recovered OCI account values and a
selected domain (see the checklist at the end). Nothing here has
been applied to a real account, and no hostname, OCID, or credential
is invented in this repository.

## Layout on the host

| Path | Owner | Purpose |
| --- | --- | --- |
| `/var/lib/portemon` | `portemon` | Mountpoint of the data volume; holds `portemon.db` |
| `/var/lib/portemon/backup-staging` | `portemon` | Staging directory for completed backup snapshots |
| `/etc/portemon/data-volume.uuid` | root | Expected filesystem UUID (one line), verified by the mount guard |
| `/etc/portemon/server.env` | root | Non-secret service configuration |
| `/opt/portemon/releases/<commit>/portemon-server` | root | Immutable verified releases |
| `/opt/portemon/current` | root | Symlink to the active release, replaced atomically |
| `/usr/local/lib/portemon/require-data-volume.sh` | root | Mount guard run before every service start |

The service runs as user `portemon`, binds only `127.0.0.1:8080`,
and is started by systemd unit `portemon.service`. Caddy is the only
public listener and only exists while public activation is enabled.
Production `serve` never creates a database: initialization is an
explicit one-time step below.

## Prerequisites

- A trusted operator machine with this repository, mise
  (`mise run bootstrap` installs the pinned tools, including
  Terraform, TFLint, and Caddy), and `ssh`/`scp`.
- The recovered OCI account values in the table below.
- Nothing else: CI and local checks need no credentials.

### Account inputs (supplied after recovery)

From the recovered tenancy, supplying real values through Terraform
variables (never commit them; use a local, ignored tfvars file or
`TF_VAR_*` environment variables):

| Input | Root | Source |
| --- | --- | --- |
| `tenancy_ocid` | both | Recovered tenancy |
| `compartment_ocid` | both | Existing compartment chosen for this stack |
| `home_region` | both | The tenancy home region (verify before planning) |
| `object_storage_namespace` | both | Namespace returned by the account |
| `state_bucket_name` | bootstrap | Lowercase bucket name for Terraform state |
| `operator_group_ocid` | bootstrap | Existing operator group |
| `backup_bucket_name` | oci | Lowercase dedicated backup bucket name |
| `backup_group_ocid` | oci | Existing backup group |
| `availability_domain` | oci | AD name in the home region |
| `image_ocid` | oci | Ubuntu 24.04 ARM64 image OCID for the region |
| `ssh_allowed_cidrs` | oci | Your own source CIDRs (never `0.0.0.0/0`) |
| `ssh_authorized_key` | oci | Your public SSH key |

The operator and backup groups, their memberships, and the OCI
Customer Secret Key are established in the account outside this
repository; Terraform only writes the two bucket-scoped IAM
policies. Authentication for Terraform comes from your OCI
profile/configuration, never from variables committed here.

Before the first apply, compare this stack against the account's
remaining Always Free allowance (1 OCPU / 6 GB, 50 GB boot + 50 GB
data here). Static sizes cannot prove a zero bill if other resources
already consume the allowance. If A1 capacity is unavailable, stop
and retry the same reviewed plan later; never substitute a paid
shape silently.

## 1. Bootstrap the Terraform state bucket

```sh
terraform -chdir=infra/bootstrap init -input=false
terraform -chdir=infra/bootstrap plan -out=bootstrap.tfplan
# review the plan, then:
terraform -chdir=infra/bootstrap apply bootstrap.tfplan
```

Review carefully: the only resources are one private, versioned
state bucket and one IAM policy. The bucket and (in the application
root) the data volume and backup bucket carry `prevent_destroy`,
but that protection disappears if the resource block is removed —
always review the plan; never use destroy as a routine procedure.

Record the outputs (`backend_bucket`, `backend_namespace`,
`backend_region`, `backend_key`) and **export the bootstrap state
file into your recovery kit** outside OCI. Losing it loses track of
the state bucket itself.

## 2. Provision the host stack

Create an ignored backend config next to `infra/oci` (for example
`infra/oci/backend.tfvars`, already covered by the `*.tfvars`
ignore rule):

```hcl
bucket    = "<backend_bucket output>"
namespace = "<backend_namespace output>"
region    = "<backend_region output>"
key       = "portemon-server/terraform.tfstate"
```

```sh
terraform -chdir=infra/oci init -input=false -backend-config=backend.tfvars
terraform -chdir=infra/oci plan -out=infra.tfplan
# review: VM.Standard.A1.Flex 1 OCPU/6 GB, 50 GB boot + 50 GB data,
# SSH only from your CIDRs, no 80/443 while public activation is off
terraform -chdir=infra/oci apply infra.tfplan
```

Cloud-init prepares the host (packages including pinned Caddy,
service user, units, narrow sudo rules) and leaves the service and
Caddy stopped. It does not initialize the data volume or install a
release. Note the instance public IP from the outputs.

## 3. Initialize the data volume (once, explicitly)

The data volume attaches as `/dev/oracleoci/oraclevdb`. Copy the
initializer and guard to the host and run the initializer as root
exactly once per volume:

```sh
scp scripts/require-data-volume.sh scripts/initialize-data-volume.sh \
  <operator>@<instance-ip>:~/.portemon-deploy/
ssh <operator>@<instance-ip> \
  'sudo ~/.portemon-deploy/initialize-data-volume.sh --device /dev/oracleoci/oraclevdb --format-empty'
```

`--format-empty` is required to create a filesystem on a blank
device; without signatures the script refuses to guess. Re-running
against an existing filesystem mounts it and leaves its contents
untouched. The script writes the expected UUID to
`/etc/portemon/data-volume.uuid`, adds an idempotent fstab entry,
mounts at `/var/lib/portemon`, creates `backup-staging/`, and
verifies the result with the shared mount guard. Never format a
device that already carries a filesystem or a partition table; the
script fails closed in those cases.

## 4. Initialize the database (once, explicitly)

Database initialization is performed with the release binary's
`init` command as the `portemon` user (production mode refuses to
implicitly create its data directory, and `serve` never
initializes). The automated deploy path only relies on the narrow
sudo entries; this one-time step uses the operator account's sudo
(runuser) on the host:

```sh
scp dist/portemon-server_<version>_linux_arm64.tar.gz <operator>@<instance-ip>:~/.portemon-deploy/
ssh <operator>@<instance-ip> 'mkdir -p /tmp/portemon-init && tar -xzf ~/.portemon-deploy/portemon-server_<version>_linux_arm64.tar.gz -C /tmp/portemon-init'
ssh <operator>@<instance-ip> \
  'sudo runuser -u portemon -- env PORTEMON_MODE=production PORTEMON_DATA_DIR=/var/lib/portemon PORTEMON_LISTEN=127.0.0.1:8080 PORTEMON_PUBLIC_URL= PORTEMON_LOG_LEVEL=info /tmp/portemon-init/portemon-server init'
```

Deploy itself refuses to run against an uninitialized database, so
this step order matters: volume first, database second, deploy
third.

## 5. Build a release

From a clean, committed tree:

```sh
mise run release                                   # default version 0.1.0
PORTEMON_RELEASE_VERSION=1.2.3 mise run release    # explicit version
```

This produces `dist/portemon-server_<version>_linux_<arch>.tar.gz`
and matching `.manifest.json` files for amd64 and arm64. Each
archive contains exactly two members at its root: the binary as
`portemon-server` and `manifest.json`. The manifest
(`portemon-release-v1`) binds the full commit, version, Go version,
OS/architecture, and the binary SHA-256. Verify before deploying:

```sh
tar -tzf dist/portemon-server_<version>_linux_arm64.tar.gz
sha256sum dist/portemon-server_<version>_linux_arm64.tar.gz
cat dist/portemon-server_<version>_linux_arm64.manifest.json
```

Rebuilding the same commit with the same toolchain produces
byte-identical archives. The GitHub release workflow builds the
same artifacts from a tag or manual dispatch; deployments always
use a local artifact file — the host never downloads `latest`.

## 6. Deploy

First pin the host key from a trusted channel (compare the
fingerprint out-of-band, for example via the OCI console), then
write the runtime configuration from Terraform output:

```sh
terraform -chdir=infra/oci output -json runtime_config > runtime-config.json
```

`runtime-config.json` is git-ignored and contains only
`{format: "portemon-runtime-v1", public_enabled, public_hostname}`.
Deploy the artifact matching the host (arm64 for the A1.Flex
image):

```sh
scripts/deploy.sh \
  --host <operator>@<instance-ip> \
  --artifact dist/portemon-server_<version>_linux_arm64.tar.gz \
  --manifest dist/portemon-server_<version>_linux_arm64.manifest.json \
  --runtime-config runtime-config.json \
  --known-hosts ~/.ssh/known_hosts
```

All validation (manifest shape, archive members, checksums,
runtime JSON, hostname syntax) happens locally before any remote
contact; an untrusted or changed host key stops the deploy at the
first SSH call. On the host, the deploy then:

1. Installs the checked-in service unit and mount guard, and
   verifies the data mount identity.
2. Verifies the archive and binary checksums, the manifest, the
   host architecture, and the binary's embedded version identity.
3. Installs the immutable release directory (an existing directory
   for the same commit must have identical contents).
4. Validates the staged Caddy configuration, then checks the
   database with the new binary — before stopping anything.
5. Backs up the current configuration, stops the service, takes a
   pre-deployment snapshot under
   `/var/lib/portemon/pre-deploy/<timestamp>-<commit>`, and runs
   migrations with the new binary as user `portemon`.
6. Publishes the new release symlink and configuration atomically,
   applies the owned host firewall rules for public activation
   (or removes only those rules and stops Caddy when disabled),
   and starts the service.
7. Polls loopback readiness (`http://127.0.0.1:8080/readyz`).

Re-deploying the already-active commit is supported and is how
hostname/configuration changes reach the host: cloud-init never
reruns, and VM metadata is never rewritten for activation changes.

Failure behavior: a failed snapshot or migration leaves the
service stopped and does **not** restart the previous binary (the
schema may already have advanced); the retained snapshot path and
previous release are printed. A failed readiness check restores
the previous configuration files and leaves the service stopped.
To recover, inspect `journalctl -u portemon`, fix the cause, and
redeploy/investigate deliberately — database restore is a separate,
explicit recovery procedure, never an automatic deploy step (see the
[backup and recovery runbook](backup-and-recovery.md)).

## 7. Rollback

The previous release directory is retained. Binary rollback is
only valid while the previous binary supports the schema on disk:

```sh
ssh <operator>@<instance-ip> \
  'sudo ln -sfn /opt/portemon/releases/<previous-commit> /opt/portemon/.current.tmp && sudo mv -T /opt/portemon/.current.tmp /opt/portemon/current && sudo systemctl start portemon'
```

If a deployment migrated the schema forward, do not roll the
binary back; restore the pre-deployment snapshot instead (separate
recovery runbook) or roll forward with a fixed release.

## 8. Public activation (when a domain exists)

1. Choose a DNS provider and hostname; supply the reserved
   lowercase hostname (punycode for IDNs) as `public_hostname` with
   `public_enabled = true`.
2. Apply Terraform. This changes only cloud ingress (80/443) and
   outputs; the instance and data volume are not replaced and
   user-data does not change.
3. Create the DNS A record from the `dns_a_record` output and wait
   until it resolves to the instance from public resolvers.
4. Regenerate `runtime-config.json` and redeploy the current
   artifact. The deploy updates `/etc/portemon/server.env`
   (`PORTEMON_PUBLIC_URL=https://<hostname>`), installs and
   validates the HTTPS Caddy site, adds only the owned
   `portemon-public-80/443` host firewall rules, and reloads Caddy
   so it can obtain certificates via ACME.
5. Verify externally:

   ```sh
   curl -fsS https://<hostname>/readyz
   curl -fsS https://<hostname>/v1/info
   ```

Disabling public activation is the reverse: apply Terraform
without 80/443 ingress, regenerate the runtime configuration, and
redeploy. The deploy removes only the owned firewall rules and
stops/disables Caddy; other host rules are preserved. There is no
public HTTP fallback for the API.

## Live deployment checklist (pending external inputs)

- [ ] OCI account recovered; tenancy/compartment/home region/namespace verified
- [ ] Remaining free-tier allowance checked (no paid substitution)
- [ ] Bootstrap root applied; state exported to the recovery kit
- [ ] Application root planned and applied; shape/ingress reviewed
- [ ] Data volume initialized explicitly (`--format-empty` once)
- [ ] Database initialized explicitly with the release binary
- [ ] First release deployed with public activation off; loopback readiness verified
- [ ] Domain selected; DNS A record created and resolving
- [ ] Public activation applied and redeployed; HTTPS verified externally
- [ ] Independent encrypted backups initialized and verified, with a
      successful manual run, before public operational readiness is
      declared (see [docs/backup-and-recovery.md](backup-and-recovery.md))
- [ ] Terraform state exported to the recovery kit after apply

Until the first two items are supplied, this checklist stays
pending by design; the credential-free gates
(`mise run check-infra`, `mise run check-ops`, `mise run release`)
are the complete local verification.
