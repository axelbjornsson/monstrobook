# Agent Guide: Monstrobook

Read [ARCHITECTURE.md](ARCHITECTURE.md) (contracts, package DAG, conventions)
and [ROADMAP.md](ROADMAP.md) (open work).

**North Star:** Simple, fast, backend-only Go (`monstrobook`) compatible with
**Audiobookshelf v3.0.1** (the default image/binary pairs with the lightweight
static v2.39.0 Vue web UI, while `Dockerfile.v3` pairs with the v3.0.1 Next.js
React UI). Develop on `master` only — no development branches.
Keep [README.md](README.md) and [ROADMAP.md](ROADMAP.md) current.
Master image builds publish `:dev`. Only the stable release workflow owns
`:latest`. Keep automatic latest tagging disabled for the experimental UI.

The resident-memory investigation is tracked in [docs/MEMORY.md](docs/MEMORY.md)
and [handover.md](handover.md). Native AMD64 reproduction, representative media
workloads and the 24-hour soak remain open. Establish their root cause before
choosing runtime tuning. Keep diagnostic sampling opt-in.
The external GC trace covers only the isolated 256 MiB run. Reproduce the
default run's background client activity before drawing conclusions.
Keep full scans from reconciling partial folder walks. The minified item
allocation test covers 4,000 books and has a 70 MiB cumulative Go budget.

## Fixed Contracts & Quirk Policy

Two contracts are fixed; everything else is idiomatic Go:

1. **SQLite & `/config`/`/metadata` compatibility:** Must open v2.37.2 / v2.38.0 / v2.39.0 / v3.0.0 / v3.0.1
   databases without breaking schema migrations and support bidirectional TS↔Go
   rollback (WAL checkpoints back to `DELETE` on clean shutdown).
2. **Real-client wire protocol:** Routes, JSON shapes/types, status codes, and
   Socket.IO events used by the official web UI (v2.39.0 Vue / v3.0.1 React),
   **Audiobooth**, **Plappa**, and other mobile clients. Check `.oracle-upstream/server`
   and [testmachine/contracts/mobile-client-audit.md](testmachine/contracts/mobile-client-audit.md)
   before preserving an upstream quirk.

Record intentional Go improvements over upstream bugs in
[testmachine/oracle/divergences.json](testmachine/oracle/divergences.json) and
client-visible differences in [docs/CHANGES.md](docs/CHANGES.md).

## Engineering Rules (Beyond What Linters Enforce)

Formatting (`goimports`), error wrapping (`errorlint`), checked type assertions
(`forcetypeassert`), context propagation (`noctx`), resource closing
(`bodyclose`/`rowserrcheck`/`sqlclosecheck`), dead params (`unparam`), and
high-signal security (`gosec`) are enforced by [.golangci.yml](.golangci.yml)
via `make lint`. Follow these semantic invariants that linters cannot check:

- **Typed structs over `map[string]any`:** Decode PATCH bodies into pointer /
  null-recording structs (`ARCHITECTURE.md` "Conventions"); set safe non-zero
  defaults before decoding; validate once at the edge with `http.MaxBytesReader`.
- **Atomic transactions & events:** Use `db.Tx` for every read-modify-write and
  pass the `ctx` it provides. Emit Socket.IO events **after** the transaction
  commits.
- **Package DAG:** Import only packages below yours in `ARCHITECTURE.md`. For
  upward calls, add a func field to `Deps` and wire it in `internal/server`.
- **Secrets & auth:** Every route states its authorization (`auth.Admin` for
  admin-only). Redact secrets (`String()` on secret-holding structs); never leak
  internal DB/SMTP/path errors to non-admin responses.
- **Logging & builds:** Log with `log/slog`. Keep builds `CGO_ENABLED=0` static
  and pure-Go; use Nix (`nix develop`) rather than `mise`.
- **Tests:** Test through package routes on `dbtest.New` / `dbtest.Fixture`,
  comparing JSON by value (`dbtest.EqualJSON`). Add declarative flow steps under
  `testmachine/oracle/flows/` for new client-visible flows.

## Verification & Delegation

- Run `nix develop --command make precommit` before committing (runs `make lint`,
  `go test ./... -count=1`, and Linux/Darwin cross-builds), plus
  `CGO_ENABLED=1 go test -race ./internal/<changed>/...` for concurrency changes.
- Run `make verify` (Twin-Server Differential Oracle) for protocol, DB, or
  rollback changes; see [TESTING.md](TESTING.md).
- Use the cheapest capable model for delegated heavy lifting (at most 3–4
  parallel subagents; ask before launching >10 tasks). Cluster test failures by
  root cause before fixing.
- Never report a check you did not run. End reports with files written, commands
  run with results, and any behaviour differences.
