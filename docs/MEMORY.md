# Resident memory investigation

Status on 2026-12-13 is incomplete. The external 676 MiB RSS report has yet to
be reproduced. Native AMD64 Linux, realistic media scanning, concurrent real
clients, and a 24-hour soak remain required before choosing a memory policy.

## Build identification

The checkout is `5c88984c47747bff28b9ecc72fed1b6f3fbe03ff`, tagged `v1.0.0`.
`gh release list --repo ppoloskov/monstrobook --limit 5` reported v1.0.0 as
latest, published December 8. Release binaries inject their version through
linker flags. The Dockerfile injects only `main.buildCommit` and leaves
`internal/version.Monstrobook` at its source default `0.1.0`. Consequently the
reported version alone cannot identify the image. Capture the startup build
SHA, `--version`, image digest, and `go version -m` for a reproduction.

## External report from December 9

The isolated run's startup log identifies the commit above. The original
high-RSS image digest and startup SHA are unknown. The reporter described
roughly 4,000 M4B books, no podcasts, Linux AMD64, four CPUs, a 3.318 GiB
Docker limit and a reverse proxy at `/audiobookshelf`.

| Run | Docker usage | Process RSS | Activity |
| --- | ---: | ---: | --- |
| Upstream v2.38.0 | 120.1 → 155.3 MiB | reported 198 MiB | Login and browsing |
| Go defaults | 117.6 → 663.6 MiB | reported 676 MiB | Background clients before web login, 3–5 minutes |
| Isolated copy with GOMEMLIMIT=256MiB and gctrace | 184.5 MiB | 152.6 MiB | Login, browsing and scan request |

Only the isolated run has detailed dumps. Linux reported 156224 KiB RSS,
139504 KiB anonymous (136.2 MiB), 186908 KiB peak RSS and zero process swap.
The selected GC lines show 2–3 MiB live after login. The scan start and finish
were approximately 2 ms apart with zero additions, updates or missing items.
Verify the selected library and mounted media before treating this as a
4,000-book scan. The original background traffic may also have differed.

The Docker build uses CGO_ENABLED=0. On Linux AMD64 the pinned SQLite driver
calls modernc libc's Xmalloc, which uses modernc.org/memory and private
anonymous mmap. Those pages can sit outside Go heap profiles. The dumps
cannot attribute them to SQLite or establish an effect from the soft limit.

First repeat **without** GOMEMLIMIT on the same isolated fixture. Keep tracing
identical, start with clients disconnected, then replay the original background
sync before web login. Repeat from a fresh copy with only the limit changed.
Compare time-aligned RSS, anonymous memory and Go runtime total minus released
heap bytes at each phase. If anonymous growth exceeds runtime growth, measure
per-connection `sqlite.DBStatusCacheUsed` on the writer and active readers
before attributing the gap to page caches. Avoid opening extra readers to sample.

## December 13 fixes and measurements

Local Go benchmarks on Darwin ARM64 (M1 Pro) used the same 4,000-book fixture
described below. Baseline includes the earlier query chunk preallocation.
The final loader counts chapters and files as the driver delivers each row,
then keeps only the counts. Queries fill the available result slice directly.

| Minified load | Before, bytes/op | After, bytes/op | Before, ms/op | After, ms/op |
| --- | ---: | ---: | ---: | ---: |
| 50 books | 1,104,817 | 784,832 | 1.71 | 1.51 |
| 4,000 books | 94,698,024 | 62,159,847 | 127.04 | 115.58 |

Baseline used five iterations and final used ten. The timing samples are
indicative only. Counting via guarded SQLite JSON functions used 40.3 MB/op
with the same slice reuse but took 188–191 ms/op across two 20-iteration
runs. We kept the Go counter for its lower measured latency.

The HTTP responder now uses the encoder's bytes during the write. With a
1.5 MiB JSON string and a recorder discarding the body, 20-iteration GET,
HEAD and 304 benchmarks went from 1.66–1.74 MB/op to 1.4–81 kB/op depending
on encoder buffer reuse. ETags still require encoding the whole value.
Overlapping cold filter requests now share one rebuild per library, reducing
two simultaneous misses from six database reads to three in the test.

A temporary Go test overlay also ran the browse handler through its mux with
an authenticated root principal, the same 4,000 synthetic books in a single
library, and `GET /api/libraries/bench/items?minified=1`. After the first
response, three GETs and three matching conditional requests alternated with
the recorder body discarded. Each request allocated about 101.0 MB before
and 65.5 MB after (35% less). Both versions returned the same weak ETag,
4,000 chapter counts of 100 on the first GET, and 304 on each match.
This also shows that a 304 still incurs almost all the work of a 200.

Unlimited listing requests still return the full library. These component
tests measure cumulative Go allocations. They do not measure process RSS,
prove the cause of the external report or justify changing GC or cache limits.

## December 9 measurements

The synthetic fixture contains 4,000 book records, one M4B metadata record and
100 chapters per book, without podcasts. It exercises `item.Load`, without
media files, server startup, scanning, Socket.IO, or JSON response encoding.
`dbtest.New` uses the writer connection without production `Tune` and its read
pool. These measurements therefore characterize a component of the workload.

Native ARM64 Linux ran through Apple container 1.6.1 on an M1 Pro with 4 CPUs
and 3398 MiB VM memory. This runtime's VM allocation differs from a Docker
cgroup memory limit. The toolchain was Go 1.27.4. Each case ran 20 iterations
with `GODEBUG=scavtrace=1,gctrace=1`. The Go benchmark harness itself forces GC
between cases and for its final memory profile. Those collections must be
excluded when interpreting production scavenging behavior.

| Case | Original bytes/op | Updated bytes/op | Original ms/op | Updated ms/op |
| --- | ---: | ---: | ---: | ---: |
| 50 minified items | 1,168,269 | 1,102,629 | 3.29 | 3.74 |
| 4,000 minified items | 98,375,901 | 94,683,744 | 170.34 | 199.72 |
| 4,000 expanded items | 149,165,376 | 145,817,770 | 441.37 | 616.03 |

The update reserves each query chunk's known ID count before sqlx appends
rows. It saves roughly 3.7 MB per full minified load. Single-run timings on a
shared host vary and establish no latency improvement or regression verdict.
Controlled repetition and end-to-end latency remain pending.

| Updated configuration | Page ms/op | Minified sync ms/op | Expanded ms/op |
| --- | ---: | ---: | ---: |
| Go defaults | 3.74 | 199.72 | 616.03 |
| GOMEMLIMIT=256MiB | 3.81 | 251.34 | 385.73 |
| GOGC=50 | 9.18 | 441.24 | 1173.34 |

Allocations remain approximately equal across these configurations. These
short sequential runs are insufficient to select a production GC setting.
GOGC=50 increased collection frequency and showed higher elapsed times.

The initial cumulative allocation profile on macOS ARM64 attributed 27% to
`reflect.growslice` and 20% to SQLite `columnText`, with substantial chapter
decoding and time parsing allocations. It includes fixture setup and both
minified and expanded cases. The original Linux final retained-object profile
sampled about 1 MiB after cleanup and harness GC. This demonstrates that the
fixture does not retain its full allocated volume after teardown. It cannot
establish production RSS, fragmentation, or SQLite's retained mappings.

## Allocation and retention candidates

A six-second fresh-install ARM64 Linux server smoke test verified the complete
diagnostic lifecycle, including eight profiles. Sampled RSS was 7,240 KiB at
startup, 18,128 KiB at ready, and roughly 15,800 KiB during idle. Ready cgroup
memory was 24,227,840 bytes, with 5,324 KiB anonymous memory in smaps. These
empty-install numbers validate instrumentation and provide no large-library
acceptance evidence.

- `internal/db/open.go` previously configured a 64 MiB writer page cache and
  `internal/db/tune.go` permitted four reader connections with 32 MiB each
  (192 MiB aggregate ceiling) plus `temp_store(MEMORY)` and `SetMaxIdleConns(4)`.
  On a local 4,000-book (56.8 MiB) synthetic SQLite reproduction (Darwin ARM64,
  no `GOMEMLIMIT`), non-Go SQLite `Xmalloc` memory accounted for ~181 MiB after
  web browsing (200.2 MiB RSS) and ~381 MiB after 4× concurrent full minified
  syncs (533.6 MiB RSS). Lowering `cache_size` to 4 MiB (writer) / 2 MiB
  (readers), removing `temp_store(MEMORY)`, setting `SetMaxIdleConns(1)` with a
  2-minute idle timeout, and casting `DATETIME` columns to `TEXT` in minified
  item/book loads (avoiding `modernc.org/sqlite`'s `time.ParseError` churn) cut
  browsing RSS to 85.2 MiB (~67 MiB non-Go), 4× sync RSS to 269.8 MiB (~77 MiB
  non-Go, 0.36s vs 0.40s), and `BenchmarkLibraryMemory/sync` from 62.2 MB/op to
  41.7 MB/op (96.8 ms/op). Native AMD64 Linux and 24-hour soak verification
  remain open.
- `internal/browse/collapse.go` materializes series memberships before paging.
- `internal/filterdata/filterdata.go` materializes metadata rows on cache misses
  and clones cached documents. Concurrent cold requests need profiling.
- `internal/scan/walk.go` and `scan.go` retain candidate and stored-item lists
  over a scan. Measure actual filesystem and ffprobe workloads.
- Realtime login sync is primarily per-user data. Item broadcasts allocate
  filtered slices per recipient. Scan event batches flush every ten items.

Runtime retention, fragmentation, SQLite caches, and allocation churn may
contribute together. The external low post-GC live heap alone cannot determine
their individual contributions.

## Diagnostics and reproduction

Set `MONSTROBOOK_MEMORY_DIAGNOSTICS` to a dedicated writable directory to enable
one-second NDJSON samples and lifecycle heap/allocs profiles. The directory
and files use 0700/0600 permissions. Existing directory permissions are set to
0700, so choose a dedicated directory. Profiles may contain private application
data. Sampling adds allocation, IO and profiling overhead, and the output file
grows throughout the run. Reserve disk space for a soak run.

Samples include Go memory classes, GC counters, allocation counters, GC CPU
time, goroutines, Linux `/proc/self/status`, `/proc/self/smaps_rollup`, and
available cgroup memory statistics. Unsupported OS counters are omitted.
Compute allocation bytes/second and GC CPU seconds/second from consecutive
counter differences. Anonymous memory and cgroup file cache require separate
interpretation from the Go heap. Profiling snapshots use natural runtime heap
accounting and can lag reclamation until a GC cycle completes.

Enable `GODEBUG=scavtrace=1,gctrace=1` separately and preserve stderr. Capture
default, `GOMEMLIMIT=256MiB`, `GOGC=50`, and combined configurations against the
same cloned config and read-only media. Keep the original install protected.
Record startup, DB initialization, ready, idle, browsing, initial client sync,
scan, concurrent clients, recovery idle, and shutdown timestamps. Shutdown
captures workload profiles before closing the manager and final profiles
after closing it.

```sh
nix develop --command go test ./internal/item -run TestLibraryMemoryBudget -count=1
nix develop --command go test ./internal/item -run '^$' -bench BenchmarkLibraryMemory -benchmem -memprofile=/tmp/items.pprof
nix develop --command go tool pprof -sample_index=alloc_space /tmp/items.pprof
nix develop --command go tool pprof -sample_index=inuse_space /tmp/items.pprof
```

The automated test budgets minified-load cumulative Go allocation at 2 MiB for
a page and 70 MiB for all 4,000 books. It does not impose an RSS bound.

## Remaining acceptance

Obtain a representative cloned config/media fixture and native AMD64 Linux
access. Run production startup and the full client/scanning workload on both
architectures under Docker's 4 CPU / 3.318 GiB limit. Compare memory classes,
anonymous mappings, cgroup anon/file memory, retained profiles, CPU profiles,
API latency and scanning throughput. Produce startup, peak, sustained and
post-workload memory results. Then choose and test a default policy with
explicit overrides. Existing `GOMEMLIMIT` and `GOGC` remain available.

Complete a 24-hour soak and evaluate memory slope over repeated identical
workload/idle cycles. The diagnostic and allocation work completed here leaves
those acceptance criteria open.

## December 9 verification results

Final Nix `make precommit` passed lint, all package tests and Linux AMD64,
Linux ARM64 and Darwin ARM64 cross-builds. The diagnostics race test and three
repetitions of the allocation-budget test passed. `make verify` against the
freshly fetched pinned v2.38.0 tree passed with zero unexpected findings. The
first oracle run caught in-flight compile errors, and the next used a stale
v2.37.2 cache. Both were resolved before the final pass.
