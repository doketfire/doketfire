# Doketfire

[![Go](https://img.shields.io/badge/go-1.26+-00ADD8.svg?logo=go)](https://go.dev)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Database: SQLite](https://img.shields.io/badge/database-SQLite-003B57.svg?logo=sqlite)](https://sqlite.org)

Doketfire is a self-hosted backend in a single Go binary. It provides a REST API, SQLite storage, authentication, access rules, realtime events, file storage, and an admin panel.

## Features

- Declarative collections, fields, indexes, relationships, and permissions.
- JSON REST API with filtering, sorting, pagination, batch writes, id-based upsert, and relation expansion (`?expand=author_id`).
- Password and OAuth2/OIDC authentication (GitHub, Google, or any provider declared in config), JWTs, API keys, anonymous sign-in, Firebase-style custom tokens for trusted backends, password reset / email verification over SMTP (standard library only; disabled until `mail:` is configured), and self-service session listing/revocation.
- CEL access rules and server-sent realtime events with per-subscription filters (`posts?filter=published = true`).
- Outbound webhooks over the same transactional outbox: HMAC-signed, retried with backoff, filtered by collection and action.
- Scheduled jobs from config (`jobs:`): single-statement SQL or a webhook ping on an interval, with no overlapping runs.
- Superuser SQL console (`POST /api/admin/sql`) for inspection and repairs the REST surface cannot express.
- Local file uploads and an embedded admin panel at `/_/`.
- Add fields from the admin panel and apply them without restarting. The panel updates the configured schema YAML, so the server needs write access to that file.
- SQLite is the supported database engine. Doketfire currently runs as a single server instance.

## Quick start

Requirements: Go 1.26+ and [Bun](https://bun.sh) to build the admin panel.

```sh
cd ui
bun install --frozen-lockfile
bun run build
cd ..

go build -o doketfire ./cmd/doketfire
cd examples/blog
../../doketfire check -config config.yaml
../../doketfire superuser -config config.yaml \
  -email admin@example.com -password 'replace-with-a-long-password'
../../doketfire serve -config config.yaml
```

Open the panel at <http://127.0.0.1:8090/_/>. The API is at `http://127.0.0.1:8090/api/`; readiness is at `/api/ready`.

## Schema

`doketfire.yaml` defines tables and fields. Runtime settings belong in `config.yaml` or `DOKET_*` environment variables.

```yaml
version: 1
project: blog

tables:
  posts:
    fields:
      title:
        type: text
        required: true
      published:
        type: boolean
        default: false
    indexes:
      - fields: [published, created_at]
    permissions:
      list: "true"
      read: "true"
      create: "request.auth != null"
    realtime: true
```

Supported field types include `text`, `integer`, `real`, `boolean`, `timestamp`, `uuid`, `enum`, `json`, and `blob`. Doketfire adds `id`, `created_at`, `updated_at`, and `version` automatically.

New fields can also be added from **Collections** in the admin panel. Safe additive changes apply live; destructive schema changes are rejected. Required fields need a default that can be used for existing records.

## API

Log in to get an access token:

```sh
curl -s http://127.0.0.1:8090/api/auth/login \
  -H 'Content-Type: application/json' \
  -d '{"email":"admin@example.com","password":"your-password"}'
```

Create and query records with that token:

```sh
curl http://127.0.0.1:8090/api/collections/posts/records \
  -H 'Authorization: Bearer YOUR_ACCESS_TOKEN' \
  -H 'Content-Type: application/json' \
  -d '{"title":"Hello","published":true}'

curl -G http://127.0.0.1:8090/api/collections/posts/records \
  -H 'Authorization: Bearer YOUR_ACCESS_TOKEN' \
  --data-urlencode 'filter=published = true' \
  --data-urlencode 'sort=-created_at'
```

Expand relations (foreign keys stay untouched; related records land under an `expand` object and still pass the target collection's read rules):

```sh
curl -G http://127.0.0.1:8090/api/collections/posts/records \
  -H 'Authorization: Bearer YOUR_ACCESS_TOKEN' \
  --data-urlencode 'expand=author_id'
```

Guest sessions and backend-minted custom tokens (Firebase-style):

```sh
# Anonymous guest account (no email/password)
curl -s http://127.0.0.1:8090/api/auth/anonymous -X POST

# Admin or API-key callers mint a custom token; the client exchanges it once.
# Custom claims propagate to the access token as request.auth.claims in CEL rules.
curl -s http://127.0.0.1:8090/api/auth/custom-token \
  -H 'Authorization: Bearer ADMIN_OR_API_KEY' -H 'Content-Type: application/json' \
  -d '{"uid":"external-123","claims":{"tenant":"acme"}}'
curl -s http://127.0.0.1:8090/api/auth/custom-token/exchange \
  -H 'Content-Type: application/json' -d '{"token":"CUSTOM_TOKEN"}'
```

Realtime subscriptions use SSE at `/api/realtime`. Prometheus metrics are exposed at `/metrics`.

## Configuration

Example `config.yaml`:

```yaml
schema_path: doketfire.yaml
server:
  addr: 127.0.0.1:8090
database:
  engine: sqlite
  path: ./data/app.db
storage:
  driver: local
  local_dir: ./data/files
webhooks:
  - name: crm
    url: https://example.com/hook
    collections: [posts]
    actions: [create, update]
    secret_env: DOKET_WEBHOOK_CRM_SECRET
jobs:
  - name: nightly-optimize
    every: 24h
    sql: "PRAGMA optimize"
mail:
  host: smtp.example.com
  port: 587
  username: doketfire
  password_env: SMTP_PASSWORD
  from: no-reply@example.com
  app_url: https://app.example.com
```

Environment variables override YAML settings. Common options:

| Variable | Purpose |
| --- | --- |
| `DOKET_CONFIG` | Runtime config file |
| `DOKET_SCHEMA` | Schema file |
| `DOKET_HTTP` | Listen address |
| `DOKET_DB_PATH` | SQLite database file |
| `DOKET_AUTH_JWT_SECRET` | JWT signing secret |

## Docker

Build from the repository root:

```sh
docker build -t doketfire .
```

Run with a persistent data volume and a read-only schema file:

```sh
docker run -d --name doketfire -p 8090:8090 \
  -v "$PWD/doketfire.yaml:/config/doketfire.yaml:ro" \
  -e DOKET_SCHEMA=/config/doketfire.yaml \
  -v doketfire_data:/data \
  doketfire
```

If you want to add fields from the admin panel, mount the schema file as writable.

## Production checklist

- **Signing secret:** set `DOKET_AUTH_JWT_SECRET` (32+ bytes) or keep the data volume persistent — the server stores a generated `jwt.secret` (0600) next to the database and reuses it on every start. Never commit it.
- **TLS:** terminate HTTPS with `server.tls.mode: acme` (domain required) or `manual` (cert/key paths), or put the server behind a trusted reverse proxy.
- **Backups:** schedule `doketfire backup` (daily) and test `restore` periodically; the consistent snapshot includes the database and stored files.
- **Health:** probe `/api/ready` (liveness of DB + schema) and `/api/health` from your orchestrator; `/metrics` exposes Prometheus counters. The Docker image already wires `HEALTHCHECK` to those endpoints.
- **Single instance:** SQLite means one server process per database file. Do not run replicas against the same file.
- **Upgrades:** run `doketfire check` after changing the schema, and `doketfire doctor` when something looks off. Additive schema changes apply live; destructive ones are rejected.

## Commands

```text
doketfire init [directory]
doketfire serve [-config FILE]
doketfire check [-config FILE]
doketfire doctor [-config FILE]
doketfire superuser [-config FILE] -email EMAIL -password PASSWORD
doketfire backup [-config FILE] [-out FILE]
doketfire restore [-config FILE] [-in FILE]
doketfire rollback [-config FILE] -to VERSION
doketfire healthcheck [-url URL]
```

## Development

```sh
cd ui && bun install --frozen-lockfile && bun run build
cd ..
go test ./...
go vet ./...
```

## License

[MIT](LICENSE)
