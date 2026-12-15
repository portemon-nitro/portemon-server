# Deployment

Portemon ships as a single container image. The application owns
exactly one process and one persistent directory; everything
around it — host, proxy, TLS, DNS, firewall, scheduling — belongs
to the infrastructure that runs the image.

- **This repository** owns the Go binary, its image build and
  release publication (`Dockerfile`, `.github/workflows/release.yml`),
  the data lifecycle CLI (`init`/`serve`/`db-check`/
  `snapshot`/`restore`/`moderation`/`version`), and an optional provider-neutral
  restic example workflow (`scripts/backup.sh`, driven by an external
  scheduler). The durable backup contract is the verified local
  snapshot directory the CLI produces; where completed snapshots are
  copied, encrypted, retained, and scheduled is the operator's choice
  (see [backup-and-recovery.md](backup-and-recovery.md)). The image
  runs as the single numeric identity uid/gid
  65532:65532 (the distroless `nonroot` identity); every
  lifecycle container uses that identity, and the persistent
  data directory is provisioned mode 0700 owned by it.
- **The infrastructure repository** owns the host: the VM, Docker
  Compose orchestration, the private application network, the
  Caddy site and TLS for `portemon.gabrielflorio.com`, DNS, the
  firewall, data-directory/disk provisioning, the backup schedule,
  and the backup destination (for the official instance, a restic
  repository in Backblaze B2 — one labeled example, not a
  requirement for independent hosts). Application releases never
  modify host state and never touch the proxy, firewall, or DNS.

> Status: the image is built and smoke-tested by the release
> workflow (init/serve/readyz/snapshot/db-check/clean SIGTERM on
> a read-only root filesystem as uid/gid 65532:65532, production mode, snapshot while serving). The live-host
> integration (private network, proxy forwarding, metadata
> isolation, measured resource limits) is the infrastructure
> owner's change and is not exercised here. Numbers below that
> depend on the machine must be verified there, not assumed.

## Runtime shape

```text
Internet -> existing Caddy (TLS site, infra-owned)
         -> portemon:8080 on a dedicated private network
            (no published port, no public listener)
         -> portemon-server image (uid/gid 65532:65532, read-only root)
         -> /data (persistent directory, infra-provisioned)
Verified snapshots -> operator's off-host backup destination
                     (any tool; optional example: scripts/backup.sh + restic)
```

The image's default command is `serve`; the same image is the
explicit one-off CLI for every lifecycle operation:

The image deliberately defaults no `PORTEMON_MODE`: every
one-off lifecycle invocation must pass it explicitly. Commands
that need only the mounted files also pass `--network none`;
all of them run as the image user (65532:65532), which is why
the data directory above is provisioned mode 0700 owned by
that uid/gid — never world-writable, never the operator's
host uid (no `--user` override):

```sh
docker run --rm --network none -e PORTEMON_MODE=production -v /srv/portemon/data:/data <image> init
docker run --rm --network none -e PORTEMON_MODE=production -v /srv/portemon/data:/data <image> db-check
docker run --rm --network none -e PORTEMON_MODE=production -v /srv/portemon/data:/data <image> snapshot --output /data/new-snapshot
docker run --rm --network none -e PORTEMON_MODE=production -v /srv/portemon/data:/data <image> restore \
    --snapshot /data/new-snapshot --confirm-service-id <service_id>
# account moderation is offline only: stop the service, then resolve, ban, or unban, then restart
#
docker run --rm --network none -e PORTEMON_MODE=production -v /srv/portemon/data:/data <image> moderation lookup --report-ref <ref>
docker run --rm --network none -e PORTEMON_MODE=production -v /srv/portemon/data:/data <image> moderation ban --report-ref <ref> --reason "<text>"
docker run --rm --network none -e PORTEMON_MODE=production -v /srv/portemon/data:/data <image> moderation unban --report-ref <ref>
# serve is the image default command (in production, via the
# Compose service with its private network and resource limits):
docker run --rm -e PORTEMON_MODE=production -v /srv/portemon/data:/data <image> serve
```

`init` is the only command that creates a database; `serve`
never creates one implicitly, and a missing data directory or
database is a startup failure. Nothing auto-initializes on
container start, and there is no anonymous
ephemeral production volume: the data directory is an explicit,
persistent mount owned by uid/gid 65532:65532, mode 0700.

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
| `PORTEMON_STORAGE_BUDGET_ITEMS` | no | 131072 | Item budget shared by saves, trade rounds, gift receipts, and asynchronous exchange listings/operations (one item per retained row); size it from measured disk capacity |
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
| Cooperative challenges | 1 per frontier session; 512 barriers / 32 child battles per challenge | `frontier.go` |
| Queued event bytes per presence | 128 KiB | `online.go` |
| Concurrent large uploads / downloads | 4 / 2 | `server.go` |
| Ephemeral receipts | 4096 entries, 8 MiB total | `online.go` |
| Default item budget | 131072 items | `internal/config` |
| Terminal publications | 20 active per kind per account, 90-day retention, 256 KiB max canonical payload (512 KiB video request bodies) | `terminal_content.go` |
| Terminal views / rankings / location | 1000 distinct viewers per item, 4096 viewer rows per account; 4 retained ranking weeks; one location row per account | `terminal_content.go`, `terminal_rankings.go` |
| Wi-Fi tower challenges / teams | 1 open challenge per playthrough, 20 active challenges per account, 256 retained challenges and 20 active teams per account; 30-day challenge expiry, 90-day team visibility | `wifi_battle_tower.go` |
| Physical free-space reserve | 32 MiB kept free (+ per-operation headroom; 4 MiB emergency floor for recovery only) | `saves.go` |

Sample container ceilings (see `deploy/compose.example.yml`):
`GOMEMLIMIT=256MiB` (soft Go heap target, not an RSS guarantee),
768 MiB hard memory limit, 2 CPUs. These must be tuned against
the measured VM — budget for the whole host (Caddy, OS, snapshot
and restic memory), not just the Go heap — and re-measured
before public traffic. Likewise size
`PORTEMON_STORAGE_BUDGET_ITEMS` from measured free disk minus
snapshots, restore headroom, backup staging/cache, Docker/log
growth, and the reserve above.

## Releases and upgrades

The release workflow is the only release path, and its
canonical check (`mise run check`) gates publication: the
architecture image jobs need the successful check job — which
also resolves the release version once for every job — and the
manifest job needs both architecture jobs (each smoke-tested
by digest, with `/v1/info` version/commit asserted against the
workflow inputs). A failed check or smoke therefore publishes
no deployment tag. Ordinary CI likewise builds and smoke-tests
the native image (no registry write) on every push.

Published tags (`sha-<commit>`, `v<version>`) are mutable
release pointers, not immutable guarantees: a re-dispatch can
overwrite them. Pin deployments to the recorded manifest-list
**digest**, which identifies the exact multi-arch image.
Base images in the `Dockerfile` are pinned by digest
(Dependabot proposes updates); a release cannot change because
an upstream tag moved.

First GHCR publication defaults to a private package even for
a public repository. Before handing a digest to the
infrastructure owner, an operator must set the package public
once (GitHub package settings; not automated here) and verify
an anonymous pull of the actual manifest, e.g. `docker pull
ghcr.io/portemon-nitro/portemon-server@sha256:<digest>` with
no `docker login`. The VM needs no GHCR credential for a
public package.

Upgrade procedure (deployment owner executes):

1. Stop the application service (Compose stop/recreate without
   starting the new image yet).
2. Take a verified snapshot with the **old** image:
   `snapshot --output <dir>` (one-off container, same mount).
3. Run `db-check` with the **new** digest as a one-off. It proves
   the database's stamped schema version is the one the new binary
   implements; there is no in-place upgrade path.
4. On check failure: leave the service stopped. If the failure is
   an unsupported schema version, the pre-release database (and any
   snapshot taken at that version) cannot be carried into the new
   schema: recreate the database with `init` explicitly. Restore
   the pre-upgrade snapshot explicitly if rollback is chosen; never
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
- Backups: completed local snapshots are the contract; the
  operator's scheduler copies them off-host with their own tool
  (the optional `scripts/backup.sh` restic example: `run` hourly,
  `maintain` daily, `status` for alerting); see
  [backup-and-recovery.md](backup-and-recovery.md).
- Moderation: bans are an offline operator action under the
  exclusive storage lock (see the protocol doc's moderation
  section): stop the service, run `moderation lookup|ban|unban`,
  restart. The commands refuse while the service holds the lock.
  Bans live in the database and are carried by snapshots;
  restoring a snapshot older than a ban undoes that ban, so
  reconcile bans issued after the restored snapshot's time.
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
