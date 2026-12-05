# Multi-stage build for kydrive-server

# Go builders run on the build host and cross-compile.
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS go-base
ARG TARGETOS=linux
ARG TARGETARCH
ENV GOOS=$TARGETOS GOARCH=$TARGETARCH
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download

# The browser vault adapter, an asset of the web bundle. WebAssembly is the same for every
# image platform. The committed wasm_exec.js glue must be this Go's own copy.
FROM go-base AS vault-wasm-builder
COPY cmd/vault-browser/ ./cmd/vault-browser/
COPY internal/ ./internal/
COPY pkg/ ./pkg/
COPY web/src/vault/wasm_exec.js ./wasm_exec.js
RUN GOOS=js GOARCH=wasm CGO_ENABLED=0 go build -buildvcs=false -trimpath -ldflags="-s -w" -o vault.wasm ./cmd/vault-browser \
    && cmp wasm_exec.js "$(go env GOROOT)/lib/wasm/wasm_exec.js"

# Build the React frontend. Builders run on the build host, so an arm64 image needs no emulation.
FROM --platform=$BUILDPLATFORM node:26.13.1-alpine@sha256:6bd9ab43c0ec0190ca7b2d193906cb8b7edf6e7f4afa43ddeccd6452710bffb5 AS frontend-builder
WORKDIR /app/web
COPY web/package*.json ./
RUN npm ci
COPY web/ ./
COPY --from=vault-wasm-builder /app/vault.wasm ./vault.wasm
# ky-ui brand profile: ky (default, every public image) or krotri (the private hosted image).
ARG KY_BRAND=ky
RUN npm run build

# Export only the unsigned release manifest; the signer and its keys never run in this build.
FROM frontend-builder AS manifest-builder
ARG VERSION
ARG CHANNEL
ARG SEQUENCE
ARG MIN_SEQUENCE
ARG SOURCE_REVISION
ARG CREATED
RUN node release-assets.mjs manifest "$VERSION" "$CHANNEL" "$SEQUENCE" "$MIN_SEQUENCE" "$SOURCE_REVISION" "$CREATED" > /kyverify-release.json

FROM scratch AS web-release-manifest
COPY --from=manifest-builder /kyverify-release.json /kyverify-release.json

# Build the independent witness without importing the web client or server.
FROM go-base AS vault-witness-builder
COPY cmd/vault-witness/ ./cmd/vault-witness/
COPY internal/vault/ ./internal/vault/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o vault-witness ./cmd/vault-witness

FROM scratch AS vault-witness
COPY --from=vault-witness-builder /app/vault-witness /vault-witness
USER 1000:1000
EXPOSE 9443
ENTRYPOINT ["/vault-witness"]

FROM go-base AS backend-builder
COPY . ./
COPY --from=frontend-builder /app/web/dist ./web/dist
# Release builds pass the tag's version (X.Y.Z or X.Y.Z.N); other builds report internal/appversion/VERSION.
# -trimpath keeps the build directory out of the binary, so the same commit, Go and Node
# versions and VERSION give the same bytes wherever it is built (docs/VERIFYING-RELEASES.md).
ARG VERSION=
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags="-s -w -X github.com/Busnes-app/kydrive-server/internal/appversion.release=${VERSION}" \
    -o kydrive-server ./cmd/server

# The directories the runtime image needs; it has no shell to make them with.
FROM go-base AS dirs
RUN mkdir -p /out/app/data /out/app/backups /out/app/bulk

# Stage 3: Minimal Production Container. Distroless static: CA certificates, tzdata, no shell.
# restic, the one program the server runs, is the official static build.
FROM restic/restic:0.18.1@sha256:39d9072fb5651c80d75c7a811612eb60b4c06b32ffe87c2e9f3c7222e1797e76 AS restic

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
ARG SOURCE_REVISION=unknown
ARG SOURCE_URL=https://github.com/Busnes-app/kydrive-server
LABEL org.opencontainers.image.source=$SOURCE_URL \
      org.opencontainers.image.revision=$SOURCE_REVISION \
      org.opencontainers.image.licenses=MIT
COPY --from=restic /usr/bin/restic /usr/bin/restic
# /app/backups is the optional mount for sealed local capsules; KY_BACKUP_DIR is set by the
# operator (compose does), so an image run bare keeps no local copies.
# Owned by 1000:1000 as they are copied in: a later chown would store them twice.
COPY --from=dirs --chown=1000:1000 /out/app /app
COPY --from=backend-builder --chown=1000:1000 /app/kydrive-server /app/kydrive-server
WORKDIR /app
USER 1000:1000

ENV KY_PORT=8080
ENV KY_HOST=0.0.0.0
ENV KY_DATA_DIR=/app/data

EXPOSE 8080
VOLUME ["/app/data", "/app/backups"]

HEALTHCHECK CMD ["/app/kydrive-server", "healthcheck"]
ENTRYPOINT ["/app/kydrive-server"]
