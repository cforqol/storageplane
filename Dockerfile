# syntax=docker/dockerfile:1
# rclone v1.72.1 (ADR 0006): the official image, pinned by digest. Docker Hub has no 1.72.1 tag;
# this digest of v1.72-stable is built from the v1.72.1 commit. Only its static binary is used,
# for `-rclone-bin` (the feature report and the free-space check); the gateway never runs
# `rclone serve`, a separate process does (ADR 0007).
FROM rclone/rclone:v1.72-stable@sha256:02b53fd7695153844b18fc5afa270fceb3c29a88e85b5c9be6b130ec5c698b2a AS rclone

FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS build
# The version comes from internal/version/VERSION (embedded); only the commit is injected.
ARG TARGETOS TARGETARCH COMMIT=unknown
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X github.com/cforqol/storageplane/internal/version.Commit=$COMMIT" \
    -o /out/storageplane-gateway ./cmd/storageplane

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/storageplane-gateway /usr/local/bin/storageplane-gateway
COPY --from=rclone /usr/local/bin/rclone /usr/local/bin/rclone
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/storageplane-gateway"]
CMD ["-listen", "127.0.0.1:8080"]
