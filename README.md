# Gian-IM

Self-hosted, single-company instant messaging sync service for human employees and AI Bots collaborating in shared Channels, DMs, and 1-level Threads.

Implements the **Gian-IM v0.1 Protocol Specification** ([protocol/PROTOCOL.md](protocol/PROTOCOL.md), [protocol/schema.sql](protocol/schema.sql), [protocol/sdk-ts-contract.ts](protocol/sdk-ts-contract.ts)).

## Architecture

- **Single-Company Deployment**: One Gian-IM server corresponds to one company (`members` unifies `human` and `bot` employees).
- **MySQL 8.0 Storage**: `InnoDB` / `utf8mb4_0900_ai_ci` with embedded SQL migrations (`server/migrations/001_init.sql`) and a clean `store.Store` abstraction.
- **Ed25519 Trusted Device Auth**: Every authenticated `/v1/*` REST call and `/v1/ws` WebSocket upgrade proves device possession via Ed25519 signatures over a 6-line canonical signing string (`X-Gian-Device-Id`, `X-Gian-Timestamp`, `X-Gian-Nonce`, `X-Gian-Signature`) with ±60s clock skew checks and 120s replay protection.
- **Monotonic Event Log (`seq`)**: Append-only `events` table backing `GET /v1/events?after_seq=...` and `/v1/ws?after_seq=...` live + catch-up delivery filtered by each device's visibility set `V(D)`.
- **Local-First Outbox Replay & Offline Catch-Up**: Fully backwards-compatible with `PROTOCOL.md` v0.1 while supporting safe offline outbox flushing and long-gap reconnect reconciliation:
  - **Messages**: `POST /v1/conversations/:id/messages` enforces strict `UNIQUE (conversation_id, sender_member_id, client_msg_id)` idempotency — replaying a previously committed message returns `200 OK` with the canonical message and emits no duplicate `seq` event (mismatched payload returns `409 IDEMPOTENCY_CONFLICT`).
  - **Mutating POSTs (`Idempotency-Key`)**: `POST /v1/bots`, `POST /v1/conversations`, `POST /v1/conversations/dm`, and `POST /v1/conversations/:id/members` optionally accept an `Idempotency-Key` header (`1..128` URL-safe ASCII chars, persisted in `idempotency_keys` via `002_idempotency_keys.sql`, 7-day TTL, scoped per device/method/path). Identical retries (including concurrent outbox flushes) return `200 OK` with `X-Idempotent-Replayed: true` and the original response without duplicating records or `seq` events; payload mismatches return `409 IDEMPOTENCY_CONFLICT`. Omitting `Idempotency-Key` preserves exact default `PROTOCOL.md` behavior.
  - **Long Offline Gap Catch-Up**: On reconnect, `GET /v1/ws?after_seq=<n>` replays up to 500 missed events inline without dropping frames, signals `replay.complete` (`has_more: true` when more remain), and allows clients to page `GET /v1/events?after_seq=<through_seq>&limit=500` while buffering concurrent live WS events by `seq` for gapless, duplicate-free reconciliation.
- **Server-Only Admin Control Plane**: Enrollment code minting, device revocation, and member offboarding live exclusively on the server via `gian-im-admin` CLI and the optional embedded `/admin` web console.

## Repository Layout

```text
.
├── protocol/                  # Locked Gian-IM v0.1 contract (PROTOCOL.md, schema.sql, sdk-ts-contract.ts)
├── docker-compose.yml         # MySQL 8.0 (with healthcheck) + gian-im-server
└── server/                    # Go 1.26 module (github.com/RichToyo/Gian-IM/server)
    ├── cmd/gian-im-server/    # Main HTTP + WebSocket + optional /admin server
    ├── cmd/gian-im-admin/     # Server admin CLI sharing internal/admin.Service
    ├── migrations/            # Embedded MySQL 8.0 DDL (001_init.sql)
    └── internal/              # config, db, id, model, store, auth, ws, admin, adminweb, api
```

## Quickstart (Docker Compose)

```bash
docker compose up --build -d
curl http://localhost:8080/healthz
```

### Minting a One-Time Enrollment Code via CLI

```bash
# Enroll a new human employee
docker compose exec gian-im-server gian-im-admin enroll create \
  --new-human --handle alice --name "Alice Chen" --ttl 15m

# Add another device for an existing active human
docker compose exec gian-im-server gian-im-admin enroll create \
  --member mem_01... --ttl 15m

# Manage codes, devices, and members
docker compose exec gian-im-server gian-im-admin enroll list
docker compose exec gian-im-server gian-im-admin devices list
docker compose exec gian-im-server gian-im-admin devices revoke dev_01...
docker compose exec gian-im-server gian-im-admin members list
docker compose exec gian-im-server gian-im-admin members offboard mem_01...
```

### Enabling the Embedded `/admin` Web Console

`/admin` is disabled by default (`GIAN_IM_ADMIN_WEB_ENABLED=false`, returning `404`). To enable it:

```bash
# Generate an Argon2id password hash
go -C server run ./cmd/gian-im-admin hash-password --password 'replace-with-strong-secret'

# Start with /admin enabled (server refuses to start if hash is missing or malformed)
GIAN_IM_ADMIN_WEB_ENABLED=true \
GIAN_IM_ADMIN_PASSWORD_HASH='$argon2id$...' \
docker compose up -d
```

## Development & Tests

```bash
cd server

# Static checks & build
go vet ./...
go build ./...

# Full unit + in-process HTTP/WebSocket/Admin end-to-end suite with race detector
go test -race -v ./...

# Real MySQL 8.0 integration suite (applies migrations/001_init.sql and runs full E2E)
GIAN_IM_TEST_MYSQL_DSN='gian_im:gian_im_dev_password@tcp(127.0.0.1:3306)/gian_im_test' \
  go test -race -v ./internal/integration/...
```
