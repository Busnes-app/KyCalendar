# kye2e/kycalendar:<sha>: KyCalendar at a pinned commit, built with the kye2e tag. Never pushed.
FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build
ARG REPO
ARG SHA
ADD ${REPO}#${SHA} /src
WORKDIR /src
RUN CGO_ENABLED=0 go build -trimpath -tags kye2e -o /kycalendar ./cmd/server

FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf
RUN apk --no-cache add ca-certificates && mkdir -p /app/data && chown 10001:10001 /app/data && chmod 700 /app/data
COPY --from=build /kycalendar /app/kycalendar
USER 10001:10001
ENV KY_PORT=8080 KY_HOST=0.0.0.0 KY_DATA_DIR=/app/data
ENTRYPOINT ["/app/kycalendar"]
