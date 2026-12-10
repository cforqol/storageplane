# storageplane 1.1 release notes

Behaviour changes in 1.1.0 so far (tickets #76, #77, #80, #81, #85, #88).

## Behaviour changes

- **Reserved probe prefix (#76).** A path with a segment starting `.storageplane-probe-` is
  refused with 400 `invalid path` on every route, including `mv`'s `to`. The prefix belongs to
  the gateway's own write probe. `ls` still hides such entries.
- **`.rclonelink` names (#77).** A path whose final segment ends in `.rclonelink` is refused
  with 400 `invalid path` on every route. rclone's `--links` would turn such a file into a
  symlink (see `docs/rclone-capabilities.md`).
- **Unknown remote is 403, not 404 (#80).** A request for a remote that does not exist now
  answers the same 403 `forbidden` as a remote the caller holds no grant on, so remote names
  cannot be probed. Read-only and capability refusals are shown only to callers with a grant
  on the remote.
- **Dev mode refuses browsers (#81).** With `-dev`, a request whose Host is not loopback
  (`127.0.0.1`, `localhost`, `[::1]`, any port) or that carries an Origin header is refused with
  403 on every route, healthz included. curl-style requests are unaffected. Without `-dev`
  nothing changes.
- **Dev mode ignores `identity.secret_env` (#88).** `-dev` with `-config` starts and reloads
  without the variable set; without `-dev` an unset variable is still an error.
- **Revocation runbook (#85).** `docs/runbooks/revocation.md` now states the real answers for a
  CN without grants (403 on path routes before path validation, 200 with an empty list on
  `GET /r`) and where they are logged. A router test pins them.

Reserved names are matched byte for byte (case-sensitive); see the README path rules.

## Upgrade notes

- Clients that treated 404 on `/r/<remote>/...` as "no such remote" must treat 403 the same
  way.
- Objects already stored under a now-reserved name (`*.rclonelink`, or anything below a
  `.storageplane-probe-*` directory) can no longer be read, renamed or removed through the
  gateway. `ls` still lists the `.rclonelink` ones. Rename or delete them directly on the
  backend before or after upgrading (`docs/runbooks/revocation.md`, "Objects the gateway no
  longer reaches").
- New per-remote limits with defaults: `limits.max_depth` 32 (a deeper `put` answers 400) and `limits.max_in_flight` 64 (beyond it 503 with `Retry-After: 1`); `0` disables each. `HEAD` on `get` now answers from the stat without an upstream GET. Set `requests_per_second` and `burst` (README, limits).
- Example proxy refuses escaped subjects (#83): `deploy/compose/nginx.conf` answers 400 to a client certificate whose subject contains a backslash; `e2e.sh` checks it with `certs/clients/dnescape`. The edge CA must fix the subject to the CN only.
- Upstream needs TLS 1.2 (#84): `--min-tls-version=tls1.2` is part of the mandatory rclone profile, the compose rclone and the itest launcher; an integration test shows a TLS 1.1 client is refused. An rclone started without it accepts TLS 1.0 and 1.1.
- Security review info items (#87): I-2 `ls`/`stat` entries are not filtered per grant (accepted, documented); I-5 the admin listener stays unauthenticated and loopback-only and `/healthz` keeps the version (documented in the README); I-7 `gen-certs.sh` writes keys mode 0600 (the gateway container runs as `CERT_OWNER` from `deploy/compose/.env`), checked by `e2e.sh`.
- Supply chain (#82, ADR 0010): workflow actions pinned by commit SHA, Dockerfile and compose nginx bases pinned by digest, redocly/govulncheck/gitleaks pinned; CI gains govulncheck and secret-scan jobs and tests with Go 1.26 like the image; docker.yml publishes from a separate main/tags-only job.
