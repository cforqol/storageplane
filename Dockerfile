# syntax=docker/dockerfile:1
# SPDX-License-Identifier: AGPL-3.0-or-later
# rclone v1.76.1 (ADR 0006): the official image, pinned by tag and digest. Only its static binary is used,
# for `-rclone-bin` (the feature report and the free-space check); the gateway never runs
# `rclone serve`, a separate process does (ADR 0007).
FROM rclone/rclone:1.76.1@sha256:62dae32d3bf7a5d665b6bdb184ae8a154f94a4ef3481de0172d9f25768166134 AS rclone

FROM --platform=$BUILDPLATFORM golang:1.26.12-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd AS build
# The version comes from internal/version/VERSION (embedded); only the commit is injected.
ARG TARGETOS TARGETARCH COMMIT=unknown
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X github.com/cforqol/storageplane/internal/version.Commit=$COMMIT" \
    -o /out/storageplane-gateway ./cmd/storageplane

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/storageplane-gateway /usr/local/bin/storageplane-gateway
COPY --from=rclone /usr/local/bin/rclone /usr/local/bin/rclone
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/storageplane-gateway"]
CMD ["-listen", "127.0.0.1:8080"]
