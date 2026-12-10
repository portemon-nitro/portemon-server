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


## License

AGPLv3; see [LICENSE](LICENSE).
