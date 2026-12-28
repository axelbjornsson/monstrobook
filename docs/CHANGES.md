# Behaviour changes in the rewrite

For an operator upgrading from the pre-rewrite Go build (baseline commit
`7051b3e5`). The database contract and the client protocol did not change:
the same database opens in both directions, and the routes, JSON fields and
Socket.IO events that real clients use are the same. This file lists the
deliberate differences within that, one line each, as recorded during the
rewrite (`git log 7051b3e5..HEAD`).

## HTTP edge

- A request body with a wrong JSON type is a 400.
- Error bodies are plain text. A 5xx body is a fixed text; the cause is only
  logged.
- Panics and unknown paths answer plain text.
- The request pipeline is one middleware chain: recover, security headers,
  CORS, base path, clean path, `validateJSONBody` (validates non-empty JSON
  bodies up to 10 MiB before auth and routing).
- CORS is ported from upstream, so mobile cover and ebook loads work, and sets
  `Vary: Origin` when reflecting an allowed `Origin`.
- The web client fallback serves `index.html` for any extension-less GET.
- Recent podcast episodes clamp `limit` and `page` to 2147483647 so their
  product cannot overflow into a negative SQL OFFSET.
- A series filter with `collapseseries=1` only lists books of the requested
  library.
- The podcast episode search truncates `title` to 1000 characters.

## Auth

- The admin check also requires an active user.
- A stored permission flag that is not a boolean grants nothing.
- Listing libraries (`GET /api/libraries`) requires `accessAllLibraries` when
  `librariesAccessible` is empty (matching upstream v2.38.0).
- OIDC claims are read strictly.
- The OIDC user step is one transaction.

## Items

- Item views emit every key of the typed audio, library and ebook file
  documents; a stored file that lacked a key now shows it with its zero value.
- A JSON column that does not decode into its Go type reads as empty and is
  logged. It is written back unchanged until code assigns a new value.
- JSON `null` clears a metadata text field (the web client sends `null` for an
  emptied field).
- A batch update with a bad entry applies nothing.
- A file delete changes the database before the disk.
- Cover uploads are capped at 64 MiB; uploads and backup uploads at 20 GiB;
  cover and author image downloads at 10 MiB.
- Resizing a cover or author image whose dimensions exceed 100 megapixels
  returns 500 instead of decoding it.
- Raw covers are served only from library folders and the item metadata folder.
- Public share downloads are served only from inside the library's folders, and
  a shared folder streams a stored zip of its regular files (symlinks and
  special files skipped), like item downloads.
- Remote cover and author images are rejected when the `Content-Type` is SVG,
  including `image/svg+xml; charset=utf-8` and other casings.
- Custom metadata providers go through the SSRF guard.
- `EXP_PROXY_SUPPORT=1` honours `HTTP_PROXY`/`HTTPS_PROXY` via `http.ProxyFromEnvironment` on outbound requests, and `SSRF_REQUEST_FILTER_WHITELIST` matches hostnames case-insensitively.
- One deletion implementation (in `item`) serves item, library, library-issues
  and folder removal.

## Library and browse

- Filter menus are computed on demand and invalidated after writes (the old
  build kept patched in-memory copies).
- `GET /api/libraries/:id/series` without `limit` (or with `limit=0`) returns
  every series, like the items list. Upstream passes the 0 through as SQL
  `LIMIT 0` and answers `results: []` with a non-zero `total`. Every audited
  client sends a positive `limit`.

## Playback

- `GET /api/sessions` clamps `itemsPerPage` at `1000`.
- Local-sync timestamps are numbers or numeric strings; other types read as 0.
- Local-sync replays whose `updatedAt` is strictly older than an existing stored
  session row with the same `id` are ignored (`progressSynced: false`) without
  overwriting the stored session or progress, and initial `mediaProgress`
  creation honors a provided `lastUpdate` timestamp so older offline sessions on
  an unstarted item do not stamp `now` and block newer offline sessions.
- HLS playback sends owner-user stream lifecycle events, incremental segment
  progress, and owner-user `stream_reset` events on nonzero seeks.
- Failed transcodes remove output and detach HLS instead of remaining silently
  available. Missing input files fail asynchronously after the play response.
- Eligible copy failures retry AAC once; close and shutdown reap the process and
  emit one close event. Existing segments remain available across seeks.
- Stream errors retain the upstream `id`/`error` fields but use fixed safe text.
  Exited processes are reaped promptly, without upstream's ten-second retry wait;
  retry uses numeric exit code 1 rather than a JavaScript error-string prefix.
- Cancellation and post-exit output-pipe draining are bounded to one second,
  including wrappers whose descendants retain stdout/stderr. Healthy uncancelled
  commands have no new runtime deadline.

## Sessions

- Listening-session JSON (`/api/me/listening-sessions`, listening stats, item
  sessions) carries every key of the typed session: `audioTracks` is `[]`,
  `stream`, `lastSave`, `shareSessionId`, `mediaItemShareId` and
  `coverAspectRatio` are `null`/`0` where upstream omits them, and the admin
  lists add `user` (`id`, `username`). No client reads these keys as absent.

## Podcasts

- Episode `publishedAt` is always written in the DATETIME format.
- Feeds compressed as raw deflate are not decoded.
- Outbound HTTP requests (`httpx.NewSafeClient`) follow up to 10 redirects (up from upstream `axios`'s default of 5) so podcast episode URLs with 6+ tracking/CDN hops download.

## Scanner

- Full scans stop before updating items if a configured root is missing,
  is not a directory or fails traversal. Watcher updates check that the root
  exists before marking disappeared files missing. A readable empty mount
  point still looks like a folder whose contents were removed.
- The watcher follows a moved file like a full scan.
- A bad library cron expression is logged and skipped; it no longer fails
  server start.
- `ScannerFindCovers` and `ScannerCoverProvider` are persisted in settings,
  but are not currently wired for automatic remote cover fetching during scans.

## Shares and feeds

- A created share always carries `isDownloadable` (upstream omits it when the
  request did not set it).
- The `share_session_id` cookie sets `Secure` when served over HTTPS or behind
  `X-Forwarded-Proto: https`.
- Feed XML is written by `encoding/xml`: empty elements are an open and close
  tag pair (`<atom:link ...></atom:link>`) and a newline follows the XML
  declaration. Same elements, attributes and values.
- Otherwise the two fixes under Bugs fixed.

## Admin, settings, backup

- A settings PATCH value of the wrong type is a 400.
- An invalid backup cron expression no longer stops the server.
- An upload whose title sanitizes to nothing (for example `..`) is a 400; an
  author or series that does is skipped, so files no longer land in the folder root.
- Uploading a backup whose filename collides with another backup assigns a
  numbered filename instead of overwriting it.

## Notifications

- `MaxNotificationQueue` and `NotificationDelay` are persisted in notification
  settings, but notifications are delivered synchronously without queueing or
  artificial delay.
- Notification rules scoped to a `libraryId` fire only for events from that
  library (including podcast RSS feed failure/disabled events).

## Realtime

- Events are filtered on the typed principal and the typed views only.
- `notifications_updated` (matching upstream v2.38.0), `metadata_embed_queue_update`,
  `episode_download_queue_cleared`, `rss_feed_open`, and `rss_feed_closed` are
  emitted to admins only.
- `author_updated`, `author_removed`, `authors_num_books_updated`,
  `series_updated`, `series_removed`, `item_removed`, and `episode_download_*`
  are scoped to users with library access; `episode_added` is scoped by item
  access (`CanAccessItem`).
- Online-user events carry a small struct: no token, no permissions.
- A revoked socket receives nothing.
- Playlist announcements after a deletion go through one function that `list`
  implements.

## Bugs fixed

- Series filters "finished" and "not-started" were inverted.
- Sorting by track count did not work.
- The scanner dropped the series when `metadata.json` held the string form of
  `series`; it now reads it.
- Quick match did not update `titleIgnorePrefix`; it does.
- Series routes did not check library access; they do.
- Podcast libraries now report their real issue count in the filter menus.
- An unknown feed item answered an empty 200; it is now a 404.
- A book episode `pubDate` was in local time but labelled GMT; it is now GMT.
- Creating a podcast ignored the "auto download episodes" checkbox: tags,
  `autoDownloadEpisodes` and `autoDownloadSchedule` were read at the top level
  of the body, but the web client sends them inside `media`, where upstream
  reads them. They are now read from `media`; the top-level keys are ignored.
- Saving personal e-reader devices only replaces devices that are limited to
  the caller (`specificUsers` with just that user); it no longer deletes shared
  devices that list a single user.
- A non-root admin can no longer delete an API key owned by root (403; now matched upstream in v3.0.0).
- Usernames are unique case-insensitively, as login already matched them.

## Audiobookshelf v2.39.0

Upstream v2.39.0 behaviour that Go now follows (client-visible):

- Only failed local logins count towards the limit; refresh and OpenID routes
  are not limited. Failed `PATCH /api/me/password` requests are limited per
  user. Deliberate difference: upstream moved failed logins into one
  server-wide bucket, so anyone can lock out every local login. Go keeps the
  limit per client IP.
- `POST /api/upload` refuses to replace an existing file (409
  `UPLOAD_PATH_EXISTS`) unless the form sets `overwrite` and the user may update
  and delete; adding files to an existing folder needs the update permission.
  Coded failures answer JSON `{code, error}`; a failed upload removes what it
  wrote. `pathexists` uses the same nested-item rule.
- `POST /api/podcasts/episodes/batch/{get,update,delete,download}` are new.
  Batch delete, like single episode delete, recalculates the item's
  `libraryFiles` and `size` in one transaction before `playlist_updated` and
  `item_updated`, so both carry the new `numFiles` and `size` (upstream sends
  stale values).
- Episode PATCH accepts a chapter starting at 0 and an enclosure length sent as
  a numeric string.
- Author descriptions are sanitized when stored and when returned; plain-text
  stripping also removes entity-encoded tags.
- `POST /api/me/ereader-devices` needs the `createEreader` permission.
- Item cover and author image ids must be UUIDs (400); an RSS slug with a NUL
  byte is a 400.
- Batch playlist adds refuse items of another library.

- An admin may sync another user's local session (`/api/session/local`,
  `local-all`); the session keeps its owner and the progress is the admin's.
  Other users get 403 `Unauthorized`. A hard episode delete removes the audio
  file at its stored path.

Databases stamped v2.37.2, v2.38.0 or v2.39.0 all open (same schema); this is
the rollback contract, not a protocol difference.

## Audiobookshelf v3.0.0

Upstream v3.0.0 behaviour that Go now follows (client-visible):

- Legacy user API tokens (`users.token`) are removed; authentication uses JWTs
  and API keys (`apiKeys`).
- `GET /api/items/:id/cover?raw=1` enforces supported image file extensions.
- `GET /api/tasks` filters returned tasks by user access and restricts
  `queuedTaskData` to admins.
- Socket.IO events are scoped to authorized users.
- `POST /api/session/local` and `POST /api/session/local-all` return 403
  (`statusCode`) on library access denial.
- RSS feed `siteURL` links use `/library/:libraryId/item/:id` and
  `/library/:libraryId/collection/:id`.
- `DELETE /api/api-keys/:id` root ownership check now matches upstream.

The default Docker image and `-tags embedui` release binaries retain the
lightweight static v2.39.0 Vue web client (with automatic redirects from v3 RSS
`/library/:lib/item/:id` and `/library/:lib/collection/:id` paths to Vue
routes), while `Dockerfile.v3` pairs with the v3.0.0 Next.js React UI.

Databases stamped `2.37.2`, `2.38.0`, `2.39.0`, or `3.0.0` all open unchanged
with no schema migration.

## Audiobookshelf v3.0.1

Upstream v3.0.1 behaviour that Go now follows (client-visible):

- `POST /api/items/batch/scan` and `POST /api/items/batch/quickmatch` enforce
  per-item library, explicit-content, and tag access checks (403) matching the
  other batch item routes.
- `Dockerfile.v3` pairs with `ghcr.io/advplyr/audiobookshelf:3.0.1` (React
  client `v1.1.0`, prebuilt with default `/audiobookshelf` base path).

Databases stamped `2.37.2`, `2.38.0`, `2.39.0`, `3.0.0`, or `3.0.1` all open
unchanged with no schema migration.

## Removed emulation

- No fake session cookie and no other Express behaviour emulation in the auth
  flows.
- No Express error pages and no route aliases (the `//` forms).
