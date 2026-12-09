# Contributing

- Sign the CLA (see `CLA.md`).
- Tests first; `make test` and `make lint` must pass.
- Conventional commits (`feat(router): ...`). Work on `X.Y.Z` milestone branches.
- Never commit keys, certs or credentials (testdata uses throwaway CAs only).
- Every `.go` and `.sh` file starts with `SPDX-License-Identifier: AGPL-3.0-or-later` (`//` in Go, `#` after the shebang in shell). `go test ./internal/licensing` fails on a file without it, so CI does too.
