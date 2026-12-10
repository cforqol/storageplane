# 3. Upstream protocol is WebDAV via rclone serve; capabilities come from rclone

Status: accepted, verified by the spike (ticket #38, see `docs/rclone-capabilities.md`, rclone v1.72.1; re-checked on v1.76.1, the current pin, ADR 0006)

The gateway is protocol-agnostic towards clients and backends, but needs one wire protocol towards upstreams. It is WebDAV served by `rclone serve webdav`, one process per remote on its own loopback port, with its own server cert and a dedicated client CA (mTLS). Rclone already presents flat-key backends (S3) as a directory hierarchy, so the gateway does not implement a virtual hierarchy itself.

Operations map to WebDAV: ls (PROPFIND, explicit Depth), stat (PROPFIND Depth 0), get (GET with Range), put (PUT), mkdir (MKCOL), mv (MOVE), rm (DELETE). Behaviour is uniform across all writable backends tested.

## Capabilities

- Source is `rclone backend features <remote>` (CLI, JSON) at startup and reload. The rc API is not used: it exposes every remote in the config.
- Features alone are insufficient. Writability comes from config plus a write probe; a read-only backend (http) reports write features as true. `can_move` is true for any writable remote (copy+delete fallback) and a separate `move_atomic` flag comes from Move/DirMove. `has_dirs` is CanHaveEmptyDirectories; when false, mkdir is virtual and `put` creates parents. `can_stream_put` holds for every writable remote served with `--vfs-cache-mode writes`.
- Any probe failure fails closed: read-only, no move.

## Invocation profile (mandatory)

`--cert --key --client-ca`, loopback address, no `--user`, explicit `--config`, no `--rc`, and `--vfs-cache-mode writes` with a sized cache dir (otherwise aborted uploads leave visible partial objects, also on S3).

## Gateway-side duties

Error mapping cannot rely on upstream status codes (MOVE failures all return 403, read-only writes return 404/405/409). The gateway stats before acting, enforces name rules and size caps, requires an explicit recursive flag for directory delete, rejects delete of root, never forwards client `Depth` or `Destination`, and sends only PROPFIND, GET, PUT, MKCOL, MOVE, DELETE.

## Test backends

MinIO's community binaries are gone (410) and the project is archived. S3 tests use Garage (verified) or another maintained S3 server.

The gateway does not spawn or supervise rclone (ADR 0007, decision #39).
