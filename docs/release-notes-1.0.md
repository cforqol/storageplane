# storageplane 1.0 release notes

## Bundled rclone: v1.76.1 (security bump, ticket #71)

The image and CI moved from rclone v1.72.1 to **v1.76.1** out of cycle (ADR 0006), as one
change. All 13 advisories that rclone published on 2026-12-09 are fixed in v1.76.1 (patched
version 1.76.1 in each; versions before it are affected). The gateway runs `rclone serve webdav`
with a fixed profile: mTLS with `--client-ca`, loopback address, no `--user`, no `--rc`, no
`--links` or `--local-links`, an explicit config file, and `--vfs-cache-mode writes`. rclone is
started by the operator, not by the gateway (ADR 0007), and the gateway never passes user input
to a shell or to rclone arguments.

| Advisory | Severity | Applies to this profile? |
|---|---|---|
| GHSA-m37p-m8f8-xmgf: local backend, writes and reads follow an in-tree symlink out of the served root | Moderate | **Yes, with the local backend** (the compose profile), if a symlink already exists in the served tree: the gateway cannot create symlinks, so the tree owner must have. Fixed by the bump |
| GHSA-hr55-97hj-34hr: HTTP servers with `--client-ca` take the user name from an unverified certificate CN | High | **Yes in principle** (1.63 and later). Reachable by whoever holds a gateway upstream certificate. Nothing is authorized on the user name here (no `--user`, no auth proxy), and the upstream CA is dedicated per remote. Fixed by the bump |
| GHSA-5wv3-crj9-jw4r: `serve restic` / `serve webdav` with `--links` or `--local-links` let a client plant a symlink | High | No: neither flag is part of the profile |
| GHSA-78p8-rcgv-5g28, GHSA-5vmm-fpmj-hqm4: rc calls without auth change global options or read local files | High | No: no `--rc`; the gateway config rejects `--rc*` in `rclone.args` and its feature report uses the CLI, not the rc API |
| GHSA-4676-56q3-3xcf: `serve s3` empty source bucket in `x-amz-copy-source` | Moderate | No: the gateway uses `serve webdav`, never `serve s3` |
| GHSA-3q5q-6wjr-539h: seafile and gofile backends write server-controlled values with newlines into `rclone.conf` | High | No: those backends are not among the tested ones, and the config file is written by the operator, not by the gateway |
| GHSA-5f2f-778v-7g74, GHSA-v5v6-qgjq-r9hx: cache backend (change notifications; files readable by other local users) | Moderate, Low | No: the `cache` backend is not used. The VFS write cache (`--vfs-cache-mode writes`) is a different component |
| GHSA-vmj2-h639-gg4g: gitannex remote name from shared annex config can run commands | High | No: `rclone gitannex` is never run |
| GHSA-gfgg-6j9x-grfq: `serve webdav --auth-proxy` does not scope WebDAV locks to the authenticated tenant | Moderate | No: no `--auth-proxy` (and one tenant per server) |
| GHSA-g3mf-7mc3-g25h: local backend symlink-swap race in Move, DirMove and server-side copy with `--links` | Low | No: no `--links` or `--local-links` |
| GHSA-2cg3-8p9w-22jx: `--rc-no-auth` on loopback can be driven by any web page (CSRF, DNS rebinding) | Moderate | No: no `--rc`, so no rc server |

Each advisory is fixed in v1.76.1 (patched version 1.76.1 in all 13). The first three rows are
the ones the review of the 1.0 gate (finding M-2) singled out; the rest are listed so that
nothing is left unexplained. Advisories were read from
github.com/rclone/rclone/security/advisories on 2026-12-09; check that page again when
bumping.

## Other changes in 1.0

- **Reload swaps first (#70).** A SIGHUP swaps identity and grants in at once, then probes the
  remotes (bounded to 45 s); a remote whose upstream files cannot be read no longer holds up a
  revoked grant (`TolerateUpstreamFiles`). Superseded reloads are not counted in
  `storageplane_config_reloads_total`. See `docs/runbooks/revocation.md`.
- **Listener limits (#72).** 10 s to send headers, request headers over 16 KiB answered 431,
  2 min keep-alive idle; none configurable.
- **Nested grants.** The longest matching prefix decides, so a narrower `ro` grant fences its
  subtree (also against directory operations on an ancestor); it needs a case-sensitive backend.
- **No CLA.** Contributions are accepted under AGPL-3.0-or-later (inbound = outbound).

## Keeping the pin current

Dependabot is not used (ADR 0006). The scheduled workflow `.github/workflows/rclone-pin.yml`
compares the pinned tag in the Dockerfile with the latest rclone release every week and fails when
they differ.
