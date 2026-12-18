# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.27 AS builder

WORKDIR /src
COPY go.mod go.sum ./
RUN GOWORK=off go mod download

COPY pkg/ pkg/
COPY cmd/overseer-ax/ cmd/overseer-ax/

ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} GOWORK=off \
    go build -trimpath -ldflags="-s -w" -o /out/overseer-ax ./cmd/overseer-ax

FROM debian:bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates \
        git \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --uid 1000 --create-home --shell /usr/sbin/nologin overseer

COPY --from=builder --chmod=0755 /out/overseer-ax /usr/local/bin/overseer-ax

USER 1000:1000
EXPOSE 8090
ENTRYPOINT ["/usr/local/bin/overseer-ax"]
