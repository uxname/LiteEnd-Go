# ADR 0007: Calls to external services go through one strict client

- **Date:** 2027-01-01
- **Status:** accepted

## Context

A product calls other services, and each one written by hand gets some of it wrong: no
time limit or size limit, a redirect that carries the API key elsewhere, a URL from
configuration or a name that resolves into the private network or the cloud metadata
service, a retried write that charges twice, a key in the log.

## Decision

Server code calls an external JSON service through `internal/httpclient`, standard library
only, with one client per service and a fixed base URL.

- Redirects are never followed, and there is no option to.
- Private, loopback, link-local, metadata and other non-public addresses are refused when
  the socket connects, after name resolution. No proxy is read from the environment.
- `TrustedHosts` names services in our own network: they may use plain http and private
  or loopback addresses. Link-local and metadata addresses stay refused.
- `GET` and `HEAD` are retried. A write is retried only with an idempotency key.
- The log line and the errors carry no headers, bodies or query values.

## Alternatives

- **`http.Client` in each package.** Every rule above has to be remembered every time.
- **Check the address before the request.** The name can resolve differently a moment later.
- **A retry or HTTP client library.** A dependency for what the standard library covers,
  and none of them refuses private addresses.
- **An example call inside the running app.** A feature every product would delete; the
  example is a Go `Example` test instead.

## Consequences

- A deployment that reaches the internet only through an HTTP proxy, or through NAT64,
  cannot use this client as is.
- The error body of a failed call is not available to the caller.
- The client cannot tell a secret in a path: paths are logged.
- The sign-in key fetch (`internal/auth`) and S3 keep their own clients.
- A client built by hand with `&http.Client{}` passes the linter; review catches it.
