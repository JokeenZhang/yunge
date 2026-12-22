# Build stage: compile pure-Go static binary without CGO.
FROM --platform=$BUILDPLATFORM golang:1.24-alpine AS builder

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd/ ./cmd/
COPY internal/ ./internal/

ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=dev
ARG COMMIT=none
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath \
    -ldflags="-s -w -X github.com/yunge-org/yunge/internal/buildinfo.Version=${VERSION} -X github.com/yunge-org/yunge/internal/buildinfo.Commit=${COMMIT}" \
    -o /out/yunge ./cmd/yunge

# Runtime stage: minimal Alpine with libwebp-tools and non-root user (UID 1000).
FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata libwebp-tools \
    && addgroup -g 1000 -S yunge \
    && adduser -u 1000 -S -G yunge -H -s /sbin/nologin yunge \
    && mkdir -p /data/db /data/vault \
    && chown -R 1000:1000 /data

COPY --from=builder /out/yunge /usr/local/bin/yunge

USER 1000:1000
EXPOSE 8080

ENV YUNGE_LISTEN_ADDR=:8080 \
    YUNGE_DB_DIR=/data/db \
    YUNGE_DATA_DIR=/data/vault \
    YUNGE_WORKERS=2 \
    GOMEMLIMIT=384MiB \
    GOGC=50

ENTRYPOINT ["/usr/local/bin/yunge"]
CMD ["serve"]
