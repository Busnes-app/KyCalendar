# kye2e/kynotes:<sha>: KyNotes at a pinned commit, built with the kye2e tag. Never pushed.
# internal/web/dist is committed without its WebAssembly module, which the app's own script builds here;
# the runtime matches the app's own image.
FROM golang:1.27.5@sha256:6db9523eb7ed8157357b9730693b4f860d7b087b22b3beda68c31f222a90f3c4 AS build
ARG REPO
ARG SHA
ADD ${REPO}#${SHA} /src
WORKDIR /src
RUN mkdir -p /data /tmp && chown 65532:65532 /data /tmp
RUN bash scripts/build-pqwasm.sh
RUN CGO_ENABLED=0 go build -trimpath -tags kye2e -o /kynotes-server ./cmd/kynotes-server

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /kynotes-server /kynotes-server
COPY --from=build --chown=nonroot:nonroot /data /data
COPY --from=build --chown=nonroot:nonroot /tmp /tmp
USER nonroot
ENTRYPOINT ["/kynotes-server"]
