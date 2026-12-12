# Handover

## Docker tags, December 13

Master builds now publish `:dev` and the commit tag. The experimental UI
workflow has automatic latest tagging disabled. Before this change `:latest`
and `:1.0.0` had different image indexes at the same Git commit. The release
workflow's manual `restore_latest` option on master copies the current stable
GitHub release image index without rebuilding it. Verify the full registry
digests, since commit labels alone missed the difference.

## December 13 follow-up

Full scans now stop before reconciling a partial walk, and watcher removals
check the root. An offline volume leaving a readable empty directory still
looks like genuine deletion. The filter cache shares rebuilds per library,
item loading counts JSON arrays during SQL scanning and the HTTP responder
uses the encoder's output directly. Keep the ETag and HEAD behavior intact.
The [benchmarks](docs/MEMORY.md#december-13-fixes-and-measurements) include
a synthetic browse route comparison. Production RSS remains unexplained.

Guarded SQLite JSON counting reduced allocations further but slowed the
4,000-book load. Adding scalar validation to the Go counter initially
reintroduced a byte slice copy and failed the 70 MiB budget in normal and
race tests. Counting directly on strings or byte slices fixed both.
Nix `make precommit` and race tests for filterdata, scan, httpx and item
passed. Final `make verify` passed with zero unexpected findings against
v2.38.0. Use `/nix/var/nix/profiles/default/bin/nix` if absent from PATH.
The refreshed upstream checkout for this session is
`/tmp/monstro-surgical-v2380` at `1430c9fc`. The temporary benchmark
overlays and logs are in `/tmp/monstro-surgical-bench`.

The [external report](docs/MEMORY.md#external-report-from-december-9) identifies
the isolated build as `5c88984c`. Only that run has detailed counters. First
replay background client traffic with default GC settings and verify media
visibility. The isolated scan lasted about 2 ms. Linux modernc allocations
can bypass the Go heap even in the static build.

## Resident memory investigation, December 9, 2026

Work is on master at base `5c88984c47747bff28b9ecc72fed1b6f3fbe03ff`.
See [docs/MEMORY.md](docs/MEMORY.md) for measured results, reproduction commands,
configuration trade-offs and remaining acceptance. The external RSS problem
has yet to be reproduced. Preserve unrelated untracked `logo.txt`, `pla.txt`,
`pla2.txt` and `test_report.txt`.

Added opt-in command diagnostics, a 4,000-book allocation benchmark and budget
test, and preallocation of per-chunk query results. Runtime memory policy is
pending production profiling. Existing GOMEMLIMIT/GOGC overrides are available.
The local runtime is Apple's `container`, version 1.6.1. Native ARM64 Linux is
available, while AMD64 execution on this host is emulated. The user has yet to
provide a representative config/media fixture or native AMD64 host.

Docker builds can report `0.1.0` even at release `v1.0.0`, because the Dockerfile
omits the release-version linker override. Use the build SHA and image digest
to identify the external reproduction. The tuned database has one writer and
up to four readers with an aggregate configured 192 MiB page cache capacity.
The architecture document's older single-connection description is stale.

Initial Go cache access failed under sandbox permissions. Approved Nix shell
commands subsequently ran. Nix requires `--extra-experimental-features
'nix-command flakes'` in this environment. A plain installed `go tool pprof`
was unavailable, while the Nix toolchain supplied it.

The first differential run raced diagnostic edits and failed at compilation.
Those errors were corrected. Verification results are recorded in the task
ledger. Logs and binary profiles from this session are temporary under
`/tmp/monstro-*`, with numerical findings preserved in docs/MEMORY.md.

The cached `.oracle-upstream` is v2.37.2 despite the current pin being v2.38.0.
Use `ORACLE_UPSTREAM_DIR=/tmp/monstro-memory-upstream` for the refreshed pinned
tree, or refresh the default cache before relying on oracle results.

Next obtain the representative fixture and native AMD64 host. Capture the full
production workloads using the new diagnostics, establish allocation versus
resident-map contributions, and then implement the measured default policy.
The synthetic benchmark cleans up its DB before final pprof and uses harness
GC, so its tiny retained profile cannot be used as production leak evidence.
