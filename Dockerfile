# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.25-alpine AS build
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=0.1.0
WORKDIR /src
COPY go.mod go.sum ./
ENV GONOSUMDB=github.com/russianinvestments/*
RUN apk add --no-cache git && go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w -X github.com/VadimOnix/invest-daddy/internal/server.Version=${VERSION#v}" \
    -o /out/tinvest-mcp ./cmd/tinvest-mcp
RUN mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/tinvest-mcp /tinvest-mcp
COPY --from=build --chown=65532:65532 /out/data /data
# Данные (кэш, счётчики, аудит, kill switch) — примонтировать volume на /data
ENV LISTEN_ADDR=0.0.0.0:8080 \
    CACHE_DIR=/data \
    AUDIT_LOG_FILE=/data/audit.jsonl \
    KILL_SWITCH_FILE=/data/killswitch
VOLUME /data
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 CMD ["/tinvest-mcp", "-healthcheck"]
ENTRYPOINT ["/tinvest-mcp"]
