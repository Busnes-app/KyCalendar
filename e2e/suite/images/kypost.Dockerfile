# check=skip=InvalidDefaultArgInFrom
# The harness must supply RELEASE_SHA256 from the local OCI export for each build.
# The release image keeps its entrypoint and supervisord config. Only kypost-server is replaced
# with a -tags kye2e build of the same pinned commit. Never pushed.
ARG RELEASE_SHA256
FROM golang:1.27.5@sha256:69a66737734b5ce5a8fd0d5f4a6f2cfa052d4c5771d9617947b0603680551deb AS build
ARG REPO
ARG SHA
ADD ${REPO}#${SHA} /src
WORKDIR /src/backend
RUN CGO_ENABLED=0 go build -trimpath -tags kye2e -o /kypost-server ./cmd/main.go

FROM release@sha256:${RELEASE_SHA256}
COPY --from=build /kypost-server /usr/local/bin/kypost-server
