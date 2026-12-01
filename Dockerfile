# Multi-stage build for kydrive-server

# Stage 1: Build React PWA Frontend
FROM node:26.13.1-alpine@sha256:6bd9ab43c0ec0190ca7b2d193906cb8b7edf6e7f4afa43ddeccd6452710bffb5 AS frontend-builder
WORKDIR /app/web
COPY web/package*.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

# Stage 2: Build Go Standalone Binary
FROM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS go-base
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download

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
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
    -ldflags="-s -w -X github.com/Busnes-app/kydrive-server/internal/appversion.release=${VERSION}" \
    -o kydrive-server ./cmd/server

# Stage 3: Minimal Production Container
FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
RUN apk --no-cache add ca-certificates tzdata restic
ARG SOURCE_REVISION=unknown
ARG SOURCE_URL=https://github.com/Busnes-app/kydrive-server
LABEL org.opencontainers.image.source=$SOURCE_URL \
      org.opencontainers.image.revision=$SOURCE_REVISION \
      org.opencontainers.image.licenses=MIT
WORKDIR /app
# --chown at copy time: a later chown -R would store a second copy of these files.
COPY --from=backend-builder --chown=1000:1000 /app/kydrive-server /app/kydrive-server
COPY --from=frontend-builder --chown=1000:1000 /app/web/dist-fonts /app/excalidraw-fonts
# /app/backups is the optional mount for sealed local capsules; KY_BACKUP_DIR is set by the
# operator (compose does), so an image run bare keeps no local copies.
RUN mkdir -p /app/data /app/backups /app/bulk && chown 1000:1000 /app /app/data /app/backups /app/bulk
USER 1000:1000

ENV KY_PORT=8080
ENV KY_HOST=0.0.0.0
ENV KY_DATA_DIR=/app/data
ENV KY_EXCALIDRAW_FONTS_DIR=/app/excalidraw-fonts

EXPOSE 8080
VOLUME ["/app/data", "/app/backups"]

ENTRYPOINT ["/app/kydrive-server"]
