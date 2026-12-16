# Local Test & Oracle Environment

The authoritative verification gate is the **Twin-Server Differential Oracle**
(`make verify`, alias `make check` / `make oracle`); see
[testmachine/oracle/README.md](testmachine/oracle/README.md).

## Reproducible Nix Environment (Recommended)

[flake.nix](flake.nix) pins Go, Node 22, WebP-enabled `ffmpeg`/`ffprobe`,
`golangci-lint`, `sqlite`, and `make` on macOS and Linux (and exports
`ORACLE_NODE_CMD=node`, `FFMPEG_PATH`, and `FFPROBE_PATH` automatically):

```sh
nix develop              # or: cp .envrc.example .envrc && direnv allow
make precommit           # gofmt, go vet, golangci-lint, go test, cross-builds
make upstream            # once: fetch pinned TS v2.39.0 into .oracle-upstream/
make verify              # run the Twin-Server Differential Oracle
```

From outside the shell, use `make nix-test` or `make nix-verify`.

Without Nix, install Go matching [go.mod](go.mod), Node 22, `golangci-lint`, and
an `ffmpeg`/`ffprobe` build with `libwebp`, `libmp3lame`, `aac`, and `libopus`.

## Targeted Checks

```sh
make lint                                            # format + vet + golangci-lint
make oracle-unit                                     # fast pure-Go -race differ tests
make oracle ORACLE_ARGS="-run TestOracleFlows/playback"
```
