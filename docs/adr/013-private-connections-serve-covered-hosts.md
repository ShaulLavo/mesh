# 013. A private connection serves every private host its certificate covers

Status: accepted
Date: 2026-12-18

## Context

Private services and temporary apps share one address and one wildcard
certificate. HTTP/2 lets a browser reuse a connection for any host the
certificate covers ([RFC 9113, section 9.1.1](https://www.rfc-editor.org/rfc/rfc9113#section-9.1.1)),
so the connection's SNI can name a different host than the request. Mesh
answered those requests with 421. A browser may retry on a new connection,
but Safari showed a blank page.

## Decision

`serve.Registry` accepts a request for a private host when the SNI names the
same host, or when the SNI is another private host and the certificate sent on
that connection covers both. Every other mismatch gets 421. Routing and access
checks use only the requested host.

The certificate comes from `tls.ConnectionState.LocalCertificate`, which
records the one sent in that connection's handshake. Asking the certificate
manager would give the current certificate, and that can change while a
connection is open.

Session tickets are disabled on the private HTTPS listener. Go skips
certificate selection for a resumed session, so the listener would not check
its SNI, and `LocalCertificate` would be empty.

## Consequences

Each new connection does a full handshake. In TLS 1.3 that takes the same
number of round trips as a resumed one, plus the certificate and a signature.
Browsers hold one HTTP/2 connection open for many requests.

A host added to the certificate later is refused on connections opened before
the rotation, until the client reconnects.
