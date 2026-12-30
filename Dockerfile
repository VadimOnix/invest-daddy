# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.25-bookworm AS build
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.1.0
WORKDIR /src
COPY go.mod go.sum ./
ENV GONOSUMDB=github.com/russianinvestments/*
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w -X github.com/VadimOnix/invest-daddy/internal/server.Version=${VERSION#v}" \
    -o /out/tinvest-mcp ./cmd/tinvest-mcp \
 && CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w" -o /out/bybit-runner ./cmd/bybit-runner \
 && CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w" -o /out/bybit-bootstrap ./cmd/bybit-bootstrap
RUN mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/tinvest-mcp /tinvest-mcp
COPY --from=build /out/bybit-runner /bybit-runner
COPY --from=build /out/bybit-bootstrap /bybit-bootstrap
COPY --from=build --chown=65532:65532 /out/data /data
# Данные (кэш, счётчики, аудит, risk/paper state, kill switch) — примонтировать volume на /data
ENV LISTEN_ADDR=0.0.0.0:8080 \
    CACHE_DIR=/data \
    AUDIT_LOG_FILE=/data/audit.jsonl \
    AUTOPILOT_LOG_FILE=/data/autopilot.jsonl \
    KILL_SWITCH_FILE=/data/killswitch \
    BYBIT_AUDIT_LOG_FILE=/data/bybit_audit.jsonl \
    BYBIT_KILL_SWITCH_FILE=/data/bybit_killswitch
VOLUME /data
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 CMD ["/tinvest-mcp", "-healthcheck"]
ENTRYPOINT ["/tinvest-mcp"]
