# 3. Upstream protocol is WebDAV via rclone serve; capabilities come from rclone

Status: accepted (pending spike verification, see "Verify")

The gateway is protocol-agnostic towards clients and backends, but needs one wire protocol towards upstreams. It is WebDAV served by `rclone serve webdav`, one process per remote on its own loopback port, with its own server cert and client CA (mTLS). Rclone already presents flat-key backends (S3, MinIO) as a directory hierarchy, so the gateway does not implement a virtual hierarchy itself.

Consequences:

- Operations map to WebDAV: ls (PROPFIND), get (GET with Range), put (PUT), mkdir (MKCOL), mv (MOVE), rm (DELETE).
- Capabilities (`can_move`, `can_mkdir`, `has_dirs`, `can_stream_put`) are derived primarily from rclone's own feature report for the remote, with a behavioural probe only as fallback. Any probe failure fails closed: read-only, no move.
- `has_dirs:false` means the backend cannot keep empty directories; mkdir is then virtual and the API documents it.
- The gateway does not spawn rclone in M0 to M3. Rclone processes run beside it (compose). Whether the gateway supervises them is a separate decision.

Verify (spike): rclone serve webdav semantics for Range, streaming PUT, MKCOL, MOVE and empty directories on MinIO and a WebDAV backend; rclone feature report availability; `--client-ca` for upstream mTLS.
