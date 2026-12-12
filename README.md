<p align="center">
  <img src="images/monstrobook.png" alt="Monstrobook mascot" width="220">
</p>

# Monstrobook

Memory diagnostics and the ongoing Linux resource investigation are documented
in [docs/MEMORY.md](docs/MEMORY.md). Set
`MONSTROBOOK_MEMORY_DIAGNOSTICS` to a dedicated output directory to capture
runtime, process and cgroup samples with lifecycle pprof profiles in a
build from this checkout. The latest [allocation measurements](docs/MEMORY.md#december-13-fixes-and-measurements)
cover synthetic loads. Production RSS remains under investigation.

A fast, lightweight, standalone **backend-only** Go server implementing the
[Audiobookshelf](https://github.com/advplyr/audiobookshelf) **v2.38.0** server
protocol and SQLite schema.

Monstrobook does **not** touch or fork the frontend — it serves the official
upstream web UI directly (pulled from `ghcr.io/advplyr/audiobookshelf:2.38.0` in
Docker, with an experimental `:v3` React UI image workflow) and works as a
drop-in replacement with bidirectional SQLite rollback compatibility.

> **Independent rewrite.** Not affiliated with or endorsed by the upstream
> Audiobookshelf project. Back up `/config` and `/metadata` before switching.

## Why this exists

[Audiobookshelf](https://github.com/advplyr/audiobookshelf) has always been my
favourite self-hosted app. I've consistently voted for it in the
[selfh.st](https://selfh.st/) surveys. It is an excellent piece of software, and
I'm grateful to its maintainers and contributors for building something I
genuinely enjoy using.

I've never been particularly enthusiastic about TypeScript, the complexity of
the npm ecosystem, or the memory overhead that can accompany a Node.js server
(my self-hosted pod kept hitting OOM kills past 2.1 GiB of working set). That's
a personal preference, not a criticism of the people who built Audiobookshelf.

All credit for Audiobookshelf's product, interface, and original functionality
belongs to the upstream project and its contributors.

## Performance & Footprint

Monstrobook is **very fast** — **5× or more faster** in the majority of
benchmarks (including up to 15× faster library scanning with pure-Go audio
probing and 20–50× faster on heavy author/series views). The 8,000-book
benchmark measured ~78 MB of post-workload cgroup memory. A separate
[Linux AMD64 report](docs/MEMORY.md#external-report-from-december-9) recorded
substantially higher usage during background client activity. Monstrobook
ships as a single ~12 MB static `CGO_ENABLED=0` binary.

See [docs/BENCHMARKS.md](docs/BENCHMARKS.md) for full 3-way container latency,
cgroup v2 memory/CPU, and SMB scanning measurements.

## Validation & Clients

- **Automated differential oracle:** Every CI run boots pinned upstream
  TypeScript `v2.38.0` alongside Go and diffs HTTP responses, all 26 SQLite
  tables + `typeof()` storage classes, 3-audience Socket.IO broadcasts,
  filesystem/`metadata.json`, outbound stubs, and bidirectional TS↔Go rollback
  (0 unexpected findings).
- **Hand-validated in daily use:** Everything is manually validated against real
  libraries using the **official web UI**, **Audiobooth**, and **Plappa**.

## History & Design Principles

<p align="center">
  <img src="images/slop_ahead.png" alt="Slop Ahead" width="140">
</p>

Monstrobook is a heavily AI-assisted engineering project started in late October
2026. AI coding agents contribute substantial work under strict direction,
compatibility contracts, and verification — AI-generated code is never trusted
just because it compiles. After an initial prototype and a detour through a
static test harness, the codebase went through a 4-wave greenfield rewrite and
adopted the live **Twin-Server Differential Oracle** that drove 768 divergences
down to 0.

The architecture follows five core principles (see
[ARCHITECTURE.md](ARCHITECTURE.md)):

1. **Two fixed contracts — everything else is idiomatic Go.** The SQLite
   database (`/config` + `/metadata`) and the real-client wire protocol (HTTP
   routes, JSON types, auth flows, Socket.IO events) stay strictly compatible
   with upstream Audiobookshelf so you can switch back and forth at any time.
   Internal JS quirks (Express error HTML, `Number()` coercion, Sequelize
   internals) are not emulated.
2. **Backend-only.** Serve the official upstream web UI unchanged; do not
   maintain a custom frontend.
3. **Typed, simple, compiler-enforced Go.** Typed structs over `map[string]any`,
   explicit `db.Tx` context-carried transactions, `log/slog` logging, and a
   strict acyclic package DAG (`internal/*`) enforced by the Go compiler.
4. **Zero-CGO, minimal runtime footprint.** `CGO_ENABLED=0` static binaries with
   pure-Go SQLite (WAL + read/write pools + additive non-breaking indexes that
   checkpoint cleanly on shutdown) and seek-based pure-Go MP4/M4B, MP3, FLAC,
   and Ogg (Opus/Vorbis) probing, lossless cover extraction, and JPEG/PNG
   resizing — keeping `ffmpeg`/`ffprobe` only for transcoding, M4B encoding, and
   exotic-format fallback.
5. **Security and resource bounds by default.** Request body limits, SSRF
   protection, secret redaction, strict per-user/per-library authorization and
   Socket.IO event scoping, and bounded idle/session/download lifecycles.

## Quick Start

### Docker

Use `ghcr.io/ppoloskov/monstrobook:latest` for the stable release or
`ghcr.io/ppoloskov/monstrobook:dev` for verified development builds from
`master`. Pin `:1.0.0` to stay on that release.

Run with Docker Compose using [docker-compose.yml](docker-compose.yml):

```sh
docker compose up -d
```

Or build the multi-stage image locally (uses
`ghcr.io/advplyr/audiobookshelf:2.38.0` for `/app/client/dist` — no Node build
required):

```sh
docker build -t monstrobook .
docker run -d \
  -p 13378:80 \
  -v ./config:/config \
  -v ./metadata:/metadata \
  -v ./audiobooks:/audiobooks \
  -v ./podcasts:/podcasts \
  -e TZ=UTC \
  monstrobook
```

Existing Audiobookshelf v2.37.2 / v2.38.0 `/config` and `/metadata` volumes work
unchanged, and can be reopened by the upstream TypeScript server at any time.

### Prebuilt Binaries (Linux & macOS)

Tagged releases publish standalone, stripped `CGO_ENABLED=0` binaries for
`linux/amd64`, `linux/arm64`, `darwin/amd64`, and `darwin/arm64` on
[GitHub Releases](https://github.com/ppoloskov/monstrobook/releases) with the
official Audiobookshelf **v2.38.0** web UI embedded (`-tags embedui`) — just
download and run `./monstrobook` (check `./monstrobook --version`, or override
the web UI directory at runtime with `ABS_GO_CLIENT_PATH`).

On macOS, release binaries are unsigned; if Gatekeeper blocks execution, clear
the quarantine attribute once:

```sh
xattr -d com.apple.quarantine ./monstrobook
```

### Local Build & Test

With Nix (recommended — provides Go, Node 22, WebP-enabled `ffmpeg`/`ffprobe`,
and `golangci-lint`):

```sh
nix develop        # or: make nix-shell (direnv: cp .envrc.example .envrc && direnv allow)
make build         # builds stripped ./monstrobook from ./cmd/monstrobook
make test          # runs go test ./... -count=1
```

Or run single targets inside Nix from outside the shell (`make nix-test`,
`make nix-verify`).

Without Nix, building and testing requires Go 1.27+ (matching [go.mod](go.mod)),
Node 22 (for the differential oracle), and `ffmpeg`/`ffprobe` with WebP support
(see [TESTING.md](TESTING.md)).

### Twin-Server Differential Oracle & OpenAPI

```sh
make upstream    # fetch pinned TS v2.38.0 into .oracle-upstream/ (gitignored)
make verify      # run the Twin-Server Differential Oracle (alias: make check / make oracle)
make nix-verify  # run make verify inside nix develop
make openapi     # run the oracle and emit docs/openapi.json
```

## Repository Layout

- `cmd/monstrobook/` — server entrypoint, flags, logging, database startup, and
  shutdown
- `internal/` — domain packages (`auth`, `browse`, `db`, `item`, `library`,
  `media`, `playback`, `podcast`, `realtime`, `scan`, `server`, etc.)
- `testmachine/oracle/` — Twin-Server Differential Oracle, declarative flows
  (`flows/*.json`), route/socket manifests, and `cmd/abs-record` capture proxy
- `docs/` — benchmarks ([docs/BENCHMARKS.md](docs/BENCHMARKS.md)), behaviour
  changes ([docs/CHANGES.md](docs/CHANGES.md)), and generated OpenAPI spec
  (`docs/openapi.json` via `make openapi`)

## Documentation

- [ARCHITECTURE.md](ARCHITECTURE.md) — contracts, design rules, package import
  order, foundation APIs, and request pipeline
- [docs/BENCHMARKS.md](docs/BENCHMARKS.md) — latency, RAM/CPU, and scanning
  benchmarks vs. upstream TypeScript and `audiobookshelf-plus`
- [TESTING.md](TESTING.md) — local acceptance environment and WebP FFmpeg setup
- [ROADMAP.md](ROADMAP.md) — planned features and open decisions
- [docs/CHANGES.md](docs/CHANGES.md) — deliberate behaviour differences
- [docs/openapi.json](docs/openapi.json) — OpenAPI specification (generated via
  `make openapi`)

## License

GPL-3.0, consistent with the upstream Audiobookshelf project. See
[LICENSE](LICENSE).
