# ingress

The shared ingress, one small process for providers that lack public ports. `Run(ctx, cfg, front, passthrough)` serves an HTTPS front, which terminates TLS with the wildcard certificate for `*.<domain>`, and one SNI router per extra public port, which passes the client's TLS through untouched. Both look the connection's server name and public port up with the provider's `Config.Resolve` and splice the stream to the `Route` it returns: a `ws://` or `wss://` TCP-over-WebSocket bridge, sent with the route's headers, or a `tcp://host:port` direct dial. `Run` returns once `Config.Idle` has passed with no connection open. Why it is built this way is in [ADR 0005](../docs/decisions/0005-ingress.md).

| File | What it does |
| :--- | :--- |
| `ingress.go` | `Route`, `Config` and `Run`: the HTTPS front, the SNI router that reads the ClientHello through `crypto/tls` without loading a certificate, the route dial, the splice and the idle stop. |
| `bridge.go` | `Bridge(target, token)`, the guest-side `http.Handler` that carries one WebSocket's bytes to its one fixed TCP target, and `TokenHeader`. |
| `certs.go` | `CertSource` and its two implementations: `FileCerts` for PEM files, such as a wildcard from a private CA, and `ACMECerts` for an ACME wildcard obtained by DNS-01 through Route 53; and `CertError`. |
| `ingress_test.go` | A browser that trusts only the test CA reaches `web-<id>` through a bridge and by direct dial; device mutual TLS on 8883 passes through untouched; unknown names, failed lookups, unmapped ports, missing server names and bad endpoints close; the 10 s ClientHello deadline; idle stop. |
| `bridge_test.go` | The bridge carries bytes to its target, ignores headers that name another one, and refuses a non-root path, a query, a wrong or missing token and an unreachable target. |
| `certs_test.go` | PEM files load; the ACME source serves a fresh cache without calling the CA, calls the configured CA when the cache is missing or expired, and renews a due certificate in the background at most once an hour. |

## Names and ports

An `https` spec port named `web` on sandbox `abc` is `web-abc.<domain>`, served by the front on 443: `Resolve` gets the TLS server name and 443. A `tls` spec port is the same name on its `public` port: `Resolve` gets the server name and the key the passthrough listener has in `Run`'s map, which is the public port whatever port the process listens on. A zero `Route` or an error closes the connection, as do a missing server name and a ClientHello not complete within 10 s.

## Bridges

A provider without raw TCP runs `Bridge(target, token)` in the guest, one listener per published port, and routes to it as `ws://` or `wss://`. The bridge answers only `/` with no query (else 404), checks `X-Sbx-Bridge-Token` in constant time when it has a token (else 403), dials its target (else 502) and only then accepts the WebSocket upgrade; it has no other handler, and no header chooses the target. A provider whose own ingress authenticates and strips its credentials, as AWS's MicroVM ingress does, starts the bridge with an empty token and puts its own headers in `Route.Header`. Neither side sends WebSocket pings, so an idle connection carries no traffic of its own.

## Certificates

`FileCerts(certFile, keyFile)` loads a PEM chain and key once; both may be the same file. `ACMECerts(ACMEConfig{Domain, Dir, DirectoryURL})` keeps `Dir/wildcard.pem` (the chain and key) and `Dir/account.key`. It serves a cached certificate that has not expired, obtains `*.<Domain>` from the CA before returning when there is none, and starts one background renewal from a handshake once two thirds of the certificate's life has passed, retrying a failed one no sooner than an hour later. DNS-01 runs through lego's Route 53 provider with credentials, region and optional `AWS_HOSTED_ZONE_ID` from the AWS SDK's default chain. An empty `DirectoryURL` is Let's Encrypt production; lego's `LEGO_CA_CERTIFICATES` names extra roots for a private ACME CA. A failure is a `*CertError` naming the source, with the CA's ACME problem type as `Code`.
