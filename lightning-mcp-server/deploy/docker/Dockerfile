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
