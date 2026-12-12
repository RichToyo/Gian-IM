# Gian-IM

Self-hosted, single-company instant messaging sync service and **Local-First Dual-Channel** TypeScript SDK (`@gian/im-client`) for human employees and AI Bots collaborating in shared Channels, DMs, and 1-level Threads.

Implements the **Gian-IM v0.1 Protocol Specification** ([protocol/PROTOCOL.md](protocol/PROTOCOL.md), [protocol/schema.sql](protocol/schema.sql), [protocol/sdk-ts-contract.ts](protocol/sdk-ts-contract.ts)).

## Architecture

### Go IM Server (`server/`)
- **Single-Company Deployment**: One Gian-IM server corresponds to one company (`members` unifies `human` and `bot` employees).
- **MySQL 8.0 Storage**: `InnoDB` / `utf8mb4_0900_ai_ci` with embedded SQL migrations (`server/migrations/001_init.sql`, `002_idempotency_keys.sql`) behind a clean `store.Store` abstraction (plus optional `GIAN_IM_STORE=memory` non-persistent mode for fast local/E2E testing).
- **Ed25519 Trusted Device Auth**: Every authenticated `/v1/*` REST call and `/v1/ws` WebSocket upgrade proves device possession via Ed25519 signatures over a 6-line `gian-im-v1` canonical signing string (`X-Gian-Device-Id`, `X-Gian-Timestamp`, `X-Gian-Nonce`, `X-Gian-Signature`) with ±60s clock skew checks and 120s replay protection.
- **Monotonic Event Log (`seq`)**: Append-only `events` table backing `GET /v1/events?after_seq=...` and `/v1/ws?after_seq=...` live + catch-up delivery filtered by each device's visibility set `V(D)`.
- **Local-First Outbox Replay & Offline Catch-Up**: Fully backwards-compatible with `PROTOCOL.md` v0.1 while supporting safe offline outbox flushing and long-gap reconnect reconciliation:
  - **Messages**: `POST /v1/conversations/:id/messages` enforces strict `UNIQUE (conversation_id, sender_member_id, client_msg_id)` idempotency — replaying a previously committed message returns `200 OK` with the canonical message and emits no duplicate `seq` event (mismatched payload returns `409 IDEMPOTENCY_CONFLICT`).
  - **Mutating POSTs (`Idempotency-Key`)**: `POST /v1/bots`, `POST /v1/conversations`, `POST /v1/conversations/dm`, and `POST /v1/conversations/:id/members` optionally accept an `Idempotency-Key` header (`1..128` URL-safe ASCII chars, persisted in `idempotency_keys` via `002_idempotency_keys.sql`, 7-day TTL, scoped per device/method/path). Identical retries return `200 OK` with `X-Idempotent-Replayed: true` and the original response without duplicating records or `seq` events; payload mismatches return `409 IDEMPOTENCY_CONFLICT`.
  - **Long Offline Gap Catch-Up**: On reconnect, `GET /v1/ws?after_seq=<n>` replays up to 500 missed events inline without dropping frames, signals `replay.complete` (`has_more: true` when more remain), and lets clients page `GET /v1/events?after_seq=<through_seq>&limit=500` while buffering concurrent live WS events by `seq` for gapless, duplicate-free reconciliation.
- **Server-Only Admin Control Plane**: Enrollment code minting, device revocation, and member offboarding live exclusively on the server via `gian-im-admin` CLI and the optional embedded `/admin` web console.

### Headless TypeScript SDK & Local-First Dual-Channel Engine (`sdk/ts/`, `@gian/im-client`)
Strictly **zero UI** and **zero external runtime dependencies** (built on Node.js native `crypto`, `fetch`, and a zero-dependency RFC 6455 WebSocket transport).

1. **Wire Client (`RemoteImClient` / `createGianImClient`)**:
   - Implements the full `GianImClient` contract from [protocol/sdk-ts-contract.ts](protocol/sdk-ts-contract.ts): Ed25519 keypair generation & `gian-im-v1` signing, all 17 REST endpoints (with optional `Idempotency-Key` support), `/v1/ws` lifecycle (`hello`, `after_seq` inline replay, `replay.complete` + `has_more` HTTP catch-up paging, ping/pong heartbeat & timeout, exponential backoff reconnect with jitter, and fatal `4001` `auth_failed` handling), plus Bot wake / self-echo avoidance / bounded hop-guard helpers (`evaluateBotWake`, `BotLoopGuard`).
2. **Local-First Dual-Channel Layer**:
   - **Local Channel (`LocalImHub`)**: Embedded in-process event bus + optional local loopback WebSocket server (`ws://127.0.0.1:<port>/local-im` with `LocalImHubClient`) so local UI and local Bots communicate directly and persist locally first with zero external network dependency.
   - **Pluggable Persistence (`LocalStore` + `MemoryLocalStore`)**: Async storage interface for members (tagged with `locality: 'local' | 'remote'`), conversations, messages (with `syncState: 'local_only' | 'pending_sync' | 'synced' | 'failed'`), read cursors, local-to-remote ID reconciliation, and a FIFO Sync Outbox. Gian Host can back `LocalStore` with SQLite while tests and embedded scripts use `MemoryLocalStore`.
   - **Remote Channel Bridge (`RemoteSyncBridge`)**: Flushes the local Outbox idempotently (`client_msg_id` + `Idempotency-Key`) when the Go server is online, reconciles local IDs to canonical server IDs, and merges `/v1/ws` + `after_seq` remote events into `LocalStore` with deduplication by `client_msg_id`.
   - **Location-Aware Routing (`LocalFirstImClient`)**:
     - **Local recipients**: Persisted to `LocalStore` and delivered/woken via `LocalImHub` immediately — works 100% offline or in zero-server local-only mode. When a Remote Server is configured, mutations are asynchronously queued in the Outbox.
     - **Remote recipients**: Persisted locally first (`syncState: 'pending_sync'`) and synced via the Remote Channel; when offline, stays queued in Outbox without ever blocking local chats.
     - **Mixed group channels**: Persists locally, immediately wakes local `@mention` Bots via `LocalImHub`, and syncs to the Go server to wake remote `@mention` Bots on their host devices.

## Repository Layout

```text
.
├── protocol/                  # Locked Gian-IM v0.1 contract (PROTOCOL.md, schema.sql, sdk-ts-contract.ts)
├── docker-compose.yml         # MySQL 8.0 (with healthcheck) + gian-im-server
├── server/                    # Go 1.26 module (github.com/RichToyo/Gian-IM/server)
│   ├── cmd/gian-im-server/    # Main HTTP + WebSocket + optional /admin server
│   ├── cmd/gian-im-admin/     # Server admin CLI sharing internal/admin.Service
│   ├── migrations/            # Embedded MySQL 8.0 DDL (001_init.sql, 002_idempotency_keys.sql)
│   └── internal/              # config, db, id, model, store, auth, ws, admin, adminweb, api
└── sdk/ts/                    # Headless TypeScript SDK (@gian/im-client, zero runtime dependencies)
    ├── src/                   # contract, crypto, ws-transport, stores, bot-router, remote-client,
    │                          # local-store, local-hub, sync-bridge, local-first-client, index
    └── test/                  # TS unit tests + real cross-language Go<->TS E2E test suite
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

### Using `@gian/im-client` (Local-First Dual-Channel SDK)

```ts
import {
  LocalFirstImClient,
  MemoryKeyStore,
  RemoteImClient,
} from '@gian/im-client';

// Optional Remote Channel (omit `remoteClient` for zero-server local-only mode)
const remoteClient = new RemoteImClient({
  serverUrl: 'https://im.company.internal',
  keyStore: new MemoryKeyStore(),
});

const im = new LocalFirstImClient({
  owner: {
    memberId: 'local_owner_alice',
    handle: 'alice',
    displayName: 'Alice Chen',
    hostLabel: 'Alice MacBook',
  },
  remoteClient,
  localWsServer: { host: '127.0.0.1', port: 0 }, // optional local WS bus
});

await im.start(); // Always succeeds even if the remote server is offline

const bot = await im.onboardLocalBot({ handle: 'helper', display_name: 'Local Helper' });
const { conversation } = await im.getOrCreateDm({ peer_member_id: bot.id });

im.on('bot.wake', async ({ decision }) => {
  await im.sendMessage(decision.conversation.id, {
    body: `Reply to: ${decision.message.body}`,
    as_bot_id: decision.bot.id,
  });
});

// Persists to LocalStore & wakes local Bot immediately; queues for remote sync in Outbox
await im.sendMessage(conversation.id, { body: 'Hello from local-first Gian-IM!' });
```

## Development & Tests

### Go Server (`server/`)

```bash
cd server

# Static checks & build
go vet ./...
go build ./...

# Full unit + in-process HTTP/WebSocket/Admin end-to-end suite with race detector
go test -race -v ./...

# Real MySQL 8.0 integration suite (applies migrations/001_init.sql & 002_idempotency_keys.sql)
GIAN_IM_TEST_MYSQL_DSN='gian_im:gian_im_dev_password@tcp(127.0.0.1:3306)/gian_im_test' \
  go test -race -v ./internal/integration/...
```

### TypeScript SDK & Real Go↔TS E2E (`sdk/ts/`)

```bash
cd sdk/ts
npm install

# Strict typecheck & production build (emits dist/*.js + dist/*.d.ts)
npm run typecheck
npm run build

# TS unit tests (Ed25519 signing, WS catch-up/reconnect/4001, Local-First Dual-Channel routing)
npm run test:unit

# Real Cross-Language Go<->TS E2E (compiles & spawns real gian-im-server in memory mode)
npm run test:e2e

# Run all TS unit + Go<->TS E2E suites
npm test
```
