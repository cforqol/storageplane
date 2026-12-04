# storageplane

A gateway exposing one small HTTP API (`v1`) in front of any rclone backend, so client
apps never implement storage protocols. Backend credentials and certificates live in the
gateway; clients authenticate by certificate and are scoped by policy.

Not a sync engine, mount, full S3 server, multi-tenant SaaS, or UI.

## Architecture

1. **Edge**: Caddy does client mTLS against a private CA and sets `X-Client-CN`.
2. **Gateway**: `storageplane-gateway` on loopback: authz, routing, capability gating, limits, error mapping.
3. **Upstreams**: one `rclone serve` per remote on its own loopback port.

## API

`GET v1/remotes`, `v1/r/{remote}/{ls,get,put,mkdir,mv,rm}`, `healthz`, `metrics`.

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
