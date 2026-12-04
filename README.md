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

## Development

```
make test     # unit tests
make build    # bin/storageplane-gateway
make docker   # local image
```

Images are published to `ghcr.io/cforqol/storageplane` by `.github/workflows/docker.yml`:
`latest` and `sha-*` from main, `X.Y.Z` / `X.Y` on version tags, multi-arch (amd64, arm64),
with provenance, SBOM and attestation. Pull requests build without pushing.

Status: M0 skeleton (healthz only). See `docs/adr` and `docs/runbooks`.

## Naming

`storageplane` (service/package), `storageplane-gateway` (binary), `berth` (client app, separate repo).
No relation to `ducktors/storagebus`.

## License

AGPL-3.0-or-later. See `LICENSE` and `CLA.md`.
