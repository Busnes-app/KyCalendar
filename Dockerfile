# Multi-stage build for kycalendar. The web UI is the committed web/dist that CI rebuilds and
# diff-checks, so the image embeds exactly the verified bundle; there is no frontend stage.
# Base images are pinned by digest; Dependabot (docker ecosystem) proposes the bumps.

# The builder runs on the build host and cross-compiles, so an arm64 image needs no emulation.
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS backend-builder
ARG TARGETOS=linux TARGETARCH
ENV GOOS=$TARGETOS GOARCH=$TARGETARCH
WORKDIR /app
# The volumes' mount points; the runtime image has no shell to make them with.
RUN mkdir -p /out/data /out/backups && chmod 700 /out/data /out/backups
COPY go.mod go.sum ./
# go.mod replaces go-webdav with this vendored fork; it must exist before download.
COPY third_party/ ./third_party/
RUN go mod download
COPY . ./
# The release without its "v", X.Y.Z or X.Y.Z.N (the release workflow, ci.yml and
# `make docker-build` pass it); left empty, the binary reports internal/appversion/VERSION. Declared after the copy so a new version reuses the
# download layer.
# -trimpath keeps the build directory out of the binary, so the same commit, Go version and
# VERSION give the same bytes wherever it is built (docs/VERIFYING-RELEASES.md).
ARG VERSION=
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X github.com/Busnes-app/kycalendar/internal/appversion.release=${VERSION}" -o kycalendar ./cmd/server

# Distroless static: CA certificates, tzdata, no shell, no package manager. The server runs
# no external program.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
# /app and the binary are root's (0755), as before. WORKDIR comes after the copies: it would
# make /app as the base image's user, 65532.
COPY --from=backend-builder /app/kycalendar /app/kycalendar
# /app/backups is the optional mount for sealed local capsules; KYCALENDAR_BACKUP_DIR is set
# by the operator (compose does), so an image run bare keeps no local copies.
# UID/GID 10001 owns both (mode 700); a bind-mounted host directory must be owned by it too (README).
COPY --from=backend-builder --chown=10001:10001 /out/ /app/
WORKDIR /app
USER 10001:10001

ENV KY_PORT=8080
# A container must listen on every interface; publish the port on loopback (compose does).
ENV KY_HOST=0.0.0.0
ENV KY_DATA_DIR=/app/data

EXPOSE 8080
VOLUME ["/app/data", "/app/backups"]

HEALTHCHECK CMD ["/app/kycalendar", "healthcheck"]
ENTRYPOINT ["/app/kycalendar"]
