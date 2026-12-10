# storageplane

A gateway exposing one small HTTP API (`v1`) in front of any rclone backend, so client
apps never implement storage protocols. Backend credentials and certificates live in the
gateway; clients authenticate by certificate and are scoped by policy.

Not a sync engine, mount, full S3 server, multi-tenant SaaS, or UI.

## Architecture

1. **Edge (any TLS-terminating proxy)**: verifies client certificates against the private CA and passes the verified client CN in a header. Caddy, Traefik, nginx, Envoy and similar all work, and a CA such as step-ca can issue certificates. These are examples only; nothing in the code depends on them (ADR 0002).
2. **Gateway**: `storageplane-gateway` does no client TLS. It accepts the identity header only from trusted proxy peers (or from peers of the optional unix socket, #55), then applies per-remote grants (CN, prefix, ro/rw; default deny; #14), capability gating, limits and error mapping (ADR 0004). Healthz and metrics (#31) can be served on a separate loopback admin listener (#54). The identity check, grants, the admin listener and the unix socket are implemented.
3. **Upstreams**: one `rclone serve webdav` per remote on its own loopback port with its own certs. Rclone presents flat-key backends as a hierarchy and reports the remote's features; the gateway derives capabilities from them plus a write probe, failing closed (ADR 0003, verified findings in `docs/rclone-capabilities.md`).

Dev mode runs the gateway on loopback with a fixed identity via flag, without any proxy.

## API

All under `v1`, JSON. `remotes`, and per remote `ls`, `stat`, `get` (Range), `put`, `mkdir`, `mv`, `rm`; the object path is a `path` query parameter. Errors use one body, `{"error":"<fixed message>","retryable":<bool>}`. The contract is [`docs/openapi.yaml`](docs/openapi.yaml) (OpenAPI 3.0.3: healthz, remotes, the object operations, `path` rules, grants/identity security, the error body). CI lints it with Redocly (`npx @redocly/cli@1 lint docs/openapi.yaml`), and `internal/router/spec_test.go` checks that it lists exactly the served routes and that invalid-path and unknown-remote answers match its documented statuses and error body. Each remote in the listing carries a `capabilities` object, always present, with seven booleans: `writable`, `can_move`, `move_atomic`, `can_mkdir`, `has_dirs`, `can_stream_put`, `can_about` (derived as in `docs/rclone-capabilities.md`, #25). The error body's `retryable` flag is emitted on every error (#59).

## Configuration

Remotes are declared in a strict YAML file (unknown fields are rejected, max 1 MiB) passed
with `-config <path>`. `config.example.yaml` is the annotated reference; a test keeps it
parsing. Relative paths in the file resolve against the file's directory. The gateway
refuses to start (exit 1) on an invalid config; all validation errors are collected and
reported with field paths such as `remotes[1].upstream.url`.

Top level, optional `identity:` block (every field has a default; see `config.example.yaml`
for the annotated example):

- `header`: name of the header the edge proxy sets to the verified client CN. Default `X-Client-CN`.
- `trusted_proxies`: list of CIDRs. The header is believed only when the direct TCP peer is
  in one of them. Default: loopback (`127.0.0.0/8`, `::1/128`).
- `secret_header`: header carrying a shared secret between proxy and gateway. Default
  `X-Proxy-Secret`. Only checked when `secret_env` is set.
- `secret_env`: the NAME of an environment variable that holds the shared secret. The secret
  is never written inline in the YAML. If the named variable is unset, the process fails to
  start.

Top level, optional `listeners:` block (absent = only the client listener, from `-listen`):

- `admin`: `host:port` of the admin listener. The host must be loopback (an IP in
  `127.0.0.0/8`, `::1` or `localhost`); a wildcard, empty or other host fails config
  validation with an error naming `listeners.admin`, and so does a missing or non-numeric
  port. See Admin listener below.
- `unix_socket`: absolute, clean path of a unix socket that also serves the client API, at
  most 100 bytes. See Unix socket below.
- `unix_socket_mode`: octal string such as `"0660"`, default `"0600"`. The owner needs read
  and write and others get no access. Only valid together with `unix_socket`.

### Admin listener

When `listeners.admin` is set, `GET /healthz` is served there, without identity. The client
listener then answers 404 for `/healthz` and `/metrics`. The admin listener serves
`GET /healthz` and `GET /metrics` (see Metrics); every other path is 404. It shuts
down gracefully together with the client listener, and if any listener fails, all stop. When
`listeners.admin` is not set, `GET /healthz` stays on the client listener without identity,
as before.

The admin listener has no authentication, by design (#87, I-5). It is loopback-only, so any
process on the host can read the counters and `/healthz`, and a browser on the host could
reach it through DNS rebinding; it must not be forwarded, proxied or exposed to other hosts.
`GET /healthz` is unauthenticated wherever it is served and discloses the build version
(`{"status":"ok","version":"1.2.3+45"}`). The version stays in the response: removing it
changes the router and the OpenAPI contract for little gain. Without an admin listener the
client listener serves `/healthz` to any peer that can reach it, so keep that listener behind
the proxy, or set `listeners.admin`. The reasoning, with the decisions on I-2 and I-7, is in
[`docs/adr/0009-security-review-info-decisions.md`](docs/adr/0009-security-review-info-decisions.md).

### Unix socket

When `listeners.unix_socket` is set, the gateway also serves the full client API on that
socket. Its peers are trusted as the edge proxy without any CIDR; the identity header and,
if configured, the shared secret are still required. TCP listeners are unaffected and still
use `identity.trusted_proxies`.

- The socket is created with exactly the configured mode.
- A stale socket file left by a crashed run is replaced. Startup fails if another process
  is serving on the socket or if a non-socket file exists at the path.
- The socket file is removed on shutdown.
- Startup logs `listener started` with the fields `listener` and `addr` for each extra
  listener (`admin`, `unix`).

Container note: the image listens on `127.0.0.1:8080` by default, so nothing outside the
container can reach it. To serve a proxy on a Docker network, pass `-listen 0.0.0.0:8080`
explicitly (the compose example does) and list that network's CIDR (the proxy's network) in
`trusted_proxies`, otherwise every request is answered 401. Trust by address alone means
every process in that network can assert any identity: set `identity.secret_env` so the proxy
must also send the shared secret (the compose example does), and keep the network as narrow as
the proxy's own address. The gateway logs a warning at startup and on reload for a non-loopback
trusted network without a secret, and for one wider than /16 (IPv4) or /48 (IPv6).

Per remote:

- `name`: lowercase letters, digits, `-`, `_`; max 63; unique.
- `owner`: required.
- `read_only`: default `true`. It is a hard ceiling: an `rw` grant on a read-only remote is rejected.
  With `read_only: false`, the gateway runs a write probe at startup (`upstream.ProbeWrite(ctx,
  client)`): it MKCOLs a random directory `/.storageplane-probe-<32 hex>` at the remote root, PUTs
  32 random bytes to `<dir>/probe`, GETs them back and compares, then DELETEs the directory
  (cleanup is attempted even if an earlier step failed). The directory comes first because rclone
  with `--vfs-cache-mode writes` acknowledges a PUT on a read-only backend and serves it back from
  its cache, so PUT/GET/DELETE alone would pass, whereas MKCOL is refused at once. A backend that
  cannot create directories therefore also counts as not writable.
  Any failure (read-only backend, content mismatch, delete refused, unreachable upstream, 30s
  timeout) fails closed: the remote is served read-only (writes answer 403 `remote is
  read-only`), startup does not fail, and a WARN `write probe failed: remote is served
  read-only` with the remote name and a path-free error is logged. Success logs INFO `write
  probe passed`. Remotes with `read_only: true` are never probed, so nothing is written to them.
  The probe needs write access to the upstream's remote root. Leftover probe directories (names
  starting `.storageplane-probe-`, e.g. after a crash) are hidden from `ls`. The probe runs
  again on every SIGHUP reload (#57), so a remote whose upstream stopped accepting writes is
  served read-only after the reload. The probe result is the `writable` capability (see
  Capabilities below).
- `upstream`: `url` (https only, no embedded credentials), `ca`, `cert`, `key` (files must
  exist, the CA must contain a PEM certificate, cert and key must match), and `rclone`
  (`remote` as `name:path` not starting with `-`, `config`, `cache_dir`, `args`; `--rc*`
  and control characters are rejected in `args`), and optional `timeouts`
  (`connect`, `tls_handshake`, `response`) as Go durations such as `"5s"`. Defaults are
  5s, 5s and 30s; each must be positive. `response` is the wait for response headers and
  does not cut streaming bodies.
- `grants`: list of `cn`, `prefix` (absolute, clean, no `..`, no trailing slash) and `mode`
  (`ro` or `rw`). Default deny: no grants means nobody has access; duplicates are rejected.
  A remote with no grants is still served but denies everyone, and the gateway logs a
  startup warning. See Policy below for how grants are evaluated.
- `limits`: `max_object_size` (default 1 GiB; the only object size cap, per remote, no global cap),
  `idle_timeout` (Go duration, default 60s, `0s` disables; see `put`; it also cuts off a client that stops reading a `get`), `dir_move_timeout`
  (Go duration, default 10m, must be positive: how long a directory `mv` on a remote with
  `move_atomic: false` may wait for the upstream), `max_name_length` (255),
  `max_path_length` (1024), `requests_per_second` (0 = off; one allowance for the whole remote, not per caller; NaN, Inf and negative values fail validation), `burst` (default 0 = the rate rounded up, at least 1). The name and path
  limits are enforced in bytes, not characters (0 = unlimited); see Path rules.
  `max_depth` (default 32, 0 = unlimited) is how many missing parent directories one `put` may
  create: a deeper path answers 400 `path too deep` before anything is created.
  `max_in_flight` (default 64, 0 = unlimited) is how many requests the remote serves at once,
  a streaming `get` included: the next one answers 503 `too many requests in flight` with
  `Retry-After: 1` until one finishes (the remote's 503 count shows in the request metrics).
  **Set `requests_per_second` and `burst`** (for example `20` and `40`; the default 0 leaves
  the remote unlimited). The allowance is one bucket per remote, not per caller: a single
  caller can use it up and starve the others. Per-CN buckets were considered and deferred, see
  `docs/adr/0008-no-per-caller-rate-buckets.md`. `HEAD` on `get` answers from the stat with
  the headers of a `get` and no upstream transfer.
  `limits.idle_timeout: 0s` also removes the only bound on a stalled `get` reader.

The listeners (client, admin and unix socket) have fixed limits that are not configurable: a client
has 10 s to send the request headers, request headers over 16 KiB are answered 431, and a keep-alive
connection with no request is closed after 2 min.

Capabilities are not configurable; they are derived (`docs/rclone-capabilities.md`, #25, #42,
#58, #60) by `internal/caps` and listed per remote by `GET /r`:

- `writable`: config `read_only: false` AND the write probe passes.
- `can_move`, `can_mkdir`, `can_stream_put`: equal to `writable`. The router refuses `mv`, `mkdir`
  and `put` with 403 when the matching one is false (see Error mapping).
- `move_atomic`: `writable` AND rclone reports both Move and DirMove.
- `has_dirs`: rclone reports CanHaveEmptyDirectories.
- `can_about`: rclone reports About.

The last three come from rclone's feature report, which is read only with `-rclone-bin` (see
Flags). Without it, no report is attempted (the gateway only connects to rclone, ADR 0007):
`writable` still comes from config and the probe, while `has_dirs`, `move_atomic` and
`can_about` are false. If the report fails for a remote (binary missing, nonzero exit,
unparseable output, unknown remote; stderr is dropped), the remote fails closed: read-only and
every capability false, and startup continues. A failed write probe leaves `writable` false
but keeps the feature facts. Key material is never read into the loaded config or logged, only paths are
kept.

**Reload (SIGHUP, #32).** With `-config`, `kill -HUP <pid>` re-reads the file. The remotes,
grants, limits and identity settings are rebuilt from it and swapped in atomically first, so a
removed grant is effective at once (#70): a request already running finishes on the configuration
it began with. Then the feature report and the write probe run again for every remote (together,
and bounded to 45 seconds as a whole), and each remote's capabilities are swapped in as its probe
completes; until then a remote keeps the capabilities it had, and one whose upstream does not
answer in time is served read-only. A remote whose upstream CA, certificate or key cannot be read
keeps its previous upstream client and capabilities, gets its new grants and is logged as
`remote cannot be built`. A newer SIGHUP while the probes run ends that reload early (logged as `reload superseded by a
newer request`) and applies the newer file; if that one then fails, the remotes whose probe was
dropped stay read-only and a WARN `remotes stay read-only` lists them. A file that fails to load (or whose `secret_env` is unset) is logged as
`reload failed: keeping the current configuration` and the old one stays in service; the
gateway never stops because of a reload. Listeners (`-listen`, `listeners.admin`,
`listeners.unix_socket`) are bound at startup: a change to them is not applied and is logged as
`listeners changed`. Flags such as `-rclone-bin` also need a restart. Without `-config` there is
nothing to reload. A reload builds everything new, so per-remote state starts again: rate
limit allowances refill and the cached free-space answer is dropped. In-flight slots are per
snapshot too: requests already running keep holding the old remote's slots while new ones count
against the new remote's, so for a short time a remote can serve the old plus the new
`max_in_flight` requests. A write probe that fails
because of a passing upstream fault leaves the remote read-only (and logs it) until the next
reload or restart. `healthz` stays where it was at startup (on the admin listener if one was
bound then, whatever the new file says). The operator procedures built on it (issuing, revoking, rotating the
upstream credential) are in [`docs/runbooks/revocation.md`](docs/runbooks/revocation.md).

**Metrics (#31).** With `listeners.admin` set, `GET /metrics` on the admin listener serves
Prometheus text (version 0.0.4), with no identity needed there and never on the client
listener (404). Without an admin listener nothing is exposed. The series are
`storageplane_requests_total{remote,op,code}`, `storageplane_request_duration_seconds`
(histogram, `remote` and `op`, buckets from 5 ms to 10 min) and `storageplane_build_info{version}`.
`op` is one of `get`, `stat`, `ls`, `put`, `mkdir`, `mv`, `rm`, `remotes`, `healthz` or
`other` (unrouted); `remote` is a configured name, `unknown` for any other name a caller
tries, and empty for routes that name none. No path, query or identity is ever a label.
`storageplane_config_reloads_total{result="ok|error"}` counts SIGHUP reloads. Requests turned away
by the identity check (401) are answered before the router and are not counted; those are in the
log. The counters live for the process and survive a reload; the series of a remote removed by a
reload stay until the next restart.

The `internal/config` package exposes `config.Load(path, ...Option)` and
`config.Parse(reader, baseDir, ...Option)`, returning an immutable `*Config` (accessors
return deep copies, no package-level state); `config.WithLogger` sets the logger. Log
events: INFO `config loaded` (remotes count), DEBUG `remote configured`.

## Flags

- `-listen <addr>`: listen address.
- `-config <path>`: remotes file (see Configuration).
- `-log-level debug|info|warn|error`: default `info` (see Logging).
- `-rclone-bin <path>`: rclone binary. When set, at startup the gateway runs
  `<bin> [--config <upstream.rclone.config>] backend features <upstream.rclone.remote>` once per
  remote (no shell, stderr dropped) to derive `has_dirs`, `move_atomic` and `can_about`. It also
  runs `<bin> [--config ...] about --json <remote>` for the free-space check of `put` (at most
  once per 30 s per remote, only where `can_about` is true). Default
  empty: no report is attempted and there is no free-space check. A failing report fails that remote closed (see Capabilities).
- `-dev`: dev mode (bool), see below.
- `-dev-identity <name>`: the fixed identity used in dev mode. Default `dev`. Only valid
  together with `-dev`; without it the gateway fails at startup.

### Dev mode

`-dev` is for a developer machine only; never use it on a shared or exposed host. Every
request is served as the fixed identity (`-dev-identity`), ignoring any identity header, the
trusted-proxy list and the secret; the `identity:` config block is not used.

- The listen address must be loopback (`127.0.0.0/8`, `::1` or `localhost`). Anything else
  (`0.0.0.0`, an empty host, other IPs) fails at startup with a `not loopback` error.
- Every route, healthz included, refuses with 403 a request whose `Host` is not loopback
  (`127.0.0.1`, `localhost`, `[::1]`, any numeric port; not `localhost.`, `127.0.0.1.`,
  `[localhost]`, a bare `::1` or an IPv6 zone) and any request that carries an `Origin`
  header, so a web page in your browser cannot use the API, not even through DNS rebinding.
  curl and other command-line clients send neither and work as before.
- The admin listener (`listeners.admin`: healthz and metrics) gets the same guard in dev
  mode: the same 403 for a non-loopback `Host` or any `Origin`, while `curl` against a loopback
  `Host` is served. Without `-dev` the admin listener is unchanged.
- The environment variable named by `identity.secret_env` need not be set in dev mode.
- A WARN log `dev mode: ...` is written at startup, including a hash of the identity.
- The fixed identity still needs a matching grant (`cn`) in the remotes file: default deny
  applies, so with no grant for it every request is denied.

```sh
storageplane -dev -dev-identity alice -listen 127.0.0.1:8080 -config config.yaml
```

## Logging

The gateway logs one JSON object per line (`time`, `level`, `msg`, plus attributes) via
`internal/logging` (`logging.New(w, level)`). Set the level with
`-log-level debug|info|warn|error` (default `info`); an invalid value is a startup error
(exit 1).

- Redaction: attribute values are replaced with `<REDACTED>` for the keys `authorization`,
  `proxy-authorization`, `cookie`, `set-cookie`, `password`, `secret`, `token`, `key`,
  `private_key`, `credentials` and any key ending in `_token`, `_key`, `_secret` or
  `_password`, at any group depth. Matching is case-insensitive and `-` equals `_`.
- Request IDs: `logging.Middleware(log)` accepts an inbound `X-Request-ID` of 1-64 chars of
  `[A-Za-z0-9._-]`, otherwise generates 32 hex chars, and echoes it in the `X-Request-ID`
  response header. The request-scoped logger and id are in the request context
  (`logging.FromContext`, `logging.RequestID`).
- Access log: exactly one `request` line per request with `request_id`, `method`, `path`,
  `status`, `bytes`, `duration_ms`; level INFO (<400), WARN (4xx) or ERROR (5xx). The query
  string is never logged because it carries the object `path` (ADR 0004).
- Panics: handler panics are recovered, logged at ERROR as `panic recovered` with the panic
  type and stack only (never the value), and answered with 500 and the JSON error body `{"error":"internal error","retryable":true}` (no longer plain text).

## Upstream client

`internal/upstream` is the gateway's client for one `rclone serve webdav` remote (ADR 0003).
`upstream.New(config.Remote, opts...)` builds one client per remote; there is no package
state and a client is safe for concurrent use. Construction errors name the config field
(`upstream.url` must be https; `upstream.ca`, `upstream.cert`, `upstream.key`).

- Transport: mTLS only. It trusts only `upstream.ca` (no system roots), presents
  `upstream.cert`/`upstream.key`, requires TLS >= 1.2 and never skips verification. No
  `Authorization` header is sent, proxy environment variables are ignored, and redirects are
  not followed (a 3xx is an error). Scheme and host always come from `upstream.url`; a path
  prefix in the URL is kept.
- Paths: object paths must be absolute and clean (no empty, `.` or `..` segments, no trailing
  slash, no control characters) and are rejected before any network I/O. `Delete`, `Put`,
  `Mkdir` and `Move` refuse the root.
- Operations: `Stat` (PROPFIND Depth 0), `List` (PROPFIND Depth 1, parent excluded), `Get`
  (GET, optional single byte range, streamed), `Put` (PUT, streamed; `Content-Length` when
  the size is known, chunked when -1; a body shorter than declared fails), `Mkdir` (MKCOL),
  `Move` (MOVE with `Overwrite` T/F; the client builds `Destination`), `Delete` (DELETE).
  Only these six HTTP methods can be sent. PROPFIND uses a fixed request body, the
  multistatus reply is capped at 8 MiB, the type comes from `resourcetype` and the content
  type from `getcontenttype` (empty for directories).
- Timeouts (options, defaults): connect 5s, TLS handshake 5s, response-header 30s. The
  response-header timer starts after the request is fully written, so streaming transfers
  are not cut. `WithCallResponseTimeout` overrides it per call (needed for large `Move`).
  The overall deadline comes from the caller's context.
- Errors: `*upstream.Error` with `Kind` (`invalid`, `connection`, `timeout`, `canceled`,
  `malformed`, `status`, `not_found`, `conflict`), method and upstream status. A 404 on
  stat/list/get is `not_found`, a 412 on `Move` with overwrite=false is `conflict`, and every
  other non-2xx is plain `status` (upstream codes are unreliable). `upstream.Retryable` is
  true for 5xx, timeouts and connection errors.
- Logging: one DEBUG `upstream call` record per call (`remote`, `method`, `status`,
  `duration_ms`, `request_id`, plus `kind` on failure). It never contains paths, queries or
  key material.

Out of scope: process supervision (#39), rc, capability probes, HTTP handlers, and mapping
to the public error body (#24).

## Gateway API

`internal/router` serves eight routes, wired in `cmd/storageplane` from the config file with one
`internal/upstream` client per configured remote (ADR 0004 shape):

```
GET    /r
GET    /r/{remote}/get?path=<object path>
GET    /r/{remote}/stat?path=<path>
GET    /r/{remote}/ls?path=<dir>
PUT    /r/{remote}/put?path=<p>[&overwrite=true|false]
POST   /r/{remote}/mkdir?path=<dir>
POST   /r/{remote}/mv?path=<src>&to=<dst>[&overwrite=true|false]
DELETE /r/{remote}/rm?path=<p>[&recursive=true|false]
```

**Remotes list (`GET /r`).** Returns `{"remotes":[{"name":"...","capabilities":{...}}]}` (the seven booleans, always present), sorted by name, with only
the remotes on which the caller's CN holds at least one grant (default deny). A CN with no
grants anywhere gets 200 with `{"remotes":[]}`; a request without identity gets 401.

**Policy (`internal/policy`, `router.Authorize`).** Per-remote grants decide what an
identified CN may do. Default deny: a CN with no grant covering the path gets 403
`{"error":"forbidden","retryable":false}` on every route, reads included.

- `ro` allows `get`, `stat` and `ls` under the prefix only. `rw` also allows `put`, `mkdir`,
  `mv` and `rm` under it.
- The longest matching prefix among the CN's grants decides, so a narrower `ro` grant can
  fence part of a wider `rw` one. The fence also holds against directory operations on an
  ancestor: `rm` of a directory, `mv` of a directory, and `mv` with `overwrite=true` onto a
  directory answer 403 `forbidden` when a read-only grant of the same CN lies below it, since
  they would reach the fenced part.
- Prefix matching is whole-segment: `/a` does not cover `/ab`.
- Prefixes are compared case-sensitively, so nested grants and a nested `ro` fence need a
  case-sensitive backend. On a case-insensitive or normalising backend (Dropbox, OneDrive, SMB,
  local on macOS or Windows) `/A/B` addresses `/a/b` and defeats a nested `ro` fence: use a
  single `rw` grant per remote there, or a case-sensitive backend (see `docs/rclone-capabilities.md`).
- `mv` needs write access on both the source and the destination.
- The remote-level `read_only: true` (the default) stays the hard ceiling: writes answer 403
  `remote is read-only` even with an `rw` grant.
- A remote with no grants is served but denies everyone; the gateway logs a startup warning.
- Denials are logged as `access denied` with `cn_hash` only, never the path or the raw CN.
- A request that reaches the router without an identity is refused with 403 (fail closed).
  The identity middleware answers 401 first, so this is a safety net.

**Identity (`internal/identity`).** Every route except `GET /healthz` requires the identity
header from a trusted TCP peer or a unix-socket peer (see `identity:` under Configuration). Grants are then
enforced on every route (see Policy).

- The decision uses only the direct TCP peer address; `X-Forwarded-*` is never consulted.
- Any failure answers 401 `{"error":"unauthenticated","retryable":false}`: untrusted peer, missing header,
  wrong or missing shared secret, or an invalid value.
- A valid header value is exactly one value of 1-128 printable ASCII characters with no
  leading or trailing space.
- The shared secret (when `secret_env` is set) is compared in constant time.
- Logs carry only `cn_hash`, the first 12 hex chars of the SHA-256 of the identity. The raw
  identity and the secret are never logged.

- `get` success: 200 with the upstream object body streamed; `ETag` and `Content-Length` are
  forwarded when the upstream provides them. Responses carry `Accept-Ranges: bytes`.
- `get` stats the path first: a directory answers 400 `path is a directory` (rclone itself
  would answer an HTML listing).
- `get` ranges: one range, `Range: bytes=start-end` or `bytes=start-`, answers 206 with
  `Content-Range`. Suffix ranges (`bytes=-N`), multi-range, non-bytes units and malformed or
  inverted ranges answer 416 with the fixed error body and never reach the upstream. A 416
  from the upstream on a ranged `get` is passed on as 416 `range not satisfiable`.
- `stat` returns JSON `{path, type, size, mtime, etag, content_type}`: `type` is `"file"` or
  `"dir"`, `mtime` is RFC 3339 UTC and omitted when unknown, `etag` is omitted when empty,
  `content_type` comes from the upstream `getcontenttype` and is absent for directories.
- `ls` returns `{"entries": [...]}` where each entry has the same fields as `stat`. An empty
  directory gives `[]`. Children only.
- `stat` and `ls` use the same error mapping as `get`.
- Accepted (#87, I-2): `ls` and `stat` entries are not filtered per grant. A grant is a prefix
  plus a mode, so a caller holding a grant sees every entry (name, size, time, kind) below that
  prefix and nothing outside it; there is no per-object hiding inside a grant. Per-object
  rules would need an ACL model the gateway does not have. Narrow the prefix, or use another
  remote, to hide objects.
- Errors: JSON `{"error":"<fixed message>","retryable":<bool>}` with fixed text only; the
  upstream address, path and underlying error are never included, and upstream status codes
  are never passed through. `retryable` is set by the gateway: `true` only for 408, 429 and every
  5xx except 507, `false` for all other 4xx and for 499. A recovered panic answers 500
  `{"error":"internal error","retryable":true}`.

#### Error mapping

Upstream failures are mapped by `mapError` in `internal/router`; gateway-decided refusals
(400, 403, 408, 413, 416 and the 409s below) keep their own status.

| Status | Message | retryable | Cause |
| --- | --- | --- | --- |
| 400 | `invalid path` | false | `path` (or `mv` `to`) breaks the Path rules |
| 400 | `invalid request body` | false | a `put` body the upstream client refused, e.g. shorter than its declared `Content-Length`, or unreadable |
| 400 | `path is a directory` | false | `get` of a directory |
| 400 | `source and destination are the same` | false | `mv` onto itself |
| 400 | `cannot move a directory into itself` | false | `mv` of a directory below itself |
| 400 | `cannot remove the root` | false | `rm` of the root (or an empty path) |
| 404 | `object not found` | false | upstream not found (also `rm`/`mv` of a missing path) |
| 409 | `destination exists` | false | `mv` onto an existing destination (upstream 412), or `put` with `overwrite=false` onto an existing path |
| 409 | `parent is not a directory` | false | `put` below a parent that is a file |
| 409 | `path exists and is not a directory` | false | `mkdir` (or a `put` creating parents) where a file is in the way |
| 409 | `destination parent not found` | false | `mv` to a destination whose parent is missing |
| 409 | `destination parent is not a directory` | false | `mv` to a destination whose parent is a file |
| 416 | `range not satisfiable` | false | unsupported `Range`, or upstream 416 |
| 499 | `request canceled` | false | the caller canceled the request |
| 504 | `upstream timeout` | true | the upstream did not answer in time |
| 502 | `upstream error` | true | connection failure, malformed reply, or any other upstream status |
| 403 | `forbidden` | false | no identity, no grant on the remote, no grant covering the path, or an unknown remote (answered exactly like a remote without a grant, so remote names are not revealed; there is no 404 for a remote) |
| 403 | `remote is read-only` | false | write to a read-only remote; only callers with a grant on the remote see it |
| 403 | `operation not supported by this remote` | false | `mv`, `mkdir` or `put` on a remote that does not advertise `can_move`, `can_mkdir` or `can_stream_put`; refused before any upstream call, and only for callers with a grant on the remote |
| 408 | `request body timed out` | true | `put` body idle for `limits.idle_timeout` |
| 429 | `rate limit exceeded` | true | the remote's `requests_per_second` / `burst` allowance is used up; `Retry-After` gives whole seconds. Checked after authorization, so a caller without access cannot use it up |
| 503 | `too many requests in flight` | true | the remote already serves `limits.max_in_flight` requests; `Retry-After: 1`. Checked after authorization |
| 400 | `path too deep` | false | `put` needing more than `limits.max_depth` missing parent directories; nothing is created |
| 507 | `insufficient storage` | false | `put` with a `Content-Length` above the free space the backend reports (`rclone about`); only where `can_about` is true and `-rclone-bin` is set, never for chunked bodies; unknown space lets the write through. The figure is cached for 30 s and an overwrite counts its full new size, so this is a guard against a full backend, not a quota. `rclone about` runs with the remote spec on its command line: keep credentials in the rclone config, not in the spec |
| 413 | `request body too large` / `object too large` | false | body-less route over 64 KiB / `put` over `limits.max_object_size` |

Write routes (`put`, `mkdir`, `mv`, `rm`) answer 204 on success:

- Ceiling: a remote is writable only when its config has `read_only: false`. Otherwise every
  write route answers 403 `remote is read-only` before any upstream call, even for a CN with
  an `rw` grant. This is the hard ceiling; grants (see Policy) only narrow it.
- `put`: the request body is streamed. `Content-Length` is used when known, chunked is
  allowed. `limits.max_object_size` is enforced (default 1 GiB, 0 = no cap): a known
  `Content-Length` over the cap answers 413 without an upstream call; an unknown length is
  cut off while streaming and answers 413. This per-remote limit is the only object size
  cap; there is no global cap. A `put` whose client sends nothing for `limits.idle_timeout`
  (default 60s, `0s` disables) is aborted with 408 `{"error":"request body timed out","retryable":true}`.
  Every received byte restarts the clock, so slow uploads are fine.
- Routes without a body (`get`, `stat`, `ls`, `mkdir`, `mv`, `rm`) answer 413
  `{"error":"request body too large","retryable":false}` when `Content-Length` exceeds 64 KiB.
- `put` parents: missing parent directories are created top first, but only those within the
  caller's write grant; directories outside the grant are never stat-ed or created. A parent
  that is a file answers 409 `parent is not a directory`.
- `put` `overwrite`: `overwrite=false` is a best-effort stat-then-PUT that answers 409
  `destination exists` if the path exists. It is racy: the upstream ignores `If-None-Match`,
  so a concurrent writer can still be overwritten. Any value other than `true` or `false`
  answers 400.
- `mkdir`: creates the directory at `path`. It is idempotent: an existing directory answers
  204, a file in the way answers 409 `path exists and is not a directory`.
- `mv`: looks first. `overwrite` defaults to `false`, so an existing destination answers 409
  `destination exists`. Same source and destination answers 400, a missing source 404, a
  directory moved into itself 400, a missing destination parent 409 `destination parent not
  found`, and a destination parent that is a file 409 `destination parent is not a
  directory`. A missing `to` answers 400, and any `overwrite` value other than `true` or
  `false` answers 400. A directory move on a remote whose `move_atomic` capability is false
  gets a longer response timeout (`router.DefaultDirMoveTimeout`, 10 minutes).
- `rm`: refuses the root (and an empty path) with 400 `cannot remove the root` before any
  upstream call, even with `recursive=true`. Otherwise it stats the path first; a missing
  path answers 404 and a non-empty directory answers 409 unless `recursive=true`.

**Path rules.** Every route's `path`, and `mv`'s `to`, is checked by `router.ValidatePath`
before any upstream call. A failure answers 400 `{"error":"invalid path","retryable":false}` and the reason is
never returned. A path is rejected when it:

- does not start with `/`, has an empty, `.` or `..` segment, or ends with `/` (only the root
  `/` may);
- is not valid UTF-8, or contains a control character or a backslash;
- contains a bidi control: U+200E, U+200F, U+061C, U+202A-U+202E, U+2066-U+2069;
- exceeds `limits.max_path_length` (default 1024) or has a segment over
  `limits.max_name_length` (default 255). Both count bytes; 0 = unlimited;
- has a segment starting with `.storageplane-probe-`, a prefix reserved for the gateway's own
  write probe (`ls` hides such leftovers; no route accepts the name);
- ends with `.rclonelink` (rclone's `--links` would turn it into a symlink).

The reserved names are matched byte for byte, so case matters: `.Storageplane-probe-1` is
accepted. On a case-insensitive or normalizing backend (local on macOS or Windows, SMB) such a
name can alias a reserved one; this is harmless, because a live probe name carries 128 random
bits and `ls` would show the aliasing entry.

**Operator note (objects stored before 1.1).** An object whose final segment ends in
`.rclonelink`, or anything below a `.storageplane-probe-*` directory (for example a leftover
of a crashed probe), is no longer reachable through the gateway: get, stat, put, mkdir, rm and
mv all answer 400. `ls` hides `.storageplane-probe-*` entries but still lists `.rclonelink`
ones. Rename or delete these objects directly on the backend (the served directory, or with
rclone against the remote). See `docs/release-notes-1.1.md`.

Zero-width characters are allowed. Nothing is rewritten or normalized: NFC and NFD spellings
of a name are different names. The query is URL-decoded exactly once, so `%2f` decodes to a
slash (a separator) and `%252f` is the literal name `%2f`.

`router.Within(prefix, p)` does segment-wise prefix confinement (`/ab` is not within `/a`);
the grants (`internal/policy`) use it. CI runs `FuzzValidatePath` for 20s (`.github/workflows/ci.yml`).

- Logging: each failure is logged at WARN with `remote`, `status`, error kind and
  `request_id`. Each successful write is logged at INFO with `remote` plus the size (`put`)
  or the overwrite flag (`mv`). Refusals are logged at WARN: read-only, object too large,
  directory not empty.
- Extra listeners: the optional loopback admin listener (#54) and unix socket (#55) are
  configured under `listeners:` (see Configuration). Without `listeners.admin`, `GET /healthz`
  is served on the client listener without identity.
- Tests: `internal/router/integration_test.go` runs against a real rclone, no mocks (see
  Integration tests).

## Reference deployment

`deploy/compose` is a Docker Compose example: an nginx mTLS edge that sets `X-Client-CN` from
the verified certificate, the gateway, and `rclone serve webdav` with mTLS in front of a
volume. Examples only; the proxy is swappable. See
[deploy/compose/README.md](deploy/compose/README.md).

## Development

```
make test     # unit tests
make build    # bin/storageplane-gateway
make docker   # local image
```

Images are published to `ghcr.io/cforqol/storageplane` by `.github/workflows/docker.yml`:
multi-arch (amd64, arm64), with provenance, SBOM and attestation. Pull requests build without
pushing. Tags come from `internal/version/VERSION`: `X.Y.Z-N` for `X.Y.Z+N` (Docker tags cannot
contain `+`), bare `X.Y.Z` for a finalized version, `latest` on the default branch, plus `X.Y`
and `sha-*`. The label `org.opencontainers.image.version` is the file content. A tag build fails
if the git tag differs from the file. Before the multi-arch build, the workflow builds an amd64
image, runs it with `--version` and fails if the output differs from the file (also on PRs).
The image also carries the static `rclone` binary of v1.76.1 at `/usr/local/bin/rclone`, taken from the
official image pinned by digest (ADR 0006); the same step fails if `rclone version` says otherwise.
It is there for `-rclone-bin /usr/local/bin/rclone` (the feature report and the free-space
check, which run `rclone backend features` and `rclone about`). The image never runs
`rclone serve`: that stays a separate process (ADR 0007). `-rclone-bin` only helps where the
gateway can reach the same rclone config and storage that the serving rclone uses, for example
when both run on one host or share a volume; the compose example runs them in separate
containers, so it does not set the flag.

`.github/workflows/rclone-pin.yml` runs weekly (and on demand) and fails when the rclone tag
pinned in the `Dockerfile` differs from the latest rclone release; it changes nothing, and the
bump is made by hand as one change (ADR 0006, `docs/release-notes-1.0.md`).

### Pinned dependencies and secret scanning

Actions, base images, tools and the rclone release are pinned and bumped by hand (ADR 0006, ADR 0010); there is no Dependabot. Not pinned: the optional `step-ca` profile image (tag only), the golangci-lint release the lint action installs, and the transitive dependencies of `@redocly/cli`.

- **Actions:** each `uses:` in `.github/workflows/` is a full commit SHA with the tag as a trailing comment. To bump one, resolve the new tag with `gh api repos/OWNER/REPO/git/ref/tags/TAG --jq .object` and, if the type is `tag` (annotated), dereference it with `gh api repos/OWNER/REPO/git/tags/SHA --jq .object.sha`. Replace the SHA and the comment together.
- **Images:** the `Dockerfile` bases and the nginx image in `deploy/compose/compose.yaml` are `tag@sha256:digest`. Read the digest of the index with `curl -sI` against the registry manifest URL (`Accept: application/vnd.oci.image.index.v1+json`, header `Docker-Content-Digest`; Docker Hub needs a pull token from `auth.docker.io`), then change tag and digest together.
- **Tools:** `@redocly/cli`, `govulncheck` and `gitleaks` (version and SHA-256 from the release checksums file) are exact versions in `.github/workflows/ci.yml`.
- **Secret scanning:** CI runs gitleaks on the tree (`.gitleaks.toml`). Also enable GitHub secret scanning and push protection: Settings, Code security, enable "Secret scanning" and "Push protection" (or `gh api -X PATCH repos/OWNER/REPO -f 'security_and_analysis[secret_scanning][status]=enabled' -f 'security_and_analysis[secret_scanning_push_protection][status]=enabled'`).

### Integration tests

`internal/itest` starts real `rclone serve webdav` fronts with mutual TLS in front of a
backend: a plain local WebDAV server over a temp directory (`LocalWebDAV`) or a single-node
Garage S3 server (`Garage`). The throwaway CA and the server and client certificates are
generated per front by `internal/testpki` into a per-test temp directory and never committed.
`StartRclone` returns a `Front` (a `config.Remote` ready for `upstream.New`, the address and
the pid) once a request with the client certificate succeeds; `Front.Client` and `Front.Probe`
help tests. Teardown stops and reaps every process and removes the temp directories.

Further backend starters return a `*Backend` for `StartRclone`:

- `SFTP(t)` and `FTP(t)`: a throwaway `rclone serve sftp|ftp` over a temp directory on
  loopback, with a random per-test credential obscured into the test-local rclone config.
- `Crypt(t)`: an rclone crypt remote over a local temp directory (`Dir` holds the encrypted
  bytes); no server.
- `Memory(t)`: an rclone memory remote.
- `ReadOnlyHTTP(t, files)`: `rclone serve http` over a temp directory seeded with `files`;
  rclone's http remote has no write support.

None of them needs a tool beyond rclone. Every
front uses the mandatory profile from `docs/rclone-capabilities.md` (loopback address, no
`--user`, explicit `--config`, no `--rc`, `--vfs-cache-mode writes` with a `--cache-dir`) in an
isolated environment (private `HOME`, no `RCLONE_*` or proxy variables). Ports are allocated
free at run time and are distinct within the process.

Gating is by environment variable only:

- `STORAGEPLANE_INTEGRATION` unset or `0`: everything is skipped.
- `=1`: tests run; one whose binary is missing is skipped with a message naming it.
- `=required`: a missing binary is a failure (used in CI).

`STORAGEPLANE_RCLONE_BIN` and `STORAGEPLANE_GARAGE_BIN` override the binaries found on `PATH`.
Tested with rclone v1.76.1 and Garage v1.0.1.

```
STORAGEPLANE_INTEGRATION=1 go test ./internal/itest/
```

CI runs this in the `integration` job of `ci.yml`: it downloads the pinned rclone v1.76.1 and
Garage v1.0.1 releases, verifies the recorded SHA-256 checksums, and runs the suite with
`STORAGEPLANE_INTEGRATION=required`. It runs `./internal/itest/`, `./internal/router/`, `./internal/space/` and
`./cmd/storageplane/` (their end-to-end tests call `itest.Require`). The `test` job gates total
coverage at 90%, measured without `internal/itest` (the harness only runs in the integration job). The SFTP, FTP, crypt, memory and read-only
HTTP backends add no CI installs; the skip/fail gating is the same
(`STORAGEPLANE_INTEGRATION` and the rclone binary).

### Conformance suite

`internal/router/conformance_integration_test.go` runs the same API behaviour through the whole
gateway (router, upstream client, mTLS, real rclone) on webdav, crypt, sftp, ftp, memory and S3
(Garage). For each backend it derives the capabilities with the real `rclone backend features`
plus the write probe and compares them with `docs/rclone-capabilities.md`, and it checks every
status and error body against `docs/openapi.yaml`. It runs in the `integration` CI job and needs
`STORAGEPLANE_INTEGRATION`, the rclone binary and the garage binary.

### Versioning

The single version source is the file `internal/version/VERSION`, embedded into the binary
with `go:embed`; `internal/version.Version` defaults to its content. The format is `X.Y.Z+N`
while a milestone branch is in progress and a bare `X.Y.Z` once the `chore(release)` commit
finalizes it. To bump, edit only that file: increment `N` in every behavior-changing commit;
the release commit strips `+N`.

Only the commit is injected at build time (`internal/version.Commit`, default `unknown`):

```
make build COMMIT=abc1234
docker build --build-arg COMMIT=abc1234 .
```

There is no `VERSION` make override or build-arg. `make docker` tags the image
`storageplane:<version with + replaced by ->` (e.g. `storageplane:0.1.0-1`).

`version.Env()` derives `APP_VERSION` (semver without the build number) and
`APP_BUILD_NUMBER` (the `+N` part; `0` if absent or malformed).

Shown at runtime by `-version` (`storageplane-gateway 1.2.3 (build 45, commit abc1234)`),
the startup log line (fields `version`, `commit`) and the `version` field of `/healthz`
(`{"status":"ok","version":"1.2.3+45"}`).

Status: 1.1.0 (identity, policy, the six operations, limits with rate limit and free-space check, write probe, OpenAPI v1, derived capabilities and gating, conformance suite, SIGHUP reload, metrics, bundled rclone, revocation runbook). See `docs/adr` and `docs/runbooks`.

## Naming

`storageplane` (service/package), `storageplane-gateway` (binary), `berth` (client app, separate repo).
No relation to `ducktors/storagebus`.

## License

AGPL-3.0-or-later. See `LICENSE`. There is no CLA: contributions are accepted under AGPL-3.0-or-later (inbound = outbound).
