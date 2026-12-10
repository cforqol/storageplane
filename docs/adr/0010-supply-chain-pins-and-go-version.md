# 10. Supply-chain pins, Go version in CI, docker.yml permissions

Status: accepted

## Context

Security review finding L-7 (ticket #82): actions were pinned by tag, build bases by tag, and CI tested with Go 1.24 while the image builds with Go 1.25. ADR 0006 removed Dependabot on purpose, so every pin is bumped by hand.

## Decision

- **Actions** are pinned by the full commit SHA with the tag in a trailing comment (annotated tags are dereferenced to the commit). `@redocly/cli` is pinned to an exact version. gitleaks is installed from its release binary with a pinned version and SHA-256; govulncheck is installed at an exact version.
- **Images:** the Dockerfile bases (`golang:1.25-alpine`, distroless `static-debian12:nonroot`) and the compose `nginx:1.27-alpine` are pinned as `tag@digest` (the multi-arch index digest). The tag stays for readers; the digest is what is pulled. `step-ca` in the compose example is not pinned in this change.
- **Go version:** CI (`test`, `integration`, `govulncheck`) uses Go 1.25, the minor the image builds with, so CI tests what ships. `go.mod` keeps `go 1.24` (the language floor the code needs; no reason to raise it for consumers). The patch level floats within 1.25 so the standard library carries current security fixes. Policy: CI and the image use the newest Go minor that is supported upstream; `go.mod` moves only when the code needs a newer language feature.
- **docker.yml:** split into `verify` (read-only, every event: version check, amd64 verify build, multi-arch build without push) and `publish` (only on main and tags, `needs: verify`, the only job with packages, id-token and attestations write). Pull requests never receive the elevated permissions. The cost is a second multi-arch build on main and tags, mostly served from the build cache.
- **Secret scan:** gitleaks scans the working tree (`gitleaks dir`) with `.gitleaks.toml`, which allowlists only throwaway test and example material. GitHub secret scanning and push protection are repository settings (README, Development).

## Consequences

- Pins go stale unless bumped: the procedure is in the README. A quarterly check alongside the rclone bump (ADR 0006) is the cadence.
- Scanning the git history is left to GitHub secret scanning; the CI job covers the tree only.
