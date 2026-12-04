# ingress

The shared ingress, one small process for providers that lack public ports. `Run(ctx, cfg, front, passthrough)` serves an HTTPS front, which terminates TLS with the wildcard certificate for `*.<domain>`, and one SNI router per extra public port, which passes the client's TLS through untouched. Both look the connection's server name and public port up with the provider's `Config.Resolve` and splice the stream to the `Route` it returns: a `ws://` or `wss://` TCP-over-WebSocket bridge, sent with the route's headers, or a `tcp://host:port` direct dial. `Run` returns once `Config.Idle` has passed with no routed connection open; a connection refused before it has a route never holds it up. Why it is built this way is in [ADR 0005](../docs/decisions/0005-ingress.md).

| File | What it does |
| :--- | :--- |
| `ingress.go` | `Route`, `Config` and `Run`: the HTTPS front, the SNI router that reads the ClientHello through `crypto/tls` without loading a certificate, `Dial`, which opens a route as a stream, and the idle stop. |
| `certs.go` | `CertSource` and its two implementations: `FileCerts` for PEM files, such as a wildcard from a private CA, and `ACMECerts` for an ACME wildcard obtained by DNS-01 through Route 53; and `CertError`. |
| `ingress_test.go` | A browser that trusts only the test CA reaches `web-<id>` through a bridge; device mutual TLS on 8883 passes through untouched, by bridge and by direct dial; unknown names, failed lookups, missing server names and bad endpoints close; the 10 s ClientHello deadline; idle stop, which refused connections do not hold off. |
| `certs_test.go` | A missing PEM file is a `CertError`; the ACME source serves a fresh cache without calling the CA, ignores one cached for another domain or CA directory, keeps serving a due one while a renewal fails, renews on the first handshake past two thirds of a certificate's life and then waits before retrying, and fails with the CA's problem type when the cache is missing or expired. |

## Names and ports

An `https` spec port named `web` on sandbox `abc` is `web-abc.<domain>`, served by the front on 443: `Resolve` gets the TLS server name and 443. A `tls` spec port is the same name on its `public` port: `Resolve` gets the server name and the key the passthrough listener has in `Run`'s map, which is the public port whatever port the process listens on. A zero `Route` or an error closes the connection, as do a missing server name and a ClientHello not complete within 10 s.

## Bridges

A `ws://` or `wss://` route reaches a guest-side bridge, which is [`ingress/bridge`](bridge/README.md): a package of its own, importing only the WebSocket library, so the guest agent links it without this package's ACME and AWS dependencies. Neither side sends WebSocket pings, so an idle connection carries no traffic of its own. Both sides carry the stream through `bridge.NetConn` and join it with `bridge.Splice`, which passes a half-close through: a client that closes its write side still gets the whole response, and both ends close once both directions finish.

## Certificates

`FileCerts(certFile, keyFile)` loads a PEM chain and key once; both may be the same file. `ACMECerts(ACMEConfig{Domain, Dir, DirectoryURL})` keeps the chain and key in `Dir/wildcard-<hash>.pem`, named from the first 12 hex digits of the SHA-256 of the directory URL and the domain, so a certificate from another CA directory or for another domain is never served. At start it serves a cached certificate that has not expired and obtains `*.<Domain>` from the CA under a new account key before returning only when there is none. Once the served certificate is two thirds through its life, at start or on any later handshake, one background renewal obtains a new one and swaps it in; the current one is served meanwhile, and a failed renewal is logged as a warning and retried no sooner than 30 minutes later. DNS-01 runs through lego's Route 53 provider with credentials, region and optional `AWS_HOSTED_ZONE_ID` from the AWS SDK's default chain. An empty `DirectoryURL` is Let's Encrypt production; lego's `LEGO_CA_CERTIFICATES` names extra roots for a private ACME CA. A failure is a `*CertError` naming the source, with the CA's ACME problem type as `Code`.
