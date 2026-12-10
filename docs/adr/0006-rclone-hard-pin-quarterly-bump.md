# 6. rclone pin policy: hard pin with quarterly bump

Status: accepted

## Context

Capabilities and behaviour depend on the rclone version (ADR 0003). Ticket #10 asks how strictly it is pinned.

## Decision

Exactly one rclone version is used by the production image and by CI. It is currently v1.76.1 (bumped out of cycle from v1.72.1 for the security fixes of v1.76.1, ticket #71, as one change). `docs/rclone-capabilities.md` was verified on v1.72.1 and is re-checked on every bump by the conformance suite, which compares the derived capabilities with it. The CI integration job already verifies a recorded SHA-256.

- **Cadence:** bumped on a fixed quarterly schedule by one change.
- **The change** updates the version and checksums everywhere, re-runs the integration suite, and re-verifies and updates `docs/rclone-capabilities.md`.
- **Digest:** the Dockerfile pins the image as `tag@digest`. The digest of a release image is not part of the GitHub release data, so the bump procedure checks it by hand: the new digest is read from the registry for the new tag and recorded in the same change.
- **Out of cycle:** allowed for a security fix, using the same single change.
- **Drift check:** Dependabot is deliberately not used (bumps are by hand), so the scheduled workflow `.github/workflows/rclone-pin.yml` (weekly, and on demand) compares the version pinned in the Dockerfile with the latest rclone release and fails with a message when they differ. A red run is the reminder to read the new advisories and make the bump; the workflow changes nothing itself.

## Alternatives considered

- **Pinned until forced:** less churn, but drifts behind, makes later jumps bigger and riskier, and leaves security fixes stale. Rejected.

## Consequences

- Capability behaviour is only guaranteed for the pinned version.
- Unblocks #34 (the rclone pin ticket).
- A quarterly maintenance task is owed, with the full integration suite as its gate.
