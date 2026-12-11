# portemon-server

Server for Portémon online features: small Go coordination service backed by SQLite.

## Quick start

You need [mise](https://mise.jdx.dev) and a C toolchain.

```sh
mise run bootstrap   # install pinned tools and set the git hook
mise run check       # the full local gate, identical to CI
mise run build
mise run version
mise run init        # create the development database in .local-data/
mise run serve       # serve it on 127.0.0.1:8080

curl http://127.0.0.1:8080/v1/info
```

## Deployment

Self-hosting needs only the container image and a persistent
`/data` mount: bring your own reverse proxy/TLS and private
network (a Compose example is in `deploy/compose.example.yml`;
`docs/deployment.md` describes the image contract). The
application ships as a container image
(`ghcr.io/portemon-nitro/portemon-server`, published by the
release workflow with commit/release tags and a recorded
digest): the image runs the single binary against a persistent
`/data` directory. As one labeled example, the author's
instance at `portemon.gabrielflorio.com` runs behind an
infrastructure-owned Caddy/TLS site and backs up to Backblaze
B2 — neither is a requirement for independent hosts.

Backups rest on the verified local snapshot the CLI produces
(`snapshot --output DIR` / `restore --snapshot DIR`): copy
completed snapshots off-host, encrypted, with whatever tool
you already trust. An optional provider-neutral restic
scheduler wrapper (`scripts/backup.sh`, configured purely
through restic's native environment) is provided as an example
composition, and restore plus the recovery drill are documented
in [docs/backup-and-recovery.md](docs/backup-and-recovery.md).
The code and its credential-free checks (`mise run check-ops`,
`mise run release`, `mise run image`) are ready; the live
official-host cut-over follows the runbook checklist once the
actual VM is inspected.

## Accounts and saves with synthetic clients

The account, pairing, friend, and save endpoints are exercised without
a game build by the protocol fixtures in `testdata/protocol/saves/`
and the HTTP tests. A local synthetic walkthrough:

```sh
mise run init
mise run serve   # 127.0.0.1:8080

# 1. Create an account (fixture body). Save the returned device_token
#    and recovery_key somewhere safe; they are shown once.
curl -X POST http://127.0.0.1:8080/v1/accounts \
  -H 'Content-Type: application/json' \
  --data-binary @testdata/protocol/saves/account-create.request.json

# 2. Pair a second device: create a pairing, approve it with the
#    eight-digit code from the first device, then claim it with the
#    claim token. The claim returns a second device_token for the
#    same account and friend code.

# 3. Publish the fixture save from one device, download it from the
#    other, and try a competing write at the same base revision to
#    see the 409 conflict. Authenticated writes carry the bearer token
#    plus the current X-Portemon-Recovery-Epoch header, and save
#    writes carry a fresh Idempotency-Key UUID.
```

Endpoints, error codes, and limits are documented in
[docs/protocol.md](docs/protocol.md). The client work still required
before gameplay can use these endpoints (concurrent transport, safe
save codec, conflict UI, token storage, and local-ID mapping) is
recorded in [docs/game-integration.md](docs/game-integration.md);
endpoint completion alone is not a finished in-game integration.

## License

AGPLv3; see [LICENSE](LICENSE).
