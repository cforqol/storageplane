# 7. The gateway connects to rclone, it does not supervise it

Status: accepted

## Context

ADR 0003 leaves open whether the gateway spawns rclone (ticket #39).

## Decision

Connect only. The gateway talks mTLS WebDAV to the URL of each remote in config. Something else (operator, systemd, the container entrypoint) starts rclone with the mandatory profile in `docs/rclone-capabilities.md`.

- **Smaller gateway:** no process management and no port allocation.
- **No rclone secrets:** no rclone credential or config handling inside the gateway.
- **Plain failures:** an unreachable rclone is an ordinary connection error (502/504).

## Alternatives considered

- **Supervise (launch rclone per remote from the config rclone block):** easier single-binary deploys, but needs a restart policy, ports, credentials and log handling. Rejected.

## Consequences

- Deployments must start rclone themselves, one per remote, with the mandatory profile.
- The production image (#35) bundles the pinned rclone binary (ADR 0006) for `-rclone-bin` only (feature report, free-space check). The gateway still never runs `rclone serve` or supervises it. Settled at 0.5.0; revisit only by a new ADR that supersedes this one.
