# 0005 — One ingress process fronts HTTPS with a wildcard and passes extra TLS ports through by SNI

## Context

Every sandbox gets a public HTTPS name, `<port>-<id>.<domain>`, that a browser opens with no setup, and its extra raw TLS ports pass through untouched so a device can do its own mutual TLS. Some providers give a sandbox no public ports or no raw TCP (Vercel), or a random one (Modal); AWS's MicroVM ingress reaches a guest port only over an authenticated WebSocket. Theia's reference is a raw TLS listener that reads the ClientHello, asks a resolver for the route and forwards the original bytes over a WebSocket to a guest bridge bound to one target. The ingress has to be one small process that starts and stops with sandbox demand, and the certificate defaults to a publicly trusted ACME wildcard, with a private CA as the option.

## Decision

[`ingress`](../../ingress/README.md) is one `Run` over an HTTPS front on 443 and one SNI router per extra public port, both routing through the provider's `Resolve(ctx, host, port)`.

- **The front terminates TLS with the wildcard and splices bytes.** After the handshake it resolves the TLS server name with port 443 and splices the decrypted stream to the route, so HTTP keep-alive, WebSocket upgrades and streamed responses pass with no proxy logic. It offers no ALPN, so a browser speaks HTTP/1.1 and keeps one connection per name: the server name it resolved is the only route that connection reaches.
- **The SNI router never terminates TLS.** It parses the ClientHello with `crypto/tls`, through a `GetConfigForClient` hook over a connection that records what it reads and drops what the parser would write, so no certificate or key is loaded; it then writes the recorded bytes to the route and splices the rest. A route lookup gets the listener's public port, so one process serves 8443 and 8883 for every sandbox.
- **A route is a bridge or a direct dial.** `ws://` and `wss://` endpoints are opened with `github.com/coder/websocket` and the route's headers, and carried as binary messages through `bridge.NetConn`; `tcp://` dials the address. The provider decides which, from its capabilities.
- **A half-close passes through.** `bridge.Splice` joins every stream, at the front, the router, the bridge and `sbx forward`: when one direction reaches end of stream it half-closes the other side's write end and keeps copying the other way, and closes both once both directions end, so a client that sends its request, closes its write side and waits gets the whole response. A TCP or TLS connection half-closes with `CloseWrite`. Both ends of a bridge offer the WebSocket subprotocol `sbx-half-close`, and under it the stream marks its end with an empty binary message. With an older bridge or ingress that does not offer it, the stream is `coder/websocket`'s `NetConn`, which cannot half-close, and `Splice` half-closes only when both sides can, so that connection closes both directions at the first end of stream in either direction, as before. A copy that fails or a WebSocket its peer closes closes both at once, and a stopping ingress closes each route's side as well as the client's.
- **Refusal closes.** A missing server name, a zero route, a lookup error (an unknown name is a zero route; a provider failure such as a denied or throttled AWS call is a lookup error, logged at warning with the provider's operation and error code), an unsupported endpoint and a ClientHello or front handshake not complete within 10 s close only that connection, logged with the host, port and reason and never with a header value.
- **The bridge is bound to one target.** `Handler(target, token)` in [`ingress/bridge`](../../ingress/bridge/README.md) answers only the root of its mount with no query, judged on the request's path after any `http.StripPrefix` so it can be mounted at a route's `/tcp/<port>`, checks `X-Sbx-Bridge-Token` in constant time when it has a token, dials its fixed target before accepting the upgrade and has no other handler, so no request chooses where it connects. A provider whose own ingress authenticates and strips its credentials runs it with no token. The bridge is its own package, importing only the WebSocket library, because the guest agent mounts it and must not link the ingress's ACME client and AWS SDK.
- **No WebSocket pings.** Neither side sends them, so an idle connection carries only the application's own keepalives and an idle sandbox can suspend, unless its provider asks for a refresh, below.
- **A route can ask to be looked up again while its connection is open.** A provider that counts route lookups as use, Vercel, whose session ends unless use extends it ([ADR 0007](0007-vercel-provider.md)), sets `Route.Refresh`; `Refresh(ctx, interval, resolve)` then resolves the connection's server name and port again every interval until the connection closes, ignoring the answer and logging a failed lookup at warning, so a long-lived browser or device connection keeps its sandbox up. A zero refresh, every other provider's, never looks up again. `sbx forward` and the Vercel provider's own long calls use the same `Refresh`.
- **Idle stop.** `Run` returns once `Idle` has passed with no routed connection open, counting from its start and from each last close, so the process starts and stops with demand. A connection counts only once its route is dialed, so the scanners every public address receives, refused for no server name, an unknown host or a silent client, never hold the process up.
- **Certificates come from one `CertSource` with two implementations.** `FileCerts` loads a PEM chain and key, the private-CA option and any certificate obtained elsewhere. `ACMECerts` obtains `*.<domain>` from an ACME CA by DNS-01 with `go-acme/lego` v4 and its Route 53 provider, caches the certificate in a directory, in a file named from the CA directory URL and the domain so a restart after idle reuses it and a certificate from another CA or for another domain is never served, and obtains one under a new account key before serving only when no unexpired one is cached. Once the served certificate is two thirds through its life, at start or on any handshake, one background renewal swaps in a new one while the current one is served; a failure is logged and retried no sooner than 30 minutes later, so a run held up for months by devices that never disconnect still renews, and a start never waits on DNS-01. A failure is a `CertError` with the ACME problem type as its code.

## Consequences

- One certificate covers every sandbox, so launching one needs no issuance and no per-name rate limit applies; the wildcard covers one label, which the `<port>-<id>` scheme keeps.
- The front does not add `X-Forwarded-*` headers or check a request's `Host` against the server name; the guest sees the browser's own request.
- ACME DNS-01 works with Route 53 only. Another DNS host is one more lego provider import, or a wildcard issued by any ACME client and served through `FileCerts`.
- lego is pinned at v4.33.0; later releases declare Go 1.25, which the module meets, so moving to one needs no Go version change.
- Renewal is driven by handshakes, with no timer: a run that serves no browser handshake past the two-thirds mark renews on the next one, which still has the rest of the certificate's life to succeed.
- A connection in its handshake or route lookup when the idle time passes is closed with the process, and its client retries against the next start.
- With one issuance every two thirds of a certificate's life, a new ACME account each time costs nothing, so no account key is kept. A failing renewal retried every 30 minutes creates at most 6 accounts in 3 hours, under Let's Encrypt's limit of 10 per IP address.
- The tests run the front, the router and the bridges end to end over loopback with an in-test CA, and the ACME source against a fake directory that refuses; issuance against a real CA and DNS-01 through Route 53 are not exercised by them.

## Alternatives

- **Caddy or Traefik as the ingress.** Both terminate TLS with ACME wildcards and route by SNI, but neither calls a provider's resolver per connection or dials a WebSocket bridge with per-route credentials without a plugin, and either would be a second binary to ship and configure beside sbx.
- **An HTTP reverse proxy for the front.** `httputil.ReverseProxy` over a bridge dialer resolves per request and adds forwarding headers, but needs a dialer keyed by request, special handling for upgrades, and a second path beside the router's splice; with one route per connection the splice does the same job.
- **Parsing the ClientHello record by hand or with `cryptobyte`.** It avoids the hook, but `crypto/tls` already parses every extension and version correctly.
- **`autocert`.** It obtains certificates by TLS-ALPN-01 or HTTP-01 only, which cannot issue a wildcard.
- **`certmagic`.** It caches and renews on its own, but its DNS-01 needs a libdns provider beside it, and when lego was chosen the Route 53 one that matches certmagic's libdns version needed Go 1.25, above the module's Go 1.24.
- **lego's whole provider registry (`providers/dns`).** It selects any of lego's DNS hosts by name, but grows the binary from about 11 MB to over 80 MB and go.mod by some 180 modules.
- **`coder/websocket`'s `NetConn` for the bridge stream.** It carries bytes as binary messages but has no half-close: it skips an empty message and ends both directions on a close frame, so a client's end of stream could only close the whole connection.
- **A WebSocket close frame as the end of stream.** A close ends both directions: the peer answers it at once and neither side may send data after it.
- **The empty message without a negotiated subprotocol.** An older peer skips it, so a guest that closes first would leave an older ingress's client waiting for an end of stream that never comes, and an older guest would never see a newer client's.
- **`gorilla/websocket` or `nhooyr.io/websocket`.** Gorilla has no `net.Conn` adapter, and `nhooyr.io/websocket` moved to `coder/websocket`.

## History

### 2026-12-09 — `Route.Refresh` looks an open connection's route up again (THE-1679)

**Was.** The ingress looked a route up once per connection.

**Why then.** A route was only where to send bytes, and no provider needed to hear from a connection after it opened.

**Why changed.** Vercel's sessions end unless use extends them, and the provider learns of a connection only through its lookup, so a connection held open for longer than the sandbox's `idle` lost its sandbox.

### 2026-12-04 — a half-close passes through the splice and the bridge (THE-1438)

**Was.** `ingress.Splice` and the bridge's own copy of it closed both connections as soon as either direction ended, and the bridge stream was `coder/websocket`'s `NetConn`.

**Why then.** The front, the router and `sbx forward` carried browsers, devices and DevTools, which keep both directions open until they are done.

**Why changed.** A client that sends a request, closes its write side and waits for the reply got nothing, because its end of stream closed the guest's side before the guest answered; `NetConn` has no way to send a half-close over the WebSocket, so the bridge needed its own end-of-stream message, negotiated as a subprotocol so a pair with an older end keeps the full close, and one `bridge.Splice` replaced the two copies.

### 2026-12-04 — a provider failure is told apart from an unknown name (THE-1477)

**Was.** `sbx ingress` logged every provider error at debug and answered the front with a not-found error, so a denied or throttled `GetMicrovm` or `CreateMicrovmAuthToken` read like a mistyped name.

**Why then.** The resolver asked each provider in turn and treated any error as "this provider does not have the sandbox".

**Why changed.** An operator reading the host's log could not tell an authorization or throttling incident from a scanner. A name no provider has is now a zero route, and the first provider failure is the lookup error, which the front logs at warning.

### 2026-12-01 — the bridge moved to its own package, `ingress/bridge` (THE-1372)

**Was.** `ingress.Bridge(target, token)` and `ingress.TokenHeader`, in the `ingress` package beside the front and the router.

**Why then.** The bridge was the ingress's other end, and only tests and the guest agent's own process mounted it.

**Why changed.** The guest agent mounts a bridge for each spec port ([ADR 0012](0012-guest-lifecycle.md)), and importing `ingress` linked lego and the AWS SDK into `sbx-agent`, about 1.5 MB, for a handler that needs only the WebSocket library.
