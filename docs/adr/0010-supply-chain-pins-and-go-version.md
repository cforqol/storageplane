# 10. Supply-chain pins, Go version in CI, docker.yml permissions

Status: accepted

## Context

Security review finding L-7 (ticket #82): actions were pinned by tag, build bases by tag, and CI tested with Go 1.24 while the image built with Go 1.25 (both now Go 1.26, see below). ADR 0006 removed Dependabot on purpose, so every pin is bumped by hand.

## Decision

- **Actions** are pinned by the full commit SHA with the tag in a trailing comment (annotated tags are dereferenced to the commit). `@redocly/cli` is pinned to an exact version. gitleaks is installed from its release binary with a pinned version and SHA-256; govulncheck is installed at an exact version.
- **Images:** the Dockerfile bases (`golang:1.26-alpine`, distroless `static-debian12:nonroot`) and the compose `nginx:1.27-alpine` are pinned as `tag@digest` (the multi-arch index digest). The tag stays for readers; the digest is what is pulled. `step-ca` in the compose example is not pinned in this change.
- **Go version:** CI (`test`, `integration`, `govulncheck`) uses Go 1.26, the minor the image builds with, so CI tests what ships. `go.mod` keeps `go 1.24` (the language floor the code needs; no reason to raise it for consumers). The patch level floats within 1.26 so the standard library carries current security fixes. Policy: CI and the image track the oldest Go release that upstream still supports (currently 1.26; the current stable releases are 1.26.12 and 1.27.5); `go.mod` moves only when the code needs a newer language feature.
  - **Exact patch (1.2.0 release):** `setup-go` with "1.26" resolved to 1.26.11 on the runner, and govulncheck then reported three net/http vulnerabilities fixed in 1.26.12. CI now names the patch (`1.26.12`) and the Dockerfile builds with `golang:1.26.12-alpine@sha256:...`, so the image never ships a stale standard library; the govulncheck job gates every bump of this patch level by hand.
  - **Evidence for the move from 1.25:** govulncheck in CI reported 13 standard library vulnerabilities in Go 1.25.14, fixed only in 1.26.9 to 1.26.11. Go 1.25 is out of support, so it will not get those fixes.
  - **golangci-lint:** the action is not pinned to a lint version (its `version` input is unset, so it installs the latest release, v2.16.0 at the time of this change), which is built with a Go that supports 1.26. `.golangci.yml` (schema v2, linters gosec, errorlint, bodyclose, noctx) needs no change.
- **docker.yml:** split into `verify` (read-only, every event: version check, amd64 verify build, multi-arch build without push) and `publish` (only on main and tags, `needs: verify`, the only job with packages, id-token and attestations write). Pull requests never receive the elevated permissions. The cost is a second multi-arch build on main and tags, mostly served from the build cache.
- **Secret scan:** gitleaks scans the working tree (`gitleaks dir`) with `.gitleaks.toml`, which allowlists only throwaway test and example material. GitHub secret scanning and push protection are repository settings (README, Development).

## Consequences

- Pins go stale unless bumped: the procedure is in the README. A quarterly check alongside the rclone bump (ADR 0006) is the cadence.
- Scanning the git history is left to GitHub secret scanning; the CI job covers the tree only.
