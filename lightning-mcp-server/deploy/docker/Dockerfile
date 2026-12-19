# syntax=docker/dockerfile:1
# lnops image: one binary for serve / collect / execute / notify.
# Build context is the lightning-mcp-server directory (see compose.yaml).

FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" \
      -o /out/lightning-mcp-server .

# charge-lnd image for the fee policy runs (IMPL 17): the lnops binary plus
# a pinned charge-lnd. Built with `target: feepolicy` in compose.
FROM python:3.13-slim AS feepolicy
ARG CHARGE_LND_VERSION=v0.3.2
ADD https://github.com/accumulator/charge-lnd/archive/refs/tags/${CHARGE_LND_VERSION}.tar.gz /tmp/charge-lnd.tar.gz
RUN mkdir /tmp/charge-lnd \
 && tar -xzf /tmp/charge-lnd.tar.gz -C /tmp/charge-lnd --strip-components=1 \
 && pip install --no-cache-dir -r /tmp/charge-lnd/requirements.txt /tmp/charge-lnd \
 && rm -rf /tmp/charge-lnd /tmp/charge-lnd.tar.gz \
 && mkdir -p /opt/lnops
COPY --from=build /out/lightning-mcp-server /usr/local/bin/lightning-mcp-server
COPY deploy/docker/lnops.sh /usr/local/bin/lnops
COPY deploy/docker/every.sh /usr/local/bin/every
RUN chmod 0755 /usr/local/bin/lnops /usr/local/bin/every
USER 10001:10001
CMD ["lnops"]

# Default image (last stage): serve / collect / execute / notify.
FROM alpine:3.21
# tzdata: the daily derivation runs at a local hour (TZ in compose).
# sqlite: for read-only inspection with `docker compose exec`.
RUN apk add --no-cache ca-certificates tzdata sqlite \
 && mkdir -p /opt/lnops
COPY --from=build /out/lightning-mcp-server /usr/local/bin/lightning-mcp-server
COPY deploy/docker/lnops.sh /usr/local/bin/lnops
COPY deploy/docker/every.sh /usr/local/bin/every
RUN chmod 0755 /usr/local/bin/lnops /usr/local/bin/every
USER 10001:10001
CMD ["lnops"]
