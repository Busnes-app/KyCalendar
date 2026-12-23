# kye2e/kydrive:<sha>: KyDrive at a pinned commit, built with the kye2e tag. Never pushed.
# Its web app is not in Git: the stages are those of the app's own Dockerfile.
FROM golang:1.27.4-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS src
ARG REPO
ARG SHA
ADD ${REPO}#${SHA} /src
WORKDIR /src
RUN go mod download && GOOS=js GOARCH=wasm CGO_ENABLED=0 go build -buildvcs=false -trimpath -ldflags="-s -w" -o web/vault.wasm ./cmd/vault-browser \
 && cmp web/src/vault/wasm_exec.js "$(go env GOROOT)/lib/wasm/wasm_exec.js"

FROM node:26.15.0-alpine@sha256:df75aada7d777a1df91caffb68473c444bd6c9704280d878e6d66b4f638a58d3 AS web
WORKDIR /app/web
COPY --from=src /src/web/package.json /src/web/package-lock.json ./
RUN npm ci
COPY --from=src /src/web/ ./
RUN npm run build

FROM src AS build
COPY --from=web /app/web/dist ./web/dist
RUN CGO_ENABLED=0 go build -trimpath -tags kye2e -o /kydrive-server ./cmd/server

FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
RUN apk --no-cache add ca-certificates tzdata && install -d -o 1000 -g 1000 -m 700 /app/data /app/backups
COPY --from=build /kydrive-server /app/kydrive-server
WORKDIR /app
USER 1000:1000
ENV KY_PORT=8080 KY_HOST=0.0.0.0 KY_DATA_DIR=/app/data
ENTRYPOINT ["/app/kydrive-server"]
