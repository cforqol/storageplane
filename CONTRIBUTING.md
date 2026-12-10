# Contributing

- No CLA: contributions are accepted under AGPL-3.0-or-later, the project's own license (inbound = outbound).
- Tests first; `make test` and `make lint` must pass.
- Conventional commits (`feat(router): ...`). Work on `X.Y.Z` milestone branches.
- Never commit keys, certs or credentials (testdata uses throwaway CAs only).
- Every `.go`, `.sh`, `.yaml`/`.yml`, `Dockerfile` and `Makefile` starts with `SPDX-License-Identifier: AGPL-3.0-or-later` (`//` in Go, `#` elsewhere; after the shebang or the Dockerfile `# syntax=` line). `go test ./internal/licensing` fails on a file without it, so CI does too.
