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

The OCI host stack, verified release builds, and the manual deploy
path are documented in [docs/deployment.md](docs/deployment.md).
Encrypted hourly backups to OCI Object Storage and Backblaze B2,
restore, and the B2-only recovery drill are documented in
[docs/backup-and-recovery.md](docs/backup-and-recovery.md).
The code and its credential-free checks (`mise run check-infra`,
`mise run check-ops`, `mise run release`) are ready; the live
deployment itself is pending the recovered cloud account and a
selected domain, as recorded in that runbook's checklist.

## License

AGPLv3; see [LICENSE](LICENSE).
