FROM golang:1.26-alpine AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/norisk ./cmd/norisk

FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata \
    && adduser -D -H -u 10001 norisk \
    && mkdir -p -m 0750 /data \
    && chown norisk:norisk /data

COPY --from=builder /out/norisk /usr/local/bin/norisk

USER norisk

VOLUME ["/data"]

ENV NORISK_ADDR=:8080 \
    NORISK_DB_PATH=/data/norisk.db

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD wget -q -T 2 -O /dev/null "http://127.0.0.1:${NORISK_ADDR##*:}/healthz" || exit 1

ENTRYPOINT ["/usr/local/bin/norisk"]
