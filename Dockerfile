ARG GO_VERSION=1.27.4
FROM ghcr.io/betterleaks/betterleaks:v1.10.1@sha256:f345c1ac502abc51ec334c3d815ad18a79fb1509555fc4496b2cb88e760681b3 AS scanner
FROM golang:${GO_VERSION}-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -o /out/github-archive ./cmd/github-archive && \
    CGO_ENABLED=0 go build -mod=readonly -trimpath -o /out/github-archive-panel ./cmd/github-archive-panel

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates git && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/github-archive /usr/local/bin/github-archive
COPY --from=build /out/github-archive-panel /usr/local/bin/github-archive-panel
COPY --from=scanner /usr/bin/betterleaks /usr/local/bin/betterleaks
WORKDIR /workspace
CMD ["github-archive", "-config", "/workspace/config.yaml"]
