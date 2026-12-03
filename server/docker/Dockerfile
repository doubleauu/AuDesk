# syntax=docker/dockerfile:1

FROM golang:1.27-alpine AS builder
WORKDIR /src

COPY go.mod go.sum ./
COPY third_party ./third_party
RUN go mod download

COPY protocol ./protocol
COPY transport ./transport
COPY server ./server

ARG AUDESK_GIT_REV=dev
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w -X main.buildRev=${AUDESK_GIT_REV}" -o /out/audesk-server ./server/cmd/audesk-server

FROM alpine:3.21
ARG AUDESK_GIT_REV=dev
LABEL org.opencontainers.image.revision=$AUDESK_GIT_REV
RUN apk add --no-cache ca-certificates tzdata && \
    addgroup -g 10001 audesk && \
    adduser -D -H -u 10001 -G audesk audesk && \
    mkdir -p /data && chown 10001:10001 /data

COPY --from=builder /out/audesk-server /usr/local/bin/audesk-server

USER 10001:10001
VOLUME ["/data"]

EXPOSE 8080/tcp
EXPOSE 3478/udp
EXPOSE 3479/udp

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD ["/usr/local/bin/audesk-server", "-healthcheck"]

ENTRYPOINT ["/usr/local/bin/audesk-server"]
