# ============================================================================
# Multi-stage build for Go API Gateway
# Produces a minimal ~15MB scratch-based container image
# ============================================================================

# --- Build stage ---
FROM golang:1.22-alpine AS builder

RUN apk add --no-cache git ca-certificates tzdata

WORKDIR /build

# Cache dependency downloads
COPY go.mod go.sum ./
RUN go mod download

# Copy source code
COPY . .

# Build with optimizations
ARG VERSION=dev
ARG BUILD_TIME
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
    -ldflags="-s -w -X main.version=${VERSION} -X main.buildTime=${BUILD_TIME}" \
    -trimpath \
    -o /build/gateway \
    ./cmd/gateway

# --- Runtime stage ---
FROM scratch

# Import CA certs and timezone data from builder
COPY --from=builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=builder /usr/share/zoneinfo /usr/share/zoneinfo

# Copy binary
COPY --from=builder /build/gateway /gateway

# Copy default config
COPY configs/gateway.yaml /etc/gateway/gateway.yaml

# Expose ports: proxy, metrics, admin
EXPOSE 8080 9090 9091

# Health check
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD ["/gateway", "--version"]

ENTRYPOINT ["/gateway"]
CMD ["--config", "/etc/gateway/gateway.yaml"]
