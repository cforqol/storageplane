# storageplane

A gateway exposing one small HTTP API (`v1`) in front of any rclone backend, so client
apps never implement storage protocols. Backend credentials and certificates live in the
gateway; clients authenticate by certificate and are scoped by policy.

Not a sync engine, mount, full S3 server, multi-tenant SaaS, or UI.

## Architecture

1. **Edge (any TLS-terminating proxy)**: verifies client certificates against the private CA and passes the verified client CN in a header. Caddy, Traefik, nginx, Envoy and similar all work, and a CA such as step-ca can issue certificates. These are examples only; nothing in the code depends on them (ADR 0002).
2. **Gateway**: `storageplane-gateway` does no client TLS. It accepts the identity header only from trusted proxy peers (or a unix socket), then applies per-remote grants (CN, prefix, ro/rw; default deny), capability gating, limits and error mapping (ADR 0004). Healthz and metrics are on a separate loopback admin listener.
3. **Upstreams**: one `rclone serve webdav` per remote on its own loopback port with its own certs. Rclone presents flat-key backends as a hierarchy and reports the remote's features; the gateway derives capabilities from them plus a write probe, failing closed (ADR 0003, verified findings in `docs/rclone-capabilities.md`).

Dev mode runs the gateway on loopback with a fixed identity via flag, without any proxy.

## API

All under `v1`, JSON. `remotes`, and per remote `ls`, `stat`, `get` (Range), `put`, `mkdir`, `mv`, `rm`; the object path is a `path` query parameter. Errors use one body with a gateway-set `retryable` flag. The OpenAPI spec is the contract.

## Configuration

Remotes are declared in a strict YAML file (unknown fields are rejected, max 1 MiB) passed
with `-config <path>`. `config.example.yaml` is the annotated reference; a test keeps it
parsing. Relative paths in the file resolve against the file's directory. The gateway
refuses to start (exit 1) on an invalid config; all validation errors are collected and
reported with field paths such as `remotes[1].upstream.url`.

Per remote:

- `name`: lowercase letters, digits, `-`, `_`; max 63; unique.
- `owner`: required.
- `read_only`: default `true`. It is a hard ceiling: an `rw` grant on a read-only remote is rejected.
- `upstream`: `url` (https only, no embedded credentials), `ca`, `cert`, `key` (files must
  exist, the CA must contain a PEM certificate, cert and key must match), and `rclone`
  (`remote` as `name:path` not starting with `-`, `config`, `cache_dir`, `args`; `--rc*`
  and control characters are rejected in `args`).
- `grants`: list of `cn`, `prefix` (absolute, clean, no `..`, no trailing slash) and `mode`
  (`ro` or `rw`). Default deny: no grants means nobody has access; duplicates are rejected.
- `limits`: `max_object_size` (default 1 GiB), `max_name_length` (255),
  `max_path_length` (1024), `requests_per_second` (0 = off), `burst`.

Capabilities (`caps`) are not configurable; they are probed (`docs/rclone-capabilities.md`,
#25, #42). Key material is never read into the loaded config or logged, only paths are
kept. Hot reload is not implemented yet (#32).

The `internal/config` package exposes `config.Load(path, ...Option)` and
`config.Parse(reader, baseDir, ...Option)`, returning an immutable `*Config` (accessors
return deep copies, no package-level state); `config.WithLogger` sets the logger. Log
events: INFO `config loaded` (remotes count), DEBUG `remote configured`.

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
  type and stack only (never the value), and answered with 500.

## Development

```
make test     # unit tests
make build    # bin/storageplane-gateway
make docker   # local image
```

Images are published to `ghcr.io/cforqol/storageplane` by `.github/workflows/docker.yml`:
`latest` and `sha-*` from main, `X.Y.Z` / `X.Y` on version tags, multi-arch (amd64, arm64),
with provenance, SBOM and attestation. Pull requests build without pushing.

### Versioning

The version lives in `internal/version`: `Version` (`X.Y.Z` or `X.Y.Z+N`, default
`0.0.0-dev`) and `Commit` (default `unknown`). Override both at build time:

```
make build VERSION=1.2.3+45 COMMIT=abc1234
docker build --build-arg VERSION=1.2.3+45 --build-arg COMMIT=abc1234 .
```

(or `-ldflags "-X github.com/cforqol/storageplane/internal/version.Version=... -X ...version.Commit=..."`).
`version.Env()` derives `APP_VERSION` (semver without the build number) and
`APP_BUILD_NUMBER` (the `+N` part; `0` if absent or malformed).

Shown at runtime by `-version` (`storageplane-gateway 1.2.3 (build 45, commit abc1234)`),
the startup log line (fields `version`, `commit`) and the `version` field of `/healthz`
(`{"status":"ok","version":"1.2.3+45"}`).

Status: M0 in progress (healthz, remotes file loading; upstream client next). See `docs/adr` and `docs/runbooks`.

## Naming

`storageplane` (service/package), `storageplane-gateway` (binary), `berth` (client app, separate repo).
No relation to `ducktors/storagebus`.

## License

AGPL-3.0-or-later. See `LICENSE` and `CLA.md`.
