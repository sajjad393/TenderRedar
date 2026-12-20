# syntax=docker/dockerfile:1.7
# ---------------------------------------------------------------------------
# TenderRadar backend — one image, two binaries (api, worker)
#   docker build -t tenderradar/backend .
#   docker build --target runtime-distroless -t tenderradar/backend:slim .
# ---------------------------------------------------------------------------
FROM golang:1.26-alpine AS build
WORKDIR /src

# Cache modules separately from source
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .

ARG VERSION=dev
ARG COMMIT=none
ENV CGO_ENABLED=0 GOOS=linux

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" \
      -o /out/api ./cmd/api && \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}" \
      -o /out/worker ./cmd/worker && \
    chmod +x /out/api /out/worker

# ---------------------------------------------------------------------------
# runtime — uid 1000 so dev bind mounts of ./data/storage just work
# ---------------------------------------------------------------------------
FROM alpine:3.21 AS runtime
RUN apk add --no-cache ca-certificates tzdata wget && \
    addgroup -g 1000 -S app && adduser -u 1000 -S -G app app
WORKDIR /app
COPY --from=build /out/api /app/api
COPY --from=build /out/worker /app/worker
RUN mkdir -p /var/lib/tenderradar/storage && chown -R app:app /var/lib/tenderradar /app
USER app
ENV STORAGE_ROOT=/var/lib/tenderradar/storage TZ=UTC
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/app/api", "-healthcheck"]
CMD ["/app/api"]

# ---------------------------------------------------------------------------
# runtime-distroless — hardened alternative (no shell, no package manager)
# Enable with `target: runtime-distroless`; note it cannot write to a bind
# mount owned by another uid, so the storage volume must be chowned first.
# ---------------------------------------------------------------------------
FROM gcr.io/distroless/static-debian12:nonroot AS runtime-distroless
WORKDIR /app
COPY --from=build /out/api /app/api
COPY --from=build /out/worker /app/worker
ENV STORAGE_ROOT=/var/lib/tenderradar/storage TZ=UTC
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/app/api", "-healthcheck"]
CMD ["/app/api"]
