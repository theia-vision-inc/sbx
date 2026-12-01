# 0005 — One ingress process fronts HTTPS with a wildcard and passes extra TLS ports through by SNI

## Context

Every sandbox gets a public HTTPS name, `<port>-<id>.<domain>`, that a browser opens with no setup, and its extra raw TLS ports pass through untouched so a device can do its own mutual TLS. Some providers give a sandbox no public ports or no raw TCP (Vercel), or a random one (Modal); AWS's MicroVM ingress reaches a guest port only over an authenticated WebSocket. Theia's reference is a raw TLS listener that reads the ClientHello, asks a resolver for the route and forwards the original bytes over a WebSocket to a guest bridge bound to one target. The ingress has to be one small process that starts and stops with sandbox demand, and the certificate defaults to a publicly trusted ACME wildcard, with a private CA as the option.

## Decision

[`ingress`](../../ingress/README.md) is one `Run` over an HTTPS front on 443 and one SNI router per extra public port, both routing through the provider's `Resolve(ctx, host, port)`.

- **The front terminates TLS with the wildcard and splices bytes.** After the handshake it resolves the TLS server name with port 443 and splices the decrypted stream to the route, so HTTP keep-alive, WebSocket upgrades and streamed responses pass with no proxy logic. It offers no ALPN, so a browser speaks HTTP/1.1 and keeps one connection per name: the server name it resolved is the only route that connection reaches.
- **The SNI router never terminates TLS.** It parses the ClientHello with `crypto/tls`, through a `GetConfigForClient` hook over a connection that records what it reads and drops what the parser would write, so no certificate or key is loaded; it then writes the recorded bytes to the route and splices the rest. A route lookup gets the listener's public port, so one process serves 8443 and 8883 for every sandbox.
- **A route is a bridge or a direct dial.** `ws://` and `wss://` endpoints are opened with `github.com/coder/websocket` and the route's headers, and carried as binary messages through its `NetConn`; `tcp://` dials the address. The provider decides which, from its capabilities.
- **Refusal closes.** A missing server name, a zero route, a lookup error, an unsupported endpoint and a ClientHello or front handshake not complete within 10 s close only that connection, logged with the host, port and reason and never with a header value.
- **The bridge is bound to one target.** `Bridge(target, token)` answers only `/` with no query, checks `X-Sbx-Bridge-Token` in constant time when it has a token, dials its fixed target before accepting the upgrade and has no other handler, so no request chooses where it connects. A provider whose own ingress authenticates and strips its credentials runs it with no token.
- **No WebSocket pings.** Neither side sends them, so an idle connection carries only the application's own keepalives and an idle sandbox can suspend.
- **Idle stop.** `Run` returns once `Idle` has passed with no connection open, counting from its start and from each last close, so the process starts and stops with demand.
- **Certificates come from one `CertSource` with two implementations.** `FileCerts` loads a PEM chain and key, the private-CA option and any certificate obtained elsewhere. `ACMECerts` obtains `*.<domain>` from an ACME CA by DNS-01 with `go-acme/lego` v4 and its Route 53 provider, caches the certificate in a directory so a restart after idle reuses it, and at start obtains a new one, under a new account key, once two thirds of the cached one's life has passed or when there is none. A failure is a `CertError` with the ACME problem type as its code.

## Consequences

- One certificate covers every sandbox, so launching one needs no issuance and no per-name rate limit applies; the wildcard covers one label, which the `<port>-<id>` scheme keeps.
- The front does not add `X-Forwarded-*` headers or check a request's `Host` against the server name; the guest sees the browser's own request.
- ACME DNS-01 works with Route 53 only. Another DNS host is one more lego provider import, or a wildcard issued by any ACME client and served through `FileCerts`.
- lego v4.33.0 is the last release whose module declares Go 1.24; a later one needs the module's Go version raised.
- Renewal happens only at start, which idle stop makes frequent. A run longer than a third of the certificate's life, such as one held up by devices that never disconnect, serves it until it expires; the next start renews it.
- With one issuance every two thirds of a certificate's life, a new ACME account each time costs nothing, so no account key is kept.
- The tests run the front, the router and the bridges end to end over loopback with an in-test CA, and the ACME source against a fake directory that refuses; issuance against a real CA and DNS-01 through Route 53 are not exercised by them.

## Alternatives

- **Caddy or Traefik as the ingress.** Both terminate TLS with ACME wildcards and route by SNI, but neither calls a provider's resolver per connection or dials a WebSocket bridge with per-route credentials without a plugin, and either would be a second binary to ship and configure beside sbx.
- **An HTTP reverse proxy for the front.** `httputil.ReverseProxy` over a bridge dialer resolves per request and adds forwarding headers, but needs a dialer keyed by request, special handling for upgrades, and a second path beside the router's splice; with one route per connection the splice does the same job.
- **Parsing the ClientHello record by hand or with `cryptobyte`.** It avoids the hook, but `crypto/tls` already parses every extension and version correctly.
- **`autocert`.** It obtains certificates by TLS-ALPN-01 or HTTP-01 only, which cannot issue a wildcard.
- **`certmagic`.** It caches and renews on its own, but its DNS-01 needs a libdns provider, and the Route 53 one that matches certmagic's libdns version needs Go 1.25.
- **lego's whole provider registry (`providers/dns`).** It selects any of lego's DNS hosts by name, but grows the binary from about 11 MB to over 80 MB and go.mod by some 180 modules.
- **`gorilla/websocket` or `nhooyr.io/websocket`.** Gorilla has no `net.Conn` adapter, and `nhooyr.io/websocket` moved to `coder/websocket`.
