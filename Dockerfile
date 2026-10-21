# syntax=docker/dockerfile:1
#
# Multi-stage build for the RateLimiter-as-a-Service API.
#
#   Stage 1 (build):   full Go toolchain, compiles a static binary.
#   Stage 2 (runtime): distroless/static -- no shell, no package manager,
#                      runs as a non-root user. Just the binary + CA certs.
#
# Build:  docker build -t ratelimiter .
# Run:    docker run -p 8080:8080 -e REDIS_ADDR=host.docker.internal:6379 ratelimiter

ARG GO_VERSION=1.25

FROM golang:${GO_VERSION}-alpine AS build
WORKDIR /src

# Download modules first, in their own layer, so editing source code
# doesn't invalidate the dependency cache.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# CGO off -> fully static binary that runs on distroless/static.
# -trimpath + -s -w strip local paths and debug info (smaller image).
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/ratelimiter ./cmd/server

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/ratelimiter /ratelimiter

ENV PORT=8080
EXPOSE 8080
USER nonroot:nonroot

# No curl/wget in distroless, so the binary checks itself (see cmd/server).
HEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 \
  CMD ["/ratelimiter", "healthcheck"]

ENTRYPOINT ["/ratelimiter"]
