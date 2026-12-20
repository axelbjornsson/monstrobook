# Realtime adapter

`Hub` implements a minimal Socket.IO v4 / Engine.IO v4 server (`eio.go`,
`polling.go`, `sio.go`; WebSocket and HTTP long-polling with WebSocket upgrade,
default namespace only, built on `golang.org/x/net/websocket`) and reproduces
the pinned `server/SocketAuthority.js` connection boundary. A connection is
registered and its event handlers attached before the CONNECT acknowledgement is
sent, so an event sent right after the acknowledgement always finds its handler.
Direct WebSocket clients (such as mobile apps configured with
`transports: ['websocket']`) upgrade immediately; default Socket.IO v4 clients
(such as the v3.0.0 React web UI) handshake over HTTP long-polling and upgrade
to WebSocket via Engine.IO `2probe`/`3probe`/`5`. It serves `/socket.io` and,
when `config.Config.RouterBasePath` is set, the additional prefixed path.
Clients authenticate after connection by sending the existing access token in
the `auth` event. `New` delegates token validation and active-user lookup to
the supplied HTTP authentication callback.

`Hub.Emit` uses an exact recipient selector: a user ID, `@admins` (admin/root),
or `*` (all authenticated clients). Broadcast item payloads are filtered by
library, tag, and explicit-content permissions when the payload contains those
fields. Arrays of item-shaped payloads are reduced per recipient. Events with
no identifying metadata remain global.

`Backend.Actions` (`Actions` embedded in `Backend`) lets scanning, metadata, and
log management own their domain work without giving the transport package
permission to invent those services. The `Backend.Actions` methods handle
`cancel_scan`, `set_log_listener`, `remove_log_listener`, `search_covers`, and
`cancel_cover_search`, while the transport checks authentication, admin rights
(for `cancel_scan`, `set_log_listener`, and `message_all_users`), and typed
payload shapes (`TestClientActionsAreTypedAndChecked`). Cover search
cancellation and streaming results are tested in `internal/metadata`
(`TestCoverSearchSocket`, `TestCancelCoverSearch`).

On successful auth the adapter updates `users.lastSeen` and `users.updatedAt`
using Sequelize-compatible SQLite date text before emitting `init`. The
integration test uses `auth.Service.Authenticate`, then reopens the file
through the database store to verify those timestamps remain readable.
The runtime supplies each user's open playback session to the online-user
payload through `Backend.Session`. That field is `null` when the user has no
open session.

The Node integration test skips when `socket.io-client` is absent. To exercise
WebSocket connect, auth, acknowledgements, recipient permissions, and
the prefixed mount, install Socket.IO client 4.x and set `NODE_PATH`:

```sh
npm install --prefix /tmp/realtime-node-probe --no-audit --no-fund socket.io-client@4.8.1
NODE_PATH=/tmp/realtime-node-probe/node_modules CGO_ENABLED=0 go test -v ./internal/realtime
```

Current enforcement and test coverage (post-2026-11-04 audit): `eio.go` sets
`ws.MaxPayloadBytes = maxPayload` (`1000000` bytes) and advertises
`maxPayload: 1000000` in the Engine.IO OPEN packet, enforced by
`TestMaxPayloadBytesEnforced` and `TestOversizedFrameClosesConnection`. Auth
failures (`auth_failed`), re-authentication, admin-demotion log-listener
removal, and user revocation/auth resets are tested in `TestSocketAuthentication`,
`TestReauthAsNonAdminRemovesLogListener`, `TestDemotedAdminLosesLogListener`,
and `TestRevokedClientAndResetAuthEnforced`. `TestSocketIO4WebsocketAuthAndPrefixedPath`
still skips locally when `socket.io-client` is absent from `NODE_PATH`.
