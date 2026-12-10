# rclone capability findings (spike, ticket #38)

Verified against **rclone v1.72.1** (re-checked on **v1.76.1**, the current pin, by the conformance suite in `internal/router/conformance_integration_test.go`, which compares the capabilities derived from the real feature report with this document on every backend), `rclone serve webdav` with mTLS (`--cert --key --client-ca`), over eight backends: local, S3 (Garage 1.0.1), WebDAV, SFTP, FTP, HTTP (read-only), crypt (over local), memory. Throwaway CA; every claim below was observed, not assumed. Re-run on every rclone pin bump (#34).

## Verdicts on the design

| Assumption | Result |
|---|---|
| One upstream wire protocol (WebDAV) gives uniform behaviour | **Confirmed**: ls, stat, GET, Range, PUT (incl. chunked, 20 MB), MKCOL, MOVE, DELETE behave identically on all writable backends |
| `--client-ca` gives upstream mTLS | **Confirmed**: no client cert fails the handshake; a cert from another CA is reset. rclone does not authorize on the CN (it takes a user name from it, GHSA-hr55-97hj-34hr, but nothing here depends on that) and has no CRL/OCSP, so use a dedicated CA and client cert per remote and rotate to revoke |
| Capabilities can be derived from rclone's feature report | **Partly**: see "Deriving capabilities". Features alone are wrong for writability and for move |
| Gateway needs its own virtual hierarchy for flat-key backends | **Rejected**: rclone presents S3/memory as directories. Only empty-dir persistence differs |
| MinIO as the S3 test backend | **Rejected**: community binaries return `410 Gone` and the project is archived. Use Garage (tested) or another maintained S3 server |
| rc / feature report via `serve --rc` | **Rejected**: the rc API exposes every remote in the config (a local serve's rc deleted objects on an S3 remote). Use the CLI: `rclone backend features <remote>` (JSON), at startup and on reload |

## Feature report per backend (`rclone backend features`)

| Backend | Move | DirMove | EmptyDirs | PutStream | About | Copy | BucketBased |
|---|---|---|---|---|---|---|---|
| local | Y | Y | Y | Y | Y | n | n |
| s3 | n | n | n | Y | n | Y | Y |
| webdav | Y | Y | Y | n | Y | Y | n |
| sftp | Y | Y | Y | Y | Y | n | n |
| ftp | Y | Y | Y | Y | n | n | n |
| http | n | n | Y | Y | n | n | n |
| crypt | Y | Y | Y | Y | Y | n | n |
| memory | n | n | n | Y | n | Y | Y |

## Deriving capabilities (gateway flags)

| Flag | Derivation | Evidence |
|---|---|---|
| (writable) | config `read_only: false` AND a write probe passes (MKCOL of a random gateway-owned directory first, then PUT, GET and compare of a file in it, then DELETE of the directory); any failure means read-only | The http backend reports Move=n but PutStream=Y and EmptyDirs=Y, yet PUT/MKCOL/MOVE all fail (405/403/409) when served without the VFS write cache. Behind `--vfs-cache-mode writes` the PUT status is a success and only MKCOL/MOVE/DELETE fail at once (#43), so the probe starts with MKCOL. Features cannot show writability |
| `can_move` | writable. WebDAV MOVE works on every writable backend, including Move=n ones, by copy then delete | S3 and memory MOVE file and dir succeed |
| `move_atomic` (new) | Move (files) / DirMove (dirs) from the feature report | S3 dir MOVE of 300 objects took 6.6 s, copy+delete, not atomic. Gateway must apply a longer timeout and report the cost |
| `has_dirs` | CanHaveEmptyDirectories | After a real restart an empty dir created with MKCOL is gone on S3/memory (404) and kept on local |
| `can_mkdir` | writable. On `has_dirs:false` mkdir succeeds but is virtual and not persisted | as above |
| `can_stream_put` | true for every writable remote served with `--vfs-cache-mode writes` (rclone spools to disk). PutStream says only whether the backend streams natively | chunked PUT of 20 MB succeeded on all, including webdav with PutStream=n |
| `can_about` (new) | About. Free-space checks (#30) only where true | S3/FTP/HTTP/memory error out |
| conditional PUT | never | `If-None-Match: *` and `If-Match` are ignored (201). Create-only is best effort (stat then PUT, racy) |

## Mandatory rclone invocation profile

- `serve webdav` with `--cert --key --client-ca` (dedicated CA per remote), loopback address, no `--user` (mTLS is the auth), explicit `--config` file, **no `--rc`**.
- **`--min-tls-version=tls1.2`.** rclone's default is tls1.0, so without the flag the upstream accepts TLS 1.0 and 1.1 clients although the gateway's own client needs 1.2. `internal/itest/tls_integration_test.go` shows a TLS 1.1 client is refused (#84).
- **`--vfs-cache-mode writes`** with a sized `--cache-dir`. In the default mode (`off`) an aborted 20 MB upload left a **4 MB partial object visible, on S3 as well as local**. With `writes` no partial object appeared on either. The gateway must also reject a body shorter than its Content-Length.
- **Never `--links` or `--local-links`.** With either, an uploaded `NAME.rclonelink` becomes a real symlink (GHSA-5wv3-crj9-jw4r). The gateway also refuses any final path segment ending in `.rclonelink` with 400.
- With `--vfs-cache-mode writes` a completed PUT reaches the backend only after rclone's VFS write-back delay (5 s by default), so a test that inspects the backend directory directly must poll. Reads through the same front are consistent immediately (found by the integration harness, ticket #5).
- Read-only backends: with `--vfs-cache-mode writes`, a front over the read-only HTTP backend **accepts a PUT with a success status**; the upload fails later, during write-back, and the data never reaches the backend. MKCOL, MOVE and DELETE are refused at once. A successful PUT status therefore does not prove writability: the capability probe uses MKCOL first (refused at once on a read-only backend) instead of reading back after the write-back delay (5 s), and `read_only` in config stays the ceiling. Tested with rclone v1.72.1 (integration harness, ticket #43).
- Gateway constructs every upstream request itself: always `Depth: 0` or `1` (`Depth: infinity` returns the whole tree, 311 entries in the test), and builds `Destination` itself (a foreign-host Destination gave 502, a relative one worked).
- Only these methods are used: PROPFIND, GET, PUT, MKCOL, MOVE, DELETE. COPY works upstream but is not exposed. LOCK and PROPPATCH return 400.

## Behaviours the gateway must handle itself

| Behaviour | Handling |
|---|---|
| PUT without existing parent returns 409 on every backend, including S3 | `put` creates missing parents (MKCOL chain) so `has_dirs:false` needs no special-casing |
| DELETE of a non-empty directory returns 204 and deletes recursively | `rm` requires `recursive=true`; otherwise check emptiness first |
| DELETE of the root emptied the whole local store (204); S3 and memory return 405 | `rm` rejects an empty or root path |
| GET on a directory returns 200 with an HTML listing | `get` stats first and rejects directories |
| PROPFIND of a file with a trailing slash returns 207 | derive type from `resourcetype`, never from the URL |
| MKCOL of an existing dir returns 201 | `mkdir` is idempotent |
| MOVE with `Overwrite: F` onto an existing target returns 412 | map to a conflict error; `mv` overwrite flag maps to the Overwrite header |
| MOVE of a missing source, missing destination parent, or a dir into itself all return 403 | stat source and destination parent first; do not trust the status |
| DELETE of a missing path does not answer 404: the gateway saw a non-2xx status that is not 404, surfaced as 502 | `rm` stats first and answers 404 itself. Confirms the "status codes are not reliable" row below |
| Status codes are not reliable: PUT on a read-only upstream gave 404 without the VFS write cache (success behind `--vfs-cache-mode writes`), MKCOL/DELETE 405, MOVE 403, DELETE of a missing path not 404 | Treat any non-2xx as failure; `retryable` only for 5xx, timeouts and connection errors |
| Name length: 255-byte limit gives 405 on local/sftp/ftp/webdav/crypt; S3 and memory accept 300 | Gateway enforces 255 bytes per segment (1024 per path) |
| Accepted unmodified: control chars (tab), backslash, U+202E, leading dots, `CON`, NFD unicode | Reject control chars, backslash, NUL, bidi overrides, `.`/`..` segments; do not normalise unicode (NFC and NFD names are distinct) |
| Request size limits: a 5000-byte header was accepted despite the 4096 default | Gateway enforces its own header and body caps |
| ETag, Last-Modified, Content-Length, Content-Type present on GET and PROPFIND | `stat` and `ls` take size, mtime, type, etag from these |
| PROPFIND with a malformed body returns 400 | gateway sends its own fixed PROPFIND body |

## Case sensitivity

The gateway compares grant prefixes case-sensitively. Nested grants and a nested `ro` fence therefore need a case-sensitive backend. On a case-insensitive or normalising backend (Dropbox, OneDrive, SMB, local on macOS or Windows) `/A/B` addresses `/a/b` and defeats a nested `ro` fence under a wider `rw` grant. Use one grant per remote on such a backend, or a case-sensitive one.

## Not verified

Expired client cert handling, concurrent writers, objects over 5 GB, multi-range requests, case-insensitive backends (see Case sensitivity), listing pagination at large scale, other rclone versions, rclone behaviour when the backend is slow or down. These belong in the conformance suite (#26).
