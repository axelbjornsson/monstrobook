# Upgrading to a New Audiobookshelf Release

How to move Monstrobook's compatibility target from one upstream
Audiobookshelf release to the next. The v2.38.0 → v2.39.0 bump is the worked
example throughout. Read [ARCHITECTURE.md](../ARCHITECTURE.md) and
[TESTING.md](../TESTING.md) first.

In this guide, `OLD` is the current target and `NEW` is the target release.

## 1. Check for a schema change first

The SQLite schema decides how big the upgrade is. Fetch the new upstream
source and list its migrations:

```sh
ls .oracle-upstream/server/migrations/ | sort -V | tail
```

- **No migration newer than the pinned schema** (the usual case): the schema
  is unchanged. Do not touch [internal/db/schema.sql](../internal/db/schema.sql).
  Only the accepted version stamps change (step 3). This was the case for
  v2.38.0 and v2.39.0, because the newest upstream migration is
  `v2.35.0-add-last-refresh-token.js`.
- **A new migration exists:** stop here and plan the schema work on its own.
  Monstrobook does not run upstream migrations. Update `schema.sql`, the
  models in `internal/db`, and the `schemaVersions` list. Then confirm that
  both directions of the TS↔Go rollback still work. That means TypeScript `NEW`
  must open a database Go has written, and older TypeScript releases that you
  stop listing must be documented as no longer supported for rollback.

## 2. Pin the new upstream

Edit [testmachine/oracle/upstream.json](../testmachine/oracle/upstream.json):

```json
{
  "repo": "https://github.com/advplyr/audiobookshelf.git",
  "version": "NEW",
  "commit": "<full SHA of the 'Version bump vNEW' commit>",
  "image": "ghcr.io/advplyr/audiobookshelf:NEW"
}
```

Then fetch it:

```sh
nix develop --command make upstream
git -C .oracle-upstream log -1 --oneline     # should be "Version bump vNEW"
grep '"version"' .oracle-upstream/package.json
```

`fetch-upstream.mjs` keys its cache on the commit, so a stale
`.oracle-upstream` is refetched automatically.

## 3. Bump the version stamps

These are the code changes every bump needs:

| File | Change |
| --- | --- |
| [internal/version/version.go](../internal/version/version.go) | `Server = "NEW"`. This value is reported to clients, stored in `lastScanVersion`, written into backups and sessions, and stamped into `migrationsMeta` on a fresh database. |
| [internal/db/open.go](../internal/db/open.go) | Append `NEW` to `schemaVersions`. Startup refuses any database whose `migrationsMeta` `version`/`maxVersion` is not in this list. Without this change, a database that TypeScript `NEW` has opened (and stamped) will not open in Go. Keep the older entries so people can still upgrade from them. |
| [internal/db/open_test.go](../internal/db/open_test.go) | Add `NEW` to `TestOpenAcceptsReleasesWithThePinnedSchema`. |
| [testmachine/oracle/fixture.go](../testmachine/oracle/fixture.go) | Stamp the fixture's `migrationsMeta` and `server-settings.version` with `NEW`. |
| [testmachine/oracle/openapi.go](../testmachine/oracle/openapi.go) | `Info.Version` and `Description`. |

Go never restamps an existing database. It writes `migrationsMeta` only when
a row is missing, so a user can still go back to TypeScript.

## 4. Bump the web UI and build pins

The official web client is copied from the upstream image. It is not built
from source.

- [Dockerfile](../Dockerfile): `ARG WEBUI_IMAGE=ghcr.io/advplyr/audiobookshelf:NEW`,
  plus the header comment and the `image.description` label.
- [.github/workflows/release.yml](../.github/workflows/release.yml): the
  `docker create` image used for `-tags embedui`, the step name, and the
  release notes text.
- [.github/workflows/docker-go.yml](../.github/workflows/docker-go.yml),
  [.github/workflows/go-backend.yml](../.github/workflows/go-backend.yml),
  [.githooks/pre-push](../.githooks/pre-push): comments and step names.

To find anything missed:

```sh
git grep -n 'OLD' -- ':!.oracle-upstream' ':!docs/CHANGES.md' ':!docs/MEMORY.md'
```

The remaining hits in `CHANGES.md` and `MEMORY.md` are history. Leave them.

## 5. Find what changed upstream

Diff the two upstream tags. Server changes and client calls are what matter:

```sh
git -C .oracle-upstream fetch --tags
git -C .oracle-upstream diff vOLD vNEW --stat -- server client
git -C .oracle-upstream log --oneline vOLD..vNEW
```

Then regenerate the route manifest and rerun the client audit:

```sh
nix develop --command make oracle-routes   # rewrites routes.json and sockets.json
nix develop --command make client-audit    # web client and mobile client calls
```

Sort each upstream change into one of these:

1. **New routes or socket events** (v2.39.0 added
   `POST /api/podcasts/episodes/batch/{get,update,delete,download}`).
   Implement them in the owning package, state their authorization, and add a
   declarative flow under `testmachine/oracle/flows/`.
2. **Changed behaviour on existing routes** (v2.39.0: the upload overwrite
   rules, the login rate limiter, author description sanitizing). Follow
   upstream if a real client depends on it. Check `.oracle-upstream/client`
   and [mobile-client-audit.md](../testmachine/contracts/mobile-client-audit.md)
   before you copy an upstream quirk.
3. **Upstream bugs Go deliberately does not copy.** Record each one in
   [testmachine/oracle/divergences.json](../testmachine/oracle/divergences.json)
   so the oracle expects the difference.
4. **No effect on the wire or the database** (refactors, UI-only work,
   translations). Ignore these.

## 6. Document

- [docs/CHANGES.md](CHANGES.md): add a `## Audiobookshelf vNEW` section that
  lists the client-visible upstream behaviour Go now follows, and the database
  versions that open.
- [README.md](../README.md), [ROADMAP.md](../ROADMAP.md),
  [AGENTS.md](../AGENTS.md), [ARCHITECTURE.md](../ARCHITECTURE.md),
  [TESTING.md](../TESTING.md): the target version and the list of supported
  `/config` versions.
- `docs/openapi.json`: regenerate it with `make openapi`.

## 7. Verify

```sh
nix develop --command make precommit          # lint, go test ./..., cross-builds
nix develop --command make oracle-unit        # differ unit tests
nix develop --command make verify             # live TS NEW vs Go, including rollback
```

`make verify` is required for a version bump. It boots TypeScript `NEW` next
to Go on the same fixture, diffs HTTP, all SQLite tables, Socket.IO and the
filesystem, and checks rollback in both directions. Group any failures by root
cause before fixing them. Most fall into the buckets from step 5.

Optionally run `make web-e2e` to drive the real `NEW` web UI against both
servers.

## 8. Release

Commit on `master`. The master build publishes `:dev`, and only a `v*` tag
through `release.yml` publishes `:latest` and binaries with the `NEW` web UI
embedded.

## Operators: upgrading an existing install

If the schema did not change (step 1):

- Point an existing Audiobookshelf `OLD` or `NEW` install's `/config` and
  `/metadata` at Monstrobook. No migration step is needed.
- To go back, stop Monstrobook cleanly first. It checkpoints the WAL and
  returns the journal to `DELETE` mode on shutdown. Then start the upstream
  TypeScript server on the same volumes.
- A database stamped by a release that is not in `schemaVersions` is refused
  at startup with a schema error rather than opened. Upgrade Monstrobook, or
  open the database with a matching TypeScript release.
