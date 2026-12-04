# bridge

The guest side of the [ingress](../README.md)'s TCP-over-WebSocket routes, in a package that imports only `coder/websocket` so the [guest agent](../../agent/README.md) can mount it. Why it works this way is in [ADR 0005](../../docs/decisions/0005-ingress.md).

`Handler(target, token)` serves one bridge to its one fixed TCP target, on its own listener or mounted at a path, and a provider routes to it as `ws://` or `wss://`. It answers only the root of its mount with no query (else 404): `/`, or the empty path that `http.StripPrefix` leaves when it is mounted at a route's `/tcp/<port>`. It checks `TokenHeader` (`X-Sbx-Bridge-Token`) in constant time when it has a token (else 403), dials its target (else 502) and only then accepts the WebSocket upgrade; it has no other handler, and no header chooses the target. A provider whose own ingress authenticates and strips its credentials, as AWS's MicroVM ingress does, starts the bridge with an empty token and puts its own headers in the route's `Header`.

`NetConn(ctx, ws)` carries a byte stream over a WebSocket as binary messages, with an empty message marking the sender's end of stream, so the stream can half-close; a peer that uses `coder/websocket`'s `NetConn` skips that message and still works. `Splice(a, b)` copies both ways between two streams, half-closes each side's write end when the other direction reaches end of stream, and closes both once both directions end; a failed copy, or a side that cannot half-close, closes both at once. The ingress and `sbx forward` use both, so this package holds the bridge's wire format for both ends.

| File | What it does |
| :--- | :--- |
| `bridge.go` | `Handler`, `TokenHeader`, `NetConn` and `Splice`. |
| `bridge_test.go` | The bridge carries bytes to its target, also when mounted under `http.StripPrefix`, ignores headers that name another one, and refuses another path, a query on the root, a wrong token and an unreachable target. |
