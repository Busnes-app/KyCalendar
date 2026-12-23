# kye2e/calendar-web:<sha>: the hosted web app of a pinned KyCalendar commit, as the private hosted
# build embeds it (-tags kyhosted). KyCalendar refuses to compile a server with that tag and kye2e
# together, so its own asset server for browser tests (e2e/hostedassets) serves the pages beside the
# kye2e API; front sends it everything but the API. Never pushed.
FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
ARG REPO
ARG SHA
ADD ${REPO}#${SHA} /src
WORKDIR /src
# The committed pages load a WebAssembly module Git does not hold. As in the private hosted build, it is
# built with the web build's own flags and must match the pin the pages carry.
RUN set -eu; a=web/hosted/dist/assets; name=$(grep -ohE 'calendar-[A-Za-z0-9_-]+[.]wasm' $a/*.js | sort -u); \
 pin=$(grep -ohE 'sha384-[A-Za-z0-9+/]{64}' $a/*.js | sort -u); \
 GOOS=js GOARCH=wasm CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags='-s -w -buildid=' -o "$a/$name" ./cmd/calendarwasm; \
 test "$pin" = "sha384-$(sha384sum "$a/$name" | cut -d' ' -f1 | xxd -r -p | base64 -w0)"
# It listens on loopback for the browser suite; here front reaches it over the test network.
RUN sed -i 's/"127\.0\.0\.1:5391"/":8080"/' e2e/hostedassets/main.go && grep -q 'Addr: ":8080"' e2e/hostedassets/main.go \
 && CGO_ENABLED=0 go build -trimpath -tags kyhosted -o /calendar-web ./e2e/hostedassets

FROM scratch
COPY --from=build /calendar-web /calendar-web
USER 10001:10001
ENTRYPOINT ["/calendar-web"]
