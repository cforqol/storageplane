# storageplane 1.1 release notes

Behaviour changes in 1.1.0 so far (tickets #76, #77, #80).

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

Reserved names are matched byte for byte (case-sensitive); see the README path rules.

## Upgrade notes

- Clients that treated 404 on `/r/<remote>/...` as "no such remote" must treat 403 the same
  way.
- Objects already stored under a now-reserved name (`*.rclonelink`, or anything below a
  `.storageplane-probe-*` directory) can no longer be read, renamed or removed through the
  gateway. `ls` still lists the `.rclonelink` ones. Rename or delete them directly on the
  backend before or after upgrading (`docs/runbooks/revocation.md`, "Objects the gateway no
  longer reaches").
