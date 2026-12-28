# ghcr.io/unleashtheagents/uta — the uta CLI with the tools its native agent
# loop shells out to (sh, git, curl). Pure Go, CGO_ENABLED=0, so the runtime
# image is Alpine plus the static binary running as non-root user `uta`.
#
#   docker run --rm -it -e NEBIUS_API_KEY -v "$PWD":/work ghcr.io/unleashtheagents/uta run -g "summarize this repo"
FROM golang:1.26-alpine AS build
ARG VERSION=dev
ARG COMMIT=unknown
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X github.com/unleashtheagents/uta/internal/version.Version=${VERSION} -X github.com/unleashtheagents/uta/internal/version.Commit=${COMMIT}" \
    -o /out/uta ./cmd/uta

FROM alpine:3.21

LABEL org.opencontainers.image.title="uta" \
      org.opencontainers.image.description="Local-first multi-agent orchestration CLI and Web Control Plane" \
      org.opencontainers.image.source="https://github.com/unleashtheagents/uta" \
      org.opencontainers.image.url="https://unleashtheagents.ai" \
      org.opencontainers.image.licenses="MIT"

RUN apk add --no-cache ca-certificates git curl bash \
    && adduser -D -u 10001 uta \
    && mkdir -p /work /uta-home \
    && chown -R uta:uta /work /uta-home

COPY --from=build /out/uta /usr/local/bin/uta

WORKDIR /work
ENV UTA_HOME=/uta-home
VOLUME ["/uta-home"]
USER uta

# Lightweight binary liveness check (mode-agnostic: works for one-shot CLI and
# long-running `uta serve --web` / `--mcp-http` containers without hardcoding ports).
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD ["uta", "--version"]

ENTRYPOINT ["uta"]
CMD ["--help"]
