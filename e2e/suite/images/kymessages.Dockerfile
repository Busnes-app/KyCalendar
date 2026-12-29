# kye2e/kymessages:<sha>: KyMessages at a pinned commit, built with the kye2e tag. Never pushed.
# Git holds no WebAssembly, so the web app is built here: the stages are those of the app's own Dockerfile.
FROM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS src
ARG REPO
ARG SHA
ADD ${REPO}#${SHA} /src
WORKDIR /src
RUN go mod download

FROM rust:1.100.1-alpine@sha256:18f976945a72e7862f00f6aa3b3c96e4abb0db4316dbb098498b0eb1b936c915 AS rust

FROM node:26-alpine@sha256:6bd9ab43c0ec0190ca7b2d193906cb8b7edf6e7f4afa43ddeccd6452710bffb5 AS web
COPY --from=src /usr/local/go /usr/local/go
COPY --from=rust /usr/local/cargo /usr/local/cargo
COPY --from=rust /usr/local/rustup /usr/local/rustup
ENV CARGO_HOME=/usr/local/cargo RUSTUP_HOME=/usr/local/rustup PATH=/usr/local/go/bin:/usr/local/cargo/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin
RUN apk add --no-cache bash build-base
WORKDIR /app/web/crypto
COPY --from=src /src/web/crypto/rust-toolchain.toml ./
RUN cargo +1.99.0 install --locked wasm-bindgen-cli --version 0.2.130
COPY --from=src /src /app
WORKDIR /app/web
RUN npm ci
RUN npm run build

FROM src AS build
COPY --from=web /app/web/dist ./web/dist
RUN CGO_ENABLED=0 go build -trimpath -tags kye2e -o /kymessages ./cmd/server

FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
RUN apk --no-cache add ca-certificates tzdata && mkdir -p /app/data && chown 10001:10001 /app/data && chmod 700 /app/data
COPY --from=build /kymessages /app/kymessages
USER 10001:10001
ENV KY_PORT=8080 KY_HOST=0.0.0.0 KY_DATA_DIR=/app/data
ENTRYPOINT ["/app/kymessages"]
