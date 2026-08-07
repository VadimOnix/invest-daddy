# syntax=docker/dockerfile:1
FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
ENV GOPRIVATE=github.com/russianinvestments/*
RUN apk add --no-cache git && go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/tinvest-mcp ./cmd/tinvest-mcp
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
ENTRYPOINT ["/tinvest-mcp"]
