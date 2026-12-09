# syntax=docker/dockerfile:1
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
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/storageplane-gateway"]
CMD ["-listen", "127.0.0.1:8080"]
