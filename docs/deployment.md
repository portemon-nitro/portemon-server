# Deployment

Portemon runs on an existing general-purpose VM alongside other
services. Ownership is split sharply:

- **This repository** owns the Go binary, its SQLite data lifecycle
  (`init`/`serve`/`migrate`/`db-check`/`snapshot`/`restore`),
  app-scoped release installation (`scripts/deploy.sh` +
  `deploy/remote-deploy.sh`, `deploy/portemon.service`), and the
  independent Backblaze B2 backup workflow.
- **The personal infrastructure repository** owns the host: OS
  provisioning, users, firewall, DNS, the existing Caddy site and
  TLS for `portemon.gabrielflorio.com`, and the one-time route
  `portemon.gabrielflorio.com -> 127.0.0.1:<loopback port>`.
  Application releases never modify Caddy configuration, firewall
  rules, DNS, or other sites, and never install host packages.

> Status: the application-side machinery below is implemented and
> covered by credential-free checks (`mise run check`,
> `mise run check-ops`). The live cut-over still requires reading
> the actual VM (CPU/RAM/disk, free loopback port, current Caddy
> routes and certificate renewal, SSH access) and the matching
> infrastructure change. Numbers below that depend on the machine
> are marked as such and must be verified there, not assumed.

## Runtime shape

```text
Internet -> existing Caddy (TLS site, infra-owned)
         -> 127.0.0.1:<port> (loopback only, never public)
         -> portemon.service (unprivileged portemon user)
         -> SQLite data directory (persistent, infra-provisioned)
Encrypted snapshots -> Backblaze B2 (scripts/backup.sh)
```

The Go listener binds loopback only (config enforces this). Direct
origin access must be blocked by the host firewall/proxy topology;
verify it during the infra change. `auth.go` honors the first
`X-Forwarded-For` entry only from a loopback peer, so the existing
Caddy configuration must discard or normalize client-supplied
forwarding headers rather than letting clients spoof rate-limit
identities.

## Resource envelope (verify on the actual VM)

Per-feature maxima were historically sized for a larger dedicated
host. The current conservative profile in code:

| Bound | Value | Owner |
| --- | --- | --- |
| Live presences / sessions | 128 / 64 | `online.go` |
| Closed presences retained | 128 | `online.go` |
| Live / terminal battles | 64 / 128 | `battles.go` |
| Queued event bytes per presence | 128 KiB | `online.go` |
| Concurrent large uploads / downloads | 4 / 2 | `server.go` |
| Ephemeral receipts | 4096 entries, 8 MiB total | `online.go` |
| Default logical storage budget | 512 MiB | `internal/config` |
| Physical free-space reserve | 32 MiB kept free | `saves.go` |

The systemd unit adds `GOMEMLIMIT=256MiB` (a soft Go heap target,
not an RSS guarantee), `MemoryHigh=512M`, `MemoryMax=768M`, and
`CPUQuota=200%`. These must be tuned against the measured VM:
worst-case roster/queue/battle sizes, slow save downloads,
simultaneous uploads, and a restic snapshot running next to Caddy
must stay responsive with graceful admission refusals (`503`
busy/full) rather than OOM kills. Re-measure before public traffic
and record the chosen numbers here.

Before enabling public traffic, confirm on the machine: free disk
and the data-directory filesystem, `PORTEMON_STORAGE_BUDGET_BYTES`
sized from it (logical payload budget ≤ measured space minus
snapshots, restore headroom, backup staging, and journal growth),
a restic backup + independent restore drill, and journald retention
for the host.

## Install order

1. **Infrastructure (once, infra repository):** provision the
   `portemon` system user, persistent data directory (for example
   `/var/lib/portemon`), the loopback port choice, the Caddy route
   for `portemon.gabrielflorio.com` with existing TLS, and firewall
   rules that keep the Go listener loopback-only.
2. **Explicit database initialization (once):** with the service
   stopped, create the database as the service user:
   `portemon-server init` with
   `PORTEMON_MODE=production PORTEMON_DATA_DIR=<data dir>`.
   `serve` never creates a database implicitly; a missing or
   corrupt database is a fatal startup error.
3. **Backups:** install `deploy/portemon-backup*.service` +
   timers and the B2 credentials/config (see
   [backup-and-recovery.md](backup-and-recovery.md)), then run one
   manual backup and an independent restore drill before public
   traffic.
4. **Releases:** `scripts/deploy.sh --host ... --artifact ...
   --manifest ... --runtime-config ... --known-hosts ...` with a
   verified release artifact for the host's actual architecture
   (`scripts/build-release.sh` builds linux/amd64 and linux/arm64).
   The runtime config names the public hostname
   (`portemon.gabrielflorio.com`); it only sets
   `PORTEMON_PUBLIC_URL` on first install.

## What a release does (and does not do)

`deploy/remote-deploy.sh` is application-scoped. Per release, as
root on the host, it:

1. Installs the reviewed `portemon.service` unit and reloads
   systemd. Nothing else host-wide.
2. Verifies the release archive and manifest, installs to
   `/opt/portemon/releases/<commit>`, and only flips the `current`
   symlink after checks pass.
3. **Checks the database with the currently installed binary** and
   takes the pre-upgrade snapshot with that binary at the old
   schema (the snapshot verifier accepts a known older schema;
   the new binary's strict `db-check` would reject it before
   migration, which is exactly the ordering this avoids).
4. Stops `portemon.service`, runs the new binary's `migrate`, then
   its strict `db-check`.
5. Preserves `/etc/portemon/server.env` if it exists (operator
   configuration, including storage budget, is never regenerated);
   installs the staged environment only on first install.
6. Starts the service and gates on `readyz` over the configured
   loopback listener.
7. Prunes pre-deploy snapshots, config backups, and old release
   directories to the newest three (never the live release).

It never writes Caddy configuration, never calls iptables, never
reloads other services, and never initializes a missing database.
A migration failure leaves the service stopped with the
pre-upgrade snapshot retained; the old binary is not restarted
against a newer schema.

## Operations

- Logs: `journalctl -u portemon` (structured request logs; never
  log payloads, tokens, codes, or opponent team/choice bytes).
  Set host journald retention/rate limits in the infrastructure
  change.
- Health: `GET /readyz` via loopback or through the public proxy.
- Backup status: `backup.sh status` (nonzero when stale >3h or
  failed); monitor backup age and data-directory free space
  externally.
- Upgrade rollback: stop the service, restore the retained
  pre-deploy snapshot (`scripts/restore.sh`), point `current`
  back, start. Never start an older binary against a newer
  schema without restoring the matching database.
