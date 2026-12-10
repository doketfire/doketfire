# syntax=docker/dockerfile:1

FROM oven/bun:1.4.4-alpine AS ui
WORKDIR /src/ui
COPY ui/package.json ui/bun.lock ./
RUN bun install --frozen-lockfile
COPY ui/ ./
RUN bun run build

FROM golang:1.27.4-alpine AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
COPY --from=ui /src/ui/build ./ui/build
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X main.version=${VERSION}" \
    -o /out/doketfire ./cmd/doketfire \
    && mkdir -p /out/data \
    && touch /out/data/.keep

# Distroless has no shell or wget; the binary itself implements the
# healthcheck subcommand. Static-debian12 ships CA certificates, and the
# binary embeds tzdata via the time/tzdata import.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build --chown=65532:65532 /out/doketfire /usr/local/bin/doketfire
COPY --from=build --chown=65532:65532 /out/data /data
USER 65532:65532
WORKDIR /data
ENV DOKET_HTTP=0.0.0.0:8090 \
    DOKET_SCHEMA=/data/doketfire.yaml \
    DOKET_DB_PATH=/data/app.db \
    DOKET_STORAGE_LOCAL_DIR=/data/files
VOLUME ["/data"]
EXPOSE 8090

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD ["/usr/local/bin/doketfire", "healthcheck", "-url", "http://127.0.0.1:8090/api/ready"]

ENTRYPOINT ["/usr/local/bin/doketfire"]
CMD ["serve"]
