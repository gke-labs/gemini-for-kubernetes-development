# syntax=docker/dockerfile:1

# Stage 1: Build the static overseer-wrap binary.
FROM --platform=$BUILDPLATFORM golang:1.27 AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN GOWORK=off go mod download

COPY pkg/ pkg/
COPY cmd/overseer-wrap/ cmd/overseer-wrap/

ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} GOWORK=off \
    go build -trimpath -ldflags="-s -w" -o /out/overseer-wrap ./cmd/overseer-wrap

# Stage 2: Extend the official AX Antigravity CLI (agy-cli) image (digest-pinned).
# AX v0.4.0 mounts ax-runner-volume read-only at /opt/ax and runs /opt/ax/ax-runner
# as PID 1, which in turn invokes `overseer-wrap` -> `/usr/local/bin/ax-launcher`.
# Note: agy-cli ships a SHA-512-verified pinned `agy` binary with auto-update disabled,
# plus git, bash, curl, jq, python3, and ca-certificates.
FROM ghcr.io/agentexecutor/agy-cli@sha256:17abf19c99b012a2e991338b574115f5d7624909117bac6636f72144adfe0928

COPY --from=builder --chmod=0755 /out/overseer-wrap /usr/local/bin/overseer-wrap

# Placeholder API key so agy selects the Gemini provider; the real key is injected
# outside the sandbox by AX Gateway (gw-agent) via replaceHeaders.
ENV GEMINI_API_KEY=placeholder \
    AGY_CLI_DISABLE_AUTO_UPDATE=true

# Ensure UID 1000 compatibility (AX runner drops privileges to UID 1000 by default).
RUN if ! id -u 1000 >/dev/null 2>&1; then \
      groupadd --gid 1000 agent && useradd --uid 1000 --gid 1000 --create-home --shell /bin/bash agent; \
    fi \
    && mkdir -p /workspace \
    && chown -R 1000:1000 /workspace

WORKDIR /workspace
