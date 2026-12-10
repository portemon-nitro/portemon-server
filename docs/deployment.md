# Deployment

Portemon ships as a single container image. The application owns
exactly one process and one persistent directory; everything
around it — host, proxy, TLS, DNS, firewall, scheduling — belongs
to the infrastructure that runs the image.

- **This repository** owns the Go binary, its image build and
  release publication (`Dockerfile`, `.github/workflows/release.yml`),
  the data lifecycle CLI (`init`/`serve`/`migrate`/`db-check`/
  `snapshot`/`restore`/`version`), and the Backblaze B2 backup
  workflow (`scripts/backup.sh`, driven by an external scheduler).
- **The infrastructure repository** owns the host: the VM, Docker
  Compose orchestration, the private application network, the
  Caddy site and TLS for `portemon.gabrielflorio.com`, DNS, the
  firewall, data-directory/disk provisioning, and the backup
  schedule. Application releases never modify host state and
  never touch the proxy, firewall, or DNS.

> Status: the image is built and smoke-tested by the release
> workflow (init/serve/readyz/snapshot/db-check/clean SIGTERM on
> a read-only root filesystem as uid 65534). The live-host
> integration (private network, proxy forwarding, metadata
> isolation, measured resource limits) is the infrastructure
> owner's change and is not exercised here. Numbers below that
> depend on the machine must be verified there, not assumed.

## Runtime shape

```text
Internet -> existing Caddy (TLS site, infra-owned)
         -> portemon:8080 on a dedicated private network
            (no published port, no public listener)
         -> portemon-server image (uid 65534, read-only root)
         -> /data (persistent directory, infra-provisioned)
Encrypted snapshots -> Backblaze B2 (scripts/backup.sh, restic)
```

The image's default command is `serve`; the same image is the
explicit one-off CLI for every lifecycle operation:

```sh
docker run --rm -v /srv/portemon/data:/data <image> init
docker run --rm -v /srv/portemon/data:/data <image> serve
docker run --rm -v /srv/portemon/data:/data <image> migrate
docker run --rm -v /srv/portemon/data:/data <image> db-check
docker run --rm -v /srv/portemon/data:/data <image> snapshot --output /data/new-snapshot
docker run --rm -v /srv/portemon/data:/data <image> restore \
    --snapshot /data/new-snapshot --confirm-service-id <service_id>
```

`init` is the only command that creates a database; `serve`
never creates one implicitly, and a missing data directory or
database is a startup failure. Nothing auto-initializes or
auto-migrates on container start, and there is no anonymous
ephemeral production volume: the data directory is an explicit,
persistent mount owned by uid/gid 65534.

## Configuration

All configuration is environment (`internal/config` is the
strict schema; unknown `PORTEMON_*` keys fail). The image bakes
only `PORTEMON_DATA_DIR=/data` and `PORTEMON_LISTEN=0.0.0.0:8080`.

| Variable | Required | Default | Rule |
| --- | --- | --- | --- |
| `PORTEMON_MODE` | yes | — | `development` or `production` |
| `PORTEMON_DATA_DIR` | yes | `/data` (image) | Absolute path |
| `PORTEMON_LISTEN` | no | `127.0.0.1:8080` | Explicit IP bind and port; loopback for local development, `0.0.0.0:8080` inside the container network |
| `PORTEMON_TRUSTED_PROXIES` | no | empty | Comma-separated proxy IPs/CIDRs whose `X-Forwarded-For` is honored for admission identity; a loopback peer is always trusted, nothing else is by default |
| `PORTEMON_PUBLIC_URL` | no | empty | HTTPS origin, no path/query/fragment/credentials |
| `PORTEMON_STORAGE_BUDGET_BYTES` | no | 512 MiB | Logical payload budget, sized from measured disk capacity |
| `PORTEMON_LOG_LEVEL` | no | `info` | `debug`, `info`, `warn`, or `error` |

Trusted-proxy contract: only the immediate configured peer's
forwarding header is used (first entry), so a direct client can
never spoof its admission identity, and an unconfigured
private-network peer is not trusted. The infrastructure owner
sets `PORTEMON_TRUSTED_PROXIES` to the proxy container's exact
address on the private network and ensures the proxy itself
discards or normalizes client-supplied forwarding headers.

## Resource envelope (verify on the actual VM)

Per-feature maxima compose into one machine budget; admission
refuses gracefully (`429`/`503`) instead of relying on OOM:

| Bound | Value | Owner |
| --- | --- | --- |
| Live presences / sessions | 128 / 64 | `online.go` |
| Closed presences retained | 128 | `online.go` |
| Live / terminal battles | 64 / 128 | `battles.go` |
| Queued event bytes per presence | 128 KiB | `online.go` |
| Concurrent large uploads / downloads | 4 / 2 | `server.go` |
| Ephemeral receipts | 4096 entries, 8 MiB total | `online.go` |
| Default logical storage budget | 512 MiB | `internal/config` |
| Physical free-space reserve | 32 MiB kept free (+ per-operation headroom; 4 MiB emergency floor for recovery only) | `saves.go` |

Sample container ceilings (see `deploy/compose.example.yml`):
`GOMEMLIMIT=256MiB` (soft Go heap target, not an RSS guarantee),
768 MiB hard memory limit, 2 CPUs. These must be tuned against
the measured VM — budget for the whole host (Caddy, OS, snapshot
and restic memory), not just the Go heap — and re-measured
before public traffic. Likewise size
`PORTEMON_STORAGE_BUDGET_BYTES` from measured free disk minus
snapshots, restore headroom, backup staging/cache, Docker/log
growth, and the reserve above.

## Releases and upgrades

The release workflow (`mise run check`, the bare-binary
artifacts, and multi-arch GHCR images
`ghcr.io/portemon-nitro/portemon-server` with immutable
`sha-<commit>` tags, `v<version>` tags, and a recorded
manifest-list digest) is the only release path. Each pushed
architecture image is smoke-tested before the manifest list is
assembled. Pin the deployment to the manifest-list digest.

Upgrade procedure (deployment owner executes):

1. Stop the application service (Compose stop/recreate without
   starting the new image yet).
2. Take a verified snapshot with the **old** image:
   `snapshot --output <dir>` (one-off container, same mount).
3. Start the migration with the **new** digest as a one-off:
   `migrate`, then `db-check`.
4. On migration failure: leave the service stopped. Restore the
   pre-upgrade snapshot explicitly if rollback is chosen; never
   start the old binary against a newer schema.
5. Start the new image and gate on `GET /readyz` through the
   proxy.

First install is the same shape: provision the data directory,
run explicit `init` with the pinned image, then start `serve`.

## Operations

- Logs: container stdout/stderr (structured; never payloads,
  tokens, codes, or opponent team/choice bytes). Log retention
  and rotation are the host owner's (journald/Compose logging).
- Health: `GET /readyz` via the proxy or from the private
  network; `GET /healthz` is liveness only.
- Backups: the external scheduler runs `scripts/backup.sh`
  (`run` hourly, `maintain` daily, `status` for alerting);
  see [backup-and-recovery.md](backup-and-recovery.md).
- Shutdown is SIGTERM: the server drains in-flight handlers and
  joins its maintenance worker inside the stop grace period and
  exits 0 only on a completed drain. A forced stop is a failed
  shutdown (nonzero, interrupted rounds recovered at next
  startup), never a clean one.
- Secret separation: the application container receives no cloud
  credentials, no proxy/TLS private keys or storage credentials,
  and no Docker socket. The VM's service account and certificate
  storage stay with the infrastructure owner; verify the
  application container cannot reach the metadata server or
  those credentials during the host integration.
