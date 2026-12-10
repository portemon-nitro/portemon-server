# portemon-server

Server for Portémon online features: a small Go coordination service
backed by SQLite. The game stays playable offline; this service only
coordinates identity, durable state, and online sessions.

## Quick start

Linux and WSL2 are the supported development environments. You need
[mise](https://mise.jdx.dev) (it provides the pinned Go and tools via
`mise.toml`) and a C toolchain.

```sh
mise run bootstrap   # install pinned tools and set the git hook
mise run check       # the full local gate, identical to CI
mise run build
mise run version
mise run init        # create the development database in .local-data/
mise run serve       # serve it on 127.0.0.1:8080

curl http://127.0.0.1:8080/v1/info
```

## Documentation

- [.agents/docs/architecture.md](.agents/docs/architecture.md) —
  owners, lifecycle, persistence, HTTP boundary, and extension rules.

## License

AGPLv3; see [LICENSE](LICENSE).
