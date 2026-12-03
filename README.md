# Doketfire

[![Go Version](https://img.shields.io/badge/go-1.26+-00ADD8.svg?style=flat-square&logo=go)](https://golang.org)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg?style=flat-square)](LICENSE)
[![Embedded UI](https://img.shields.io/badge/ui-Svelte_5-FF3E00.svg?style=flat-square&logo=svelte)](ui)
[![Database](https://img.shields.io/badge/storage-SQLite-003B57.svg?style=flat-square&logo=sqlite)](https://sqlite.org)

**Doketfire** is an open-source, self-hosted Backend-as-a-Service (BaaS) packaged in a **single Go binary**. It pairs an embedded SQLite database with a declarative schema, a document-oriented REST API, JWT authentication, CEL access rules, real-time SSE, local file storage, and an embedded Svelte 5 admin panel.

**Zero external dependencies**: one binary, one database file, one admin panel.

---

## Highlights

- **Single binary, pure Go**: no CGO, no external database or broker in the default build.
- **Declarative schema**: tables, fields, indexes, rules and realtime flags live in `doketfire.yaml` and are applied through versioned migrations. The panel never creates tables or columns at runtime.
- **Document API**: collection records with `filter`, `sort`, `fields`, cursor pagination, optimistic concurrency (`version`), transactional batches, counts and aggregations.
- **Auth built in**: Argon2id passwords, HS256 JWTs, rotating refresh tokens with session-family revocation, GitHub/Google OAuth, API keys, and `admin`/`superuser` roles.
- **CEL authorization**: deny-by-default rules per collection and action, applied before pagination, counting or aggregation. Column rules can hide individual fields.
- **Realtime**: transactional outbox (`_dk_changes`) plus SSE, with replay, retention and per-event authorization.
- **Local files**: checksummed uploads and metadata in `_dk_files`, with quotas and record-scoped endpoints.
- **Admin panel**: embedded at `/_/` with collections, users, sessions, files, settings, request logs, rules tester and maintenance actions.
- **Operational CLI**: `serve`, `check`, `doctor`, `healthcheck`, `superuser`, `backup` and `restore`.

---

## Quick Start

Requirements: Go 1.26+ and [Bun](https://bun.sh) to build the embedded panel.

```bash
# Build the embedded panel.
cd ui
bun install --frozen-lockfile
bun run build
cd ..

# Build the binary.
go build -o doketfire ./cmd/doketfire

# examples/blog has doketfire.yaml (schema) and config.yaml (runtime settings).
cd examples/blog
../../doketfire check -config config.yaml
../../doketfire superuser -config config.yaml -email admin@example.com -password 'a-long-password'
../../doketfire serve -config config.yaml
```

Create the first administrator with the `superuser` command above, then sign in at `http://127.0.0.1:8090/_/`.

- **Admin panel**: `http://127.0.0.1:8090/_/`
- **REST API**: `http://127.0.0.1:8090/api/`
- **Health check**: `http://127.0.0.1:8090/api/health`
- **Metrics**: `http://127.0.0.1:8090/metrics` (Prometheus format; disable with `observability.metrics: false` or `DOKET_METRICS=false`)

The binary also works without `-config`: it uses safe defaults and reads the schema from `./doketfire.yaml`.

---

## Schema

`doketfire.yaml` is the single source of truth for collections. It contains only `version`, `project` and `tables`; runtime settings belong in `config.yaml` or `DOKET_*` variables.

```yaml
version: 1
project: blog

tables:
  posts:
    fields:
      title:     { type: text, required: true, max: 200 }
      body:      { type: text }
      published: { type: boolean, default: false }

    indexes:
      - fields: [published, created_at]

    permissions:
      list:   "true"
      read:   "true"
      create: "request.auth != null"
      update: "request.auth != null && request.auth.role == 'admin'"
      delete: "request.auth != null && request.auth.role == 'admin'"

    realtime: true
```

- `id`, `created_at`, `updated_at` and `version` are system columns; do not declare them.
- Omitted or empty rules deny access by default. `"true"` makes an action public. Superusers bypass CEL rules.
- Schema changes are applied from the YAML at startup; there is no runtime DDL from the panel or API.

---

## API Usage

Log in to obtain an access token:

```bash
TOKEN=$(curl -s http://127.0.0.1:8090/api/auth/login \
  -H "Content-Type: application/json" \
  -d '{"email":"admin@example.com","password":"a-long-password"}' \
  | jq -r '.tokens.access_token')
```

Create a record:

```bash
curl -X POST http://127.0.0.1:8090/api/collections/posts/records \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"title":"Getting Started with Doketfire","published":true}'
```

Query records:

```bash
curl -G http://127.0.0.1:8090/api/collections/posts/records \
  -H "Authorization: Bearer $TOKEN" \
  --data-urlencode 'filter=published = true' \
  --data-urlencode 'sort=-created_at' \
  --data-urlencode 'limit=20'
```

List responses use `records` and an opaque cursor:

```json
{
  "records": [{ "id": "01J...", "title": "...", "published": true }],
  "next_cursor": "eyJ..."
}
```

Count and aggregate visible records:

```bash
curl -G http://127.0.0.1:8090/api/collections/posts/records/count \
  -H "Authorization: Bearer $TOKEN"

curl -G http://127.0.0.1:8090/api/collections/posts/records/aggregate \
  -H "Authorization: Bearer $TOKEN" \
  --data-urlencode 'function=count'
```

Subscribe to real-time events:

```bash
curl -N http://127.0.0.1:8090/api/realtime \
  -H "Authorization: Bearer $TOKEN" \
  -H "Accept: text/event-stream"
```

Events are written to the outbox as records change and are replayed from `Last-Event-ID` when possible:

```text
id: 1042
event: posts
data: {"seq":1042,"action":"create","collection":"posts","id":"01J...","record":{...}}
```

---

## CLI

```text
doketfire init      [directory]                  create a minimal SQLite project scaffold
doketfire serve     [-config FILE]                  run the HTTP server
doketfire check     [-config FILE]                  validate config, schema and database
doketfire doctor    [-config FILE]                  check integrity, drift, migrations, permissions and disk space
doketfire healthcheck [-url URL]                    probe a health endpoint (containers)
doketfire superuser [-config FILE] -email E -password P [-role admin|superuser]
doketfire backup    [-config FILE] [-out FILE]       write a consistent SQLite backup
doketfire restore   [-config FILE] [-in FILE]        restore a SQLite backup (server stopped)
doketfire version                                   print the binary version
doketfire help                                      print usage
```

`-config` points to an optional runtime YAML file. When omitted, Doketfire uses defaults plus `DOKET_*` environment variables.

`doketfire init my-app` creates `doketfire.yaml`, `config.yaml`, `.gitignore` and a short project README without overwriting existing files. It does not create a database or runtime data until the server starts.

---

## Configuration

`doketfire.yaml` is **schema only** and never carries runtime settings. Runtime configuration comes from three layers, in order of precedence:

1. An explicit CLI flag.
2. A `DOKET_*` environment variable.
3. The compiled default.

An optional YAML file (`-config config.yaml` or `DOKET_CONFIG`) can set the same values:

```yaml
schema_path: doketfire.yaml
server:
  addr: 127.0.0.1:8090
  cors: ["https://app.example.com"]
  trust_proxy: false
database:
  engine: sqlite
  path: ./data/app.db
  optimize_interval: 24h
auth:
  providers: ["password"]
  roles: ["anon", "user", "admin"]
storage:
  driver: local
  local_dir: ./data/files
```

Common environment variables:

| Variable | Default | Description |
| --- | --- | --- |
| `DOKET_CONFIG` | *(empty)* | Optional runtime YAML file |
| `DOKET_SCHEMA` | `doketfire.yaml` | Declarative schema path |
| `DOKET_HTTP` | `127.0.0.1:8090` | HTTP listen address |
| `DOKET_CORS` | *(empty)* | Comma-separated origins, or `*` |
| `DOKET_TRUST_PROXY` | `false` | Trust `X-Forwarded-For` behind a reverse proxy |
| `DOKET_DB_PATH` | `./data/app.db` | SQLite database file |
| `DOKET_DB_OPTIMIZE_INTERVAL` | `24h` | `PRAGMA optimize` interval; `0` disables it |
| `DOKET_STORAGE_LOCAL_DIR` | `./data/files` | Local file storage directory |
| `DOKET_AUTH_JWT_SECRET` | generated | JWT signing secret |
| `DOKET_AUTH_ACCESS_TTL` | `15m` | Access-token lifetime |
| `DOKET_AUTH_REFRESH_TTL` | `720h` | Refresh-token lifetime |
| `DOKET_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error` |
| `DOKET_METRICS` | `true` | Expose Prometheus metrics at `/metrics` |

Panel settings such as the title, CORS origins, authentication rate limit and log retention are stored in `_dk_settings` and can be edited at `/_/` under **Ajustes**.

---

## Docker

Build the image from the repo root:

```bash
docker build -t doketfire .
```

Then run it from a directory that contains your `doketfire.yaml` schema (for example `examples/blog`):

```bash
docker run -d --name doketfire \
  -p 8090:8090 \
  -v "$PWD/doketfire.yaml:/config/doketfire.yaml:ro" \
  -e DOKET_SCHEMA=/config/doketfire.yaml \
  -v doketfire_data:/data \
  doketfire
```

The container runs on a distroless, unprivileged image and stores SQLite and uploads under `/data`. Its healthcheck calls `doketfire healthcheck` against `/api/ready`, so the container is marked unhealthy when the database cannot be reached. Create an administrator inside the container:

```bash
docker exec -it doketfire doketfire superuser \
  -email admin@example.com -password 'a-long-password'
```

---

## Releases

Pushing a tag that matches `v*.*.*` runs `.github/workflows/release.yml`. GoReleaser builds Linux, macOS and Windows archives for `amd64` and `arm64`, attaches a CycloneDX SBOM per archive, writes `checksums.txt`, and signs it with keyless cosign. The GitHub release is created as a draft for review.

Verify a download set with cosign (replace the tag if needed) and the checksums:

```bash
cosign verify-blob \
  --bundle checksums.txt.sigstore.json \
  --certificate-identity 'https://github.com/doketfire/doketfire/.github/workflows/release.yml@refs/tags/v1.0.0' \
  --certificate-oidc-issuer 'https://token.actions.githubusercontent.com' \
  checksums.txt

sha256sum --check checksums.txt
```

---

## Development

```bash
# Rebuild the embedded UI (only needed after changing ui/).
cd ui
bun install --frozen-lockfile
bun run build
cd ..

# Run the Go suite.
go test ./...
go vet ./...
```

The UI build is generated into `ui/build/` and embedded into the binary; it is not committed.

---

## License

Doketfire is released under the [MIT License](LICENSE).
