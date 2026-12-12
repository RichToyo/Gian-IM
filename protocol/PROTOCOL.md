# Gian-IM v0.1 Protocol Specification

- **Protocol Version**: `0.1.0`
- **Status**: Implementation-Ready Contract
- **Companion Artifacts**:
  - Database DDL (MySQL 8.0+): [schema.sql](schema.sql)
  - Headless TypeScript SDK Contract (`@gian/im-client`): [sdk-ts-contract.ts](sdk-ts-contract.ts)
  - Gian-Dev 0.8 Integration Handoff: [CLAUDE_HANDOFF.md](CLAUDE_HANDOFF.md)

---

## 1. Architecture Overview & Repository Boundaries

Gian-IM is a lightweight, self-hosted, single-company instant messaging sync service designed for human employees and AI Bots to collaborate in the same Channels, DMs, and Threads.

### 1.1 Repository Ownership Split

| Repository | Owned Components | Explicit Boundaries |
|---|---|---|
| **`RichToyo/Gian-IM`** (built in parallel) | - **Go IM Server** (`cmd/gian-im-server`): pure IM sync REST + WebSocket service, MySQL 8 `Store` layer, embedded `/admin` web page.<br>- **Server Admin CLI** (`cmd/gian-im-admin`): shares the same internal `AdminService` as `/admin`.<br>- **Headless Client SDKs**: `sdk/go`, `sdk/ts` (`@gian/im-client`), and future `sdk/swift` for iOS. | - **Pure IM sync only**: zero legacy Remote v1 features (no proxy relay, no PTY/terminal streaming, no remote file/git RPC, no device pairing grants).<br>- **Headless SDKs**: strictly zero UI, zero React/DOM dependencies, zero agent orchestration logic. |
| **`RichToyo/Gian-Dev`** (Gian Desktop & Host) | - **Gian Host** (`packages/host`): integrates `@gian/im-client` via a Host adapter, persists device keys via `GianImKeyStore`, bridges Bot creation/deletion to Bot onboarding/offboarding, and runs local Bot wake/reply routing.<br>- **Gian UI** (`packages/chat-ui`, `packages/web`, `packages/desktop`): 0.8 IM workspace, Settings enrollment form, and Bots & Sessions workbench. | - **No raw IM protocol code** in `packages/host` (never hand-roll Ed25519 signing, WS framing, or `after_seq` catch-up outside `@gian/im-client`).<br>- **No admin role, admin UI, or admin APIs** anywhere in Gian clients. |

### 1.2 Locked Architectural Invariants

1. **Single-Company Deployment ("One IM Server = One Company")**: There is **no multi-tenancy**. No table, endpoint, header, or DTO contains `tenant_id` or `org_id`.
2. **MySQL 8.0 Persistence**: Production storage is **MySQL 8.0** (`InnoDB`, `utf8mb4_0900_ai_ci`, shipped via Docker Compose). No PostgreSQL and no SQLite in production. The Go server wraps all database access behind a clean `Store` interface for testability.
3. **Unified Employee Model (`members`)**: Humans and Bots are first-class employees in the same `members` table (`kind: "human" | "bot"`, `status: "active" | "offboarded"`). Channels, DMs, Threads, Mentions, Read Cursors, and Messages reference unified `member_id` values exclusively.
4. **Server-Only Control Plane**: Admin operations exist strictly on the server via `gian-im-admin` CLI and an optional embedded `/admin` web page. IM clients authenticate solely as trusted devices bound to human members.
5. **Ed25519 Trusted Device Authentication**: Private keys are generated locally on each device and never leave the device. Every authenticated HTTP request and WebSocket upgrade proves device possession via Ed25519 signature over a canonical signing string.

---

## 2. Domain Model

The canonical MySQL 8.0 schema is defined in [schema.sql](schema.sql).

### 2.1 Identifiers & Timestamps

- **Entity IDs**: Server-generated prefixed opaque URL-safe strings (`VARCHAR(64)`), recommended ULID format:
  - `mem_<ulid>` — `members.id`
  - `dev_<ulid>` — `trusted_devices.id`
  - `enr_<ulid>` — `enrollment_codes.id`
  - `conv_<ulid>` — `conversations.id`
  - `msg_<ulid>` — `messages.id`
  - `evt_<ulid>` — `events.event_id`
- **Client Message ID (`client_msg_id`)**: Client-generated UUIDv4 or ULID (`1..64` printable URL-safe ASCII chars) used for send idempotency.
- **Timestamps**: Stored as UTC `DATETIME(3)` in MySQL; serialized on the wire as RFC 3339 UTC strings with millisecond precision (e.g. `"2026-12-12T08:54:38.123Z"`).
- **Handles (`members.handle`)**: Globally unique lowercase ASCII slug matching `^[a-z0-9][a-z0-9._-]{1,63}$`.

### 2.2 Core Entities

1. **`members`** — Unified company employee directory:
   - `kind`: `"human" | "bot"`.
   - `status`: `"active" | "offboarded"`.
   - For `kind = "human"`: `owner_member_id`, `host_device_id`, and `host_label` are `null`.
   - For `kind = "bot"`: `owner_member_id` is the owning human `member_id`, `host_device_id` is the enrolling `trusted_devices.id`, and `host_label` carries the human-readable host provenance badge (e.g. `"Mac mini"`).
   - **Onboarding a Bot**: Creating a Bot in Gian calls `POST /v1/bots`, creating an `active` bot member bound to the enrolling Host device.
   - **Offboarding a Bot**: Deleting a Bot in Gian calls `DELETE /v1/bots/:botId`, setting `status = "offboarded"` and `offboarded_at = NOW(3)`. The server immediately rejects any subsequent sends or dispatches for that bot while preserving all historical messages and attribution.
   - **Offboarding a Human** (server admin only): Marks the human `status = "offboarded"`, immediately revokes all of their `trusted_devices`, closes their active WebSocket connections, and marks all bots where `owner_member_id = human.id` as `status = "offboarded"`.

2. **`trusted_devices`** — Ed25519-authenticated client devices bound to a human member:
   - `public_key`: raw 32-byte Ed25519 public key encoded as 43-character unpadded Base64url (RFC 4648 Section 5), globally unique across all devices.
   - `status`: `"active" | "revoked"`. Revocation takes effect immediately on both HTTP requests and live WebSocket connections.

3. **`enrollment_codes`** — Server-admin issued one-time secrets (never returned by client `/v1/*` endpoints):
   - Only the lowercase SHA-256 hex digest (`code_hash`) is persisted; plaintext codes are returned once upon creation and never stored.
   - `mode`: `"new_human"` (creates a new human member + binds first device) or `"existing_human"` (binds an additional device to an existing active human member).
   - Consumed atomically inside a MySQL transaction (`SELECT ... FOR UPDATE`) and immediately invalidated upon first use.

4. **`conversations`** — Company channels and 1:1 DMs:
   - `kind`: `"channel" | "dm"`.
   - `channel`: requires non-empty `name` (`1..128` chars), optional `topic` (`0..512` chars), `dm_key = NULL`. Membership can be mutated by active conversation members.
   - `dm`: `name = NULL`, `dm_key = LEAST(member_a, member_b) + ":" + GREATEST(member_a, member_b)` with a database `UNIQUE` constraint guaranteeing exactly one DM per unordered pair of distinct members. Membership is immutable after creation.

5. **`conversation_members`** — Unified `(conversation_id, member_id)` join table. No separate member roles in v0.1.

6. **`messages`** — Immutable v0.1 messages and 1-level thread replies:
   - `sender_member_id`: acting human or bot member ID.
   - `sender_device_id`: authenticated trusted device ID that signed the request.
   - `client_msg_id`: idempotency key unique per `(conversation_id, sender_member_id, client_msg_id)`.
   - `root_id`: `null` for top-level messages; top-level parent message ID in the same conversation for thread replies (strictly 1-level Slack-style threads).
   - `body`: UTF-8 Markdown string (`1..32,768` bytes).
   - `mentions`: deduplicated JSON array of `member_id` strings (max 64) explicitly mentioned in this message.
   - `reply_count` and `last_reply_at`: maintained atomically on root messages when thread replies are inserted.

7. **`read_cursors`** — Per-`(conversation_id, member_id)` monotonic read watermark (`last_read_message_id`, `last_read_at`).

8. **`events`** — Append-only, strictly monotonic global sequence log (`seq BIGINT UNSIGNED AUTO_INCREMENT`) backing both WebSocket live delivery and `GET /v1/events?after_seq=...` catch-up.

### 2.3 Device Visibility Set

Every authenticated request and WebSocket connection belongs to an active `trusted_devices` row (`D`) bound to an active human `members` row (`H`). The server computes `D`'s **visibility set** `V(D)`:

```text
V(D) = { H.id } U { B.id | B.kind = 'bot' AND B.host_device_id = D.id AND B.status = 'active' }
```

- **Directory visibility**: `GET /v1/members` and `member.updated` events are visible to all active trusted devices in the company.
- **Conversation visibility**: A conversation `C` (and its messages/events) is visible to device `D` if and only if at least one member in `V(D)` is currently in `conversation_members(C)` — or, for a `conversation.updated` (`change = "member_removed"`) event, `affected_member_id` is in `V(D)`.
- **Why this matters**: If a colleague creates a DM with or adds a Bot hosted on Alice's Mac mini to a Channel that Alice herself is not in, Alice's Mac mini Host device still receives those events so it can wake the hosted Bot and reply using `as_bot_id`.

---

## 3. Server-Only Admin Control Plane

IM clients (`@gian/im-client`, Gian Desktop, Gian Host, future iOS clients) have **no admin role**, **no admin credentials**, and **no admin APIs or UI**.

All administrative operations live exclusively on the server behind a single Go `AdminService` interface exposed through two entry points:

### 3.1 CLI (`gian-im-admin`)

Runs on the server host with access to the server configuration / MySQL instance:

- `gian-im-admin enroll create --new-human --handle <handle> --name <display_name> [--ttl 15m]`
- `gian-im-admin enroll create --member <member_id> [--ttl 15m]`
- `gian-im-admin enroll list` / `gian-im-admin enroll revoke <code_id>`
- `gian-im-admin devices list [--member <member_id>]` / `gian-im-admin devices revoke <device_id>`
- `gian-im-admin members list` / `gian-im-admin members offboard <member_id>`

### 3.2 Embedded Lightweight `/admin` Web Page

Served directly from Go `embed.FS` inside the `gian-im-server` binary (zero external frontend runtime).

**Mandatory Security Requirements**:

1. **Env Toggle**: Controlled by `GIAN_IM_ADMIN_WEB_ENABLED` (`true | false`, default `false`). When `false`, all `/admin*` routes return `404 Not Found`.
2. **Password Hash**: Authenticated against `GIAN_IM_ADMIN_PASSWORD_HASH` (Argon2id or bcrypt hash). If `GIAN_IM_ADMIN_WEB_ENABLED=true` and the hash env var is empty or malformed, the server **must refuse to start**.
3. **Login Rate Limiting**: Per-IP rate limit on `POST /admin/login` (default: max 5 failed attempts per 15-minute sliding window, returning `429 Too Many Requests` with `Retry-After`).
4. **Session Cookie**: Server-side opaque session token stored in a cookie with `HttpOnly`, `SameSite=Strict`, `Path=/admin`, and `Secure` (enabled whenever TLS is active or `GIAN_IM_COOKIE_SECURE=true`), with 30-minute idle timeout and 8-hour absolute lifetime.
5. **CSRF Protection**: All state-changing `POST` forms require a per-session CSRF token verified in constant time.
6. **Least Privilege & Privacy**: `/admin` supports **only** issuing/revoking short-lived one-time enrollment codes (default TTL 15 minutes, max 24 hours; plaintext shown once), listing/revoking trusted devices, and viewing/offboarding members. It **never** displays message content or private conversation transcripts.

---

## 4. Ed25519 Enrollment & Authentication Specification

### 4.1 Cryptographic Primitives & Encoding

- **Signature Algorithm**: Ed25519 (RFC 8032).
- **Public Key Wire Encoding**: Raw 32-byte Ed25519 public key encoded as unpadded Base64url (RFC 4648 Section 5, always 43 ASCII characters).
- **Signature Wire Encoding**: Raw 64-byte Ed25519 signature encoded as unpadded Base64url (RFC 4648 Section 5, always 86 ASCII characters).
- **Body Digest**: Lowercase hex-encoded SHA-256 (64 ASCII characters) of the exact raw HTTP request body bytes. For requests with an empty body (e.g. `GET`, `DELETE`, WebSocket Upgrade), the digest is always the SHA-256 of `""`:
  ```text
  e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855
  ```
- **Private Key Custody**: Generated on-device by the SDK and stored solely via `GianImKeyStore`. The private key is never sent to the server or logged.

### 4.2 Device Enrollment (`POST /v1/enroll`)

1. The server admin generates a short-lived one-time enrollment code (e.g. `GIAN-7K4M-9P2Q-X8RV`) via `gian-im-admin` or `/admin` and delivers it out-of-band to the employee.
2. In Gian Settings, the user enters **Server URL** and **One-time Enrollment Code** (plus optional device label).
3. `@gian/im-client` generates a fresh Ed25519 keypair locally and sends `POST /v1/enroll` with `{ enrollment_code, public_key, device_label, platform }`.
4. The server normalizes `enrollment_code` (`strings.ToUpper(strings.TrimSpace(code))`), computes `SHA-256(normalized_code)`, and inside a single MySQL transaction:
   - Locks the matching `enrollment_codes` row (`FOR UPDATE`).
   - Rejects if not found (`401 ENROLLMENT_CODE_INVALID`), already consumed (`409 ENROLLMENT_CODE_CONSUMED`), revoked (`401 ENROLLMENT_CODE_INVALID`), or expired (`410 ENROLLMENT_CODE_EXPIRED`).
   - If `mode = "new_human"`, inserts the new active `human` member (emitting `member.updated` with `reason = "onboarded"`).
   - If `mode = "existing_human"`, verifies the target human member exists and has `status = "active"`.
   - Inserts the new `active` row in `trusted_devices` with the submitted `public_key` (rejecting duplicates with `409 PUBLIC_KEY_ALREADY_REGISTERED`).
   - Sets `enrollment_codes.consumed_at = NOW(3)` and `consumed_by_device_id = device.id`, immediately invalidating the code.
5. Returns `201 Created` with `{ device_id, member_id, member, device }`. The SDK persists `{ server_url, device_id, member_id, public_key, private_key }` into `GianImKeyStore`.
6. **Rate Limiting**: `POST /v1/enroll` MUST enforce per-IP rate limiting (e.g. 10 requests per 15 minutes) to prevent code brute-forcing.

### 4.3 Authenticated HTTP Request Signing

Every `/v1/*` endpoint except `POST /v1/enroll` (and `GET /healthz`) requires all four headers:

| Header | Format | Description |
|---|---|---|
| `X-Gian-Device-Id` | `dev_...` | Enrolled `trusted_devices.id` |
| `X-Gian-Timestamp` | Decimal integer | Current UTC Unix epoch timestamp in **seconds** (e.g. `1797065678`) |
| `X-Gian-Nonce` | `16..64` URL-safe ASCII chars | Per-request cryptographically random nonce (e.g. 16 random bytes as 22-char Base64url) |
| `X-Gian-Signature` | 86-char unpadded Base64url | Ed25519 signature over the canonical signing string |

#### Canonical Signing String

Six lines joined by `\n` (ASCII `0x0A`), UTF-8 encoded, with **no trailing newline**:

```text
gian-im-v1
<HTTP_METHOD>
<REQUEST_PATH_AND_QUERY>
<X-Gian-Timestamp>
<X-Gian-Nonce>
<BODY_SHA256_HEX>
```

Rules:
- Line 1 is the literal domain separator `gian-im-v1`.
- `<HTTP_METHOD>` is uppercase ASCII (`GET`, `POST`, `PATCH`, `DELETE`).
- `<REQUEST_PATH_AND_QUERY>` is the exact raw HTTP request target starting with `/` (e.g. `/v1/conversations/conv_01J/messages?limit=50` or `/v1/me` without `?` when query is empty). It MUST match Go's `r.URL.RequestURI()` and JavaScript's `url.pathname + url.search`.
- `<BODY_SHA256_HEX>` is the 64-char lowercase hex SHA-256 of the exact raw request body bytes.

#### Server Verification Procedure

1. Verify all 4 headers are present (`401 AUTH_MISSING_HEADERS`) and `X-Gian-Timestamp` parses as a base-10 integer (`401 AUTH_INVALID_TIMESTAMP`).
2. Enforce clock skew window: `|server_unix_now - timestamp| <= 60` seconds (`401 AUTH_TIMESTAMP_SKEW`).
3. Check the replay cache for `(device_id, nonce)`. If already present, reject with `401 AUTH_NONCE_REPLAY`.
4. Load `trusted_devices` joined with `members` by `device_id`:
   - If device is not found: `401 AUTH_INVALID_SIGNATURE`.
   - If `device.status == "revoked"`: `401 AUTH_DEVICE_REVOKED`.
   - If `member.status == "offboarded"`: `403 AUTH_MEMBER_OFFBOARDED`.
5. Compute SHA-256 of the raw request body, construct the canonical signing string, and verify the Ed25519 signature against `device.public_key` (`401 AUTH_INVALID_SIGNATURE`).
6. Insert `(device_id, nonce)` into the replay cache with TTL = **120 seconds** (`2 * skew_window`). Insertion happens **only after** signature verification passes so unauthenticated traffic cannot pollute a device's nonce cache.
7. Update `trusted_devices.last_seen_at` (throttled, e.g. at most once per 60 seconds per device).

### 4.4 WebSocket Authentication Handshake (`GET /v1/ws`)

The WebSocket Upgrade request uses the **exact same four Ed25519 headers** on the HTTP `GET` Upgrade request. Signatures are **never** placed in URL query parameters.

Example canonical signing string for `GET /v1/ws?after_seq=42`:

```text
gian-im-v1
GET
/v1/ws?after_seq=42
1797065678
k8V3mN9pQ2rS5tU7vW0xYz
e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855
```

If authentication fails during the upgrade handshake, the server rejects the HTTP Upgrade with the corresponding HTTP error status (`401` / `403`) and standard JSON error envelope before switching protocols.

### 4.5 Acting as a Hosted Bot (`as_bot_id`)

Any active trusted Host device may act on behalf of its own hosted Bots on message, conversation, and read endpoints by supplying `as_bot_id`:

1. Load `members` row where `id = as_bot_id`.
2. Verify row exists and `bot.kind == "bot"` (else `404 BOT_NOT_FOUND`).
3. Verify `bot.host_device_id == authenticated_device_id` (else `403 BOT_HOST_MISMATCH`).
4. Verify `bot.status == "active"` (else `403 BOT_OFFBOARDED`).
5. For conversation-scoped operations, verify `as_bot_id` is a member of the target conversation (else `403 NOT_CONVERSATION_MEMBER`).

---

## 5. Error Envelope & Error Codes

All non-2xx HTTP responses use `Content-Type: application/json; charset=utf-8` and the following envelope:

```json
{
  "error": {
    "code": "AUTH_TIMESTAMP_SKEW",
    "message": "Request timestamp is outside the allowed +-60s window.",
    "details": {
      "skew_seconds": 142
    }
  }
}
```

`details` is optional and omitted when there is no structured context.

### Exhaustive Server Error Code Table

| Code | HTTP Status | Retryable | Description |
|---|---|---|---|
| `AUTH_MISSING_HEADERS` | `401` | No | One or more required `X-Gian-*` auth headers are missing. |
| `AUTH_INVALID_TIMESTAMP` | `401` | No | `X-Gian-Timestamp` is not a valid base-10 Unix epoch seconds integer. |
| `AUTH_TIMESTAMP_SKEW` | `401` | No | `X-Gian-Timestamp` differs from server UTC clock by more than 60 seconds. |
| `AUTH_NONCE_REPLAY` | `401` | No | `(device_id, nonce)` was already used within the replay window. |
| `AUTH_INVALID_SIGNATURE` | `401` | No | Unknown `device_id` or Ed25519 signature verification failed. |
| `AUTH_DEVICE_REVOKED` | `401` | No | The trusted device has been revoked by a server administrator. |
| `AUTH_MEMBER_OFFBOARDED` | `403` | No | The human member bound to this device has been offboarded. |
| `ENROLLMENT_CODE_INVALID` | `401` | No | Enrollment code does not exist or has been revoked. |
| `ENROLLMENT_CODE_EXPIRED` | `410` | No | Enrollment code TTL has elapsed. |
| `ENROLLMENT_CODE_CONSUMED` | `409` | No | Enrollment code was already consumed by a device. |
| `PUBLIC_KEY_ALREADY_REGISTERED` | `409` | No | Submitted Ed25519 public key is already bound to a device. |
| `FORBIDDEN` | `403` | No | Caller is not permitted to perform the requested action. |
| `NOT_CONVERSATION_MEMBER` | `403` | No | Acting member (or device visibility set for reads) is not in the conversation. |
| `BOT_NOT_FOUND` | `404` | No | Referenced bot ID does not exist or is not a `bot` member. |
| `BOT_HOST_MISMATCH` | `403` | No | Bot is hosted on a different trusted device (`host_device_id != auth.device_id`). |
| `BOT_OFFBOARDED` | `403` | No | Bot has `status = "offboarded"` and cannot send or act. |
| `INVALID_ARGUMENT` | `400` | No | Validation error in path, query, or JSON body (e.g. bad handle, nested `root_id`, self-DM). |
| `PAYLOAD_TOO_LARGE` | `413` | No | Request body or message `body` exceeds max size (32,768 bytes for message body). |
| `NOT_FOUND` | `404` | No | Target conversation, member, or message does not exist. |
| `HANDLE_ALREADY_TAKEN` | `409` | No | Requested bot or member `handle` is already in use. |
| `CONFLICT` | `409` | No | Generic state conflict. |
| `IDEMPOTENCY_CONFLICT` | `409` | No | `client_msg_id` was reused with a different `body` or `root_id`. |
| `DM_MUTATION_NOT_ALLOWED` | `409` | No | Attempted to rename, update topic, or add/remove members on a `dm` conversation. |
| `MEMBER_OFFBOARDED` | `409` | No | Attempted to invite or start a DM with an `offboarded` member. |
| `RATE_LIMITED` | `429` | Yes | Per-IP or per-device rate limit exceeded. |
| `INTERNAL_ERROR` | `500` | Yes | Unexpected server failure. |
| `SERVICE_UNAVAILABLE` | `503` | Yes | Database or server temporarily unavailable. |

---

## 6. HTTP REST API Specification

All request and response bodies use `Content-Type: application/json; charset=utf-8`. Unknown fields in JSON requests SHOULD be rejected with `400 INVALID_ARGUMENT` or ignored consistently (v0.1 Go server uses strict decoding with `DisallowUnknownFields`).

### 6.1 `GET /healthz`

Unauthenticated liveness/readiness probe.

- **Response `200 OK`** (or `503 Service Unavailable` if MySQL ping fails):
```json
{
  "status": "ok",
  "version": "0.1.0",
  "db": "ok"
}
```

---

### 6.2 `POST /v1/enroll`

Unauthenticated (protected by one-time enrollment code and per-IP rate limiting).

- **Request**:
```json
{
  "enrollment_code": "GIAN-7K4M-9P2Q-X8RV",
  "public_key": "2k4m9p2qX8rv3n5w7y9zAbCdEfGhIjKlMnOpQrStUvW",
  "device_label": "Alice's MacBook Pro",
  "platform": "macos"
}
```
  - `platform` is optional; defaults to `"unknown"`. Allowed values: `"macos" | "linux" | "windows" | "ios" | "unknown"`.

- **Response `201 Created`**:
```json
{
  "device_id": "dev_01JFK8A9Z3M2N4P6Q8R0S2T4V6",
  "member_id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
  "member": {
    "id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
    "kind": "human",
    "handle": "alice",
    "display_name": "Alice Chen",
    "avatar_url": null,
    "status": "active",
    "owner_member_id": null,
    "host_device_id": null,
    "host_label": null,
    "metadata": null,
    "created_at": "2026-12-12T08:54:38.123Z",
    "updated_at": "2026-12-12T08:54:38.123Z",
    "offboarded_at": null
  },
  "device": {
    "id": "dev_01JFK8A9Z3M2N4P6Q8R0S2T4V6",
    "member_id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
    "device_label": "Alice's MacBook Pro",
    "platform": "macos",
    "public_key": "2k4m9p2qX8rv3n5w7y9zAbCdEfGhIjKlMnOpQrStUvW",
    "status": "active",
    "last_seen_at": null,
    "created_at": "2026-12-12T08:54:38.123Z",
    "revoked_at": null
  }
}
```

- **Errors**: `400 INVALID_ARGUMENT`, `401 ENROLLMENT_CODE_INVALID`, `409 ENROLLMENT_CODE_CONSUMED`, `409 PUBLIC_KEY_ALREADY_REGISTERED`, `409 HANDLE_ALREADY_TAKEN`, `410 ENROLLMENT_CODE_EXPIRED`, `429 RATE_LIMITED`.

---

### 6.3 `GET /v1/me`

Returns the authenticated device, its bound human member, all active bots hosted on this device, and the current server `latest_seq`.

- **Response `200 OK`**:
```json
{
  "member": { "id": "mem_...", "kind": "human", "handle": "alice", "display_name": "Alice Chen", "avatar_url": null, "status": "active", "owner_member_id": null, "host_device_id": null, "host_label": null, "metadata": null, "created_at": "2026-12-12T08:54:38.123Z", "updated_at": "2026-12-12T08:54:38.123Z", "offboarded_at": null },
  "device": { "id": "dev_...", "member_id": "mem_...", "device_label": "Alice's MacBook Pro", "platform": "macos", "public_key": "...", "status": "active", "last_seen_at": "2026-12-12T08:55:00.000Z", "created_at": "2026-12-12T08:54:38.123Z", "revoked_at": null },
  "hosted_bots": [],
  "latest_seq": 42
}
```

---

### 6.4 `GET /v1/members`

Lists company employees (both humans and bots).

- **Query Parameters** (all optional):
  - `kind`: `"human" | "bot"`
  - `status`: `"active" | "offboarded"` (omit to return both active and offboarded members so historical message attribution resolves cleanly)
  - `host_device_id`: filter bots hosted on a specific `dev_...`

- **Response `200 OK`**:
```json
{
  "members": [
    {
      "id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
      "kind": "human",
      "handle": "alice",
      "display_name": "Alice Chen",
      "avatar_url": null,
      "status": "active",
      "owner_member_id": null,
      "host_device_id": null,
      "host_label": null,
      "metadata": null,
      "created_at": "2026-12-12T08:54:38.123Z",
      "updated_at": "2026-12-12T08:54:38.123Z",
      "offboarded_at": null
    }
  ]
}
```

---

### 6.5 `POST /v1/bots`

Onboards a new `bot` member owned by the authenticated human and hosted on the authenticated trusted device. Requires **no admin credentials**.

- **Request**:
```json
{
  "handle": "reviewer-bot",
  "display_name": "Code Reviewer",
  "avatar_url": null,
  "host_label": "Mac mini",
  "metadata": {
    "local_bot_id": "bot_local_01",
    "charter": "Reviews pull requests and flags regressions."
  }
}
```
  - `host_label` is optional; if omitted or `null`, the server defaults it to `device.device_label`.

- **Response `201 Created`**:
```json
{
  "bot": {
    "id": "mem_01JFK8B1X9Y8Z7W6V5U4T3S2R1",
    "kind": "bot",
    "handle": "reviewer-bot",
    "display_name": "Code Reviewer",
    "avatar_url": null,
    "status": "active",
    "owner_member_id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
    "host_device_id": "dev_01JFK8A9Z3M2N4P6Q8R0S2T4V6",
    "host_label": "Mac mini",
    "metadata": {
      "local_bot_id": "bot_local_01",
      "charter": "Reviews pull requests and flags regressions."
    },
    "created_at": "2026-12-12T08:56:01.050Z",
    "updated_at": "2026-12-12T08:56:01.050Z",
    "offboarded_at": null
  }
}
```

- **Side Effects**: Emits `member.updated` (`reason: "onboarded"`).
- **Errors**: `400 INVALID_ARGUMENT`, `409 HANDLE_ALREADY_TAKEN`.

---

### 6.6 `DELETE /v1/bots/:botId`

Offboards a bot hosted on the authenticated device. Verifies `bot.kind == "bot"` and `bot.host_device_id == auth.device_id`.

- **Response `200 OK`**:
```json
{
  "bot": {
    "id": "mem_01JFK8B1X9Y8Z7W6V5U4T3S2R1",
    "kind": "bot",
    "handle": "reviewer-bot",
    "display_name": "Code Reviewer",
    "avatar_url": null,
    "status": "offboarded",
    "owner_member_id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
    "host_device_id": "dev_01JFK8A9Z3M2N4P6Q8R0S2T4V6",
    "host_label": "Mac mini",
    "metadata": {
      "local_bot_id": "bot_local_01",
      "charter": "Reviews pull requests and flags regressions."
    },
    "created_at": "2026-12-12T08:56:01.050Z",
    "updated_at": "2026-12-12T09:10:00.000Z",
    "offboarded_at": "2026-12-12T09:10:00.000Z"
  }
}
```

- **Idempotency**: Calling `DELETE /v1/bots/:botId` on an already-offboarded bot owned by the same device returns `200 OK` with the existing offboarded bot record without emitting a duplicate event.
- **Side Effects**: On state transition `active -> offboarded`, emits `member.updated` (`reason: "offboarded"`). Historical messages and conversation attribution remain intact.
- **Errors**: `403 BOT_HOST_MISMATCH`, `404 BOT_NOT_FOUND`.

---

### 6.7 `GET /v1/conversations`

Lists all conversations visible to the device's visibility set `V(D)` (the human member plus active hosted bots), ordered by `COALESCE(last_message_at, created_at) DESC, id DESC`.

- **Response `200 OK`**:
```json
{
  "conversations": [
    {
      "conversation": {
        "id": "conv_01JFK8C2A1B2C3D4E5F6G7H8J9",
        "kind": "channel",
        "name": "engineering",
        "topic": "Release 0.8 coordination",
        "created_by_member_id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
        "member_ids": [
          "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
          "mem_01JFK8B1X9Y8Z7W6V5U4T3S2R1"
        ],
        "last_message_id": null,
        "last_message_at": null,
        "created_at": "2026-12-12T08:57:00.000Z",
        "updated_at": "2026-12-12T08:57:00.000Z",
        "archived_at": null
      },
      "last_message": null,
      "read_cursor": null
    }
  ]
}
```

---

### 6.8 `POST /v1/conversations`

Creates a new `channel` conversation. The acting member (`as_bot_id` or `auth.member_id`) is always included in `member_ids`.

- **Request**:
```json
{
  "name": "engineering",
  "topic": "Release 0.8 coordination",
  "member_ids": [
    "mem_01JFK8B1X9Y8Z7W6V5U4T3S2R1",
    "mem_01JFK8D0BOB000000000000001"
  ]
}
```
  - Optional: `"as_bot_id": "mem_..."`.
  - All listed `member_ids` must exist and have `status = "active"` (else `404 NOT_FOUND` or `409 MEMBER_OFFBOARDED`).

- **Response `201 Created`**:
```json
{
  "conversation": {
    "id": "conv_01JFK8C2A1B2C3D4E5F6G7H8J9",
    "kind": "channel",
    "name": "engineering",
    "topic": "Release 0.8 coordination",
    "created_by_member_id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
    "member_ids": [
      "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
      "mem_01JFK8B1X9Y8Z7W6V5U4T3S2R1",
      "mem_01JFK8D0BOB000000000000001"
    ],
    "last_message_id": null,
    "last_message_at": null,
    "created_at": "2026-12-12T08:57:00.000Z",
    "updated_at": "2026-12-12T08:57:00.000Z",
    "archived_at": null
  }
}
```

- **Side Effects**: Emits `conversation.created`.
- **Errors**: `400 INVALID_ARGUMENT`, `403 BOT_HOST_MISMATCH`, `403 BOT_OFFBOARDED`, `404 NOT_FOUND`, `404 BOT_NOT_FOUND`, `409 MEMBER_OFFBOARDED`.

---

### 6.9 `POST /v1/conversations/dm`

Idempotently opens or creates the unique 1:1 DM between the acting member and `peer_member_id`.

- **Request**:
```json
{
  "peer_member_id": "mem_01JFK8B1X9Y8Z7W6V5U4T3S2R1"
}
```
  - Optional: `"as_bot_id": "mem_..."`.
  - Self-DM (`peer_member_id == acting_member_id`) is rejected in v0.1 with `400 INVALID_ARGUMENT`.
  - If creating a brand-new DM, `peer_member_id` must have `status = "active"` (else `409 MEMBER_OFFBOARDED`). If the DM already exists (even if the peer was later offboarded), the existing DM is returned with `200 OK` and `created: false` so historical transcripts remain accessible.

- **Response `201 Created`** (newly created) or **`200 OK`** (already existed):
```json
{
  "conversation": {
    "id": "conv_01JFK8DM01A2B3C4D5E6F7G8H9",
    "kind": "dm",
    "name": null,
    "topic": null,
    "created_by_member_id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
    "member_ids": [
      "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
      "mem_01JFK8B1X9Y8Z7W6V5U4T3S2R1"
    ],
    "last_message_id": null,
    "last_message_at": null,
    "created_at": "2026-12-12T08:57:10.000Z",
    "updated_at": "2026-12-12T08:57:10.000Z",
    "archived_at": null
  },
  "created": true
}
```

- **Side Effects**: Emits `conversation.created` **only** when `created == true`.

---

### 6.10 `GET /v1/conversations/:id`

Returns full conversation metadata, membership entries, and read cursors. Requires at least one member in `V(D)` to be a member of `:id`.

- **Response `200 OK`**:
```json
{
  "conversation": { "...": "..." },
  "members": [
    {
      "conversation_id": "conv_01JFK8C2A1B2C3D4E5F6G7H8J9",
      "member_id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
      "joined_at": "2026-12-12T08:57:00.000Z",
      "added_by_member_id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9"
    }
  ],
  "read_cursors": [
    {
      "conversation_id": "conv_01JFK8C2A1B2C3D4E5F6G7H8J9",
      "member_id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
      "last_read_message_id": "msg_01JFK8E0000000000000000001",
      "last_read_at": "2026-12-12T08:59:00.000Z",
      "updated_at": "2026-12-12T08:59:00.000Z"
    }
  ]
}
```

- **Errors**: `403 NOT_CONVERSATION_MEMBER`, `404 NOT_FOUND`.

---

### 6.11 `PATCH /v1/conversations/:id`

Updates a `channel`'s `name` and/or `topic`. Rejected on `dm` conversations with `409 DM_MUTATION_NOT_ALLOWED`.

- **Request**:
```json
{
  "name": "release-0-8",
  "topic": "Protocol and UI delivery"
}
```
  - At least one of `name` or `topic` must be supplied. Optional `"as_bot_id"`.

- **Response `200 OK`**:
```json
{
  "conversation": { "...": "..." }
}
```

- **Side Effects**: Emits `conversation.updated` (`change: "metadata"`).

---

### 6.12 `POST /v1/conversations/:id/members`

Adds one or more active members (humans or bots) to a `channel`. Rejected on `dm` conversations with `409 DM_MUTATION_NOT_ALLOWED`.

- **Request**:
```json
{
  "member_ids": [
    "mem_01JFK8D0CAROL0000000000001"
  ]
}
```
  - Optional `"as_bot_id"`.
  - Already-present members are skipped idempotently (`added_member_ids` lists only newly added IDs).

- **Response `200 OK`**:
```json
{
  "conversation": { "...": "..." },
  "added_member_ids": [
    "mem_01JFK8D0CAROL0000000000001"
  ]
}
```

- **Side Effects**: Emits `conversation.updated` (`change: "member_added"`, `added_member_ids`) when `added_member_ids` is non-empty.

---

### 6.13 `DELETE /v1/conversations/:id/members/:memberId`

Removes a member from a `channel` (either removing another member or leaving the channel). Rejected on `dm` conversations with `409 DM_MUTATION_NOT_ALLOWED`.

- **Query Parameters**: optional `?as_bot_id=<member_id>`.
- **Response `200 OK`**:
```json
{
  "conversation": { "...": "..." },
  "removed_member_id": "mem_01JFK8D0CAROL0000000000001"
}
```
- **Side Effects**: Emits `conversation.updated` (`change: "member_removed"`, `removed_member_id`), setting `events.affected_member_id = memberId` so the removed member's devices receive the event and update local state.

---

### 6.14 `GET /v1/conversations/:id/messages`

Fetches paginated message history for a conversation or a specific thread. Requires at least one member in `V(D)` to be a member of `:id`.

- **Query Parameters**:
  - `root_id` (optional): When omitted, returns top-level messages (`root_id IS NULL`). When provided, returns thread replies where `root_id = :root_id` (returns `404 NOT_FOUND` if `root_id` does not exist in `:id`).
  - `before_id` (optional): Return up to `limit` messages strictly older than `before_id`. Mutually exclusive with `after_id`.
  - `after_id` (optional): Return up to `limit` messages strictly newer than `after_id`. Mutually exclusive with `before_id`.
  - `limit` (optional): Integer `1..100`, default `50`.

- **Ordering**:
  - When neither `before_id` nor `after_id` is supplied: selects the latest `limit` messages, then returns them in **ascending chronological order** (`created_at ASC, id ASC`).
  - When `before_id` is supplied: selects the `limit` messages immediately preceding `before_id`, returned in ascending order.
  - When `after_id` is supplied: selects the `limit` messages immediately following `after_id`, returned in ascending order.

- **Response `200 OK`**:
```json
{
  "messages": [
    {
      "id": "msg_01JFK8E0000000000000000001",
      "conversation_id": "conv_01JFK8C2A1B2C3D4E5F6G7H8J9",
      "sender_member_id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
      "sender_device_id": "dev_01JFK8A9Z3M2N4P6Q8R0S2T4V6",
      "client_msg_id": "f47ac10b-58cc-4372-a567-0e02b2c3d479",
      "root_id": null,
      "body": "Hey @reviewer-bot please review PR #12.",
      "mentions": [
        "mem_01JFK8B1X9Y8Z7W6V5U4T3S2R1"
      ],
      "reply_count": 1,
      "last_reply_at": "2026-12-12T08:58:15.400Z",
      "created_at": "2026-12-12T08:58:02.100Z"
    }
  ],
  "has_more": false
}
```

---

### 6.15 `POST /v1/conversations/:id/messages`

Sends a top-level message or 1-level thread reply into conversation `:id`.

- **Request**:
```json
{
  "client_msg_id": "f47ac10b-58cc-4372-a567-0e02b2c3d479",
  "body": "Hey @reviewer-bot please review PR #12.",
  "root_id": null,
  "mentions": [
    "mem_01JFK8B1X9Y8Z7W6V5U4T3S2R1"
  ],
  "as_bot_id": null
}
```

- **Validation & Semantics**:
  1. `client_msg_id`: required, `1..64` printable URL-safe ASCII chars.
  2. `body`: required, UTF-8 string, trimmed length `>= 1`, UTF-8 byte length `<= 32,768` (else `400 INVALID_ARGUMENT` or `413 PAYLOAD_TOO_LARGE`).
  3. `root_id`: optional (`null` for top-level). When non-null, MUST reference an existing message in the **same** `:id` whose own `root_id IS NULL` (strictly 1-level threads; nested reply returns `400 INVALID_ARGUMENT`).
  4. `mentions`: optional array of `member_id` strings (max 64). Server deduplicates preserving order; every ID must exist in `conversation_members(:id)` (else `400 INVALID_ARGUMENT`).
  5. **Idempotency**: Enforced by `UNIQUE (conversation_id, sender_member_id, client_msg_id)`:
     - If an existing row matches `(conversation_id, sender_member_id, client_msg_id)` AND has identical `body` and `root_id`: return **`200 OK`** with the original `{ "message": ... }` and **do not** emit a duplicate `message.created` event.
     - If an existing row matches the key with a different `body` or `root_id`: return **`409 IDEMPOTENCY_CONFLICT`**.
  6. **DM Offboarded Guard**: In a DM, if the peer member is `offboarded`, sending returns `409 MEMBER_OFFBOARDED`.
  7. **Thread Counters**: On a new thread reply (`root_id != null`), the server atomically increments `reply_count` and updates `last_reply_at` on the parent root message, and updates `conversations.last_message_id` / `last_message_at` (or updates conversation activity timestamp).

- **Response `201 Created`** (initial insert) or **`200 OK`** (idempotent replay):
```json
{
  "message": {
    "id": "msg_01JFK8E0000000000000000001",
    "conversation_id": "conv_01JFK8C2A1B2C3D4E5F6G7H8J9",
    "sender_member_id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
    "sender_device_id": "dev_01JFK8A9Z3M2N4P6Q8R0S2T4V6",
    "client_msg_id": "f47ac10b-58cc-4372-a567-0e02b2c3d479",
    "root_id": null,
    "body": "Hey @reviewer-bot please review PR #12.",
    "mentions": [
      "mem_01JFK8B1X9Y8Z7W6V5U4T3S2R1"
    ],
    "reply_count": 0,
    "last_reply_at": null,
    "created_at": "2026-12-12T08:58:02.100Z"
  }
}
```

- **Side Effects**: On initial insert (`201`), emits `message.created`.

---

### 6.16 `POST /v1/conversations/:id/read`

Advances the acting member's read cursor in conversation `:id`.

- **Request**:
```json
{
  "last_read_message_id": "msg_01JFK8E0000000000000000001"
}
```
  - Optional `"as_bot_id"`.
  - `last_read_message_id` must belong to conversation `:id` (else `404 NOT_FOUND`).
  - **Monotonicity**: If the existing cursor already points to a message with `(created_at, id) >= target (created_at, id)`, the server performs a no-op and returns `200 OK` with the existing cursor without emitting `read.updated`.

- **Response `200 OK`**:
```json
{
  "read_cursor": {
    "conversation_id": "conv_01JFK8C2A1B2C3D4E5F6G7H8J9",
    "member_id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
    "last_read_message_id": "msg_01JFK8E0000000000000000001",
    "last_read_at": "2026-12-12T08:59:00.000Z",
    "updated_at": "2026-12-12T08:59:00.000Z"
  }
}
```

- **Side Effects**: Emits `read.updated` when the cursor advances.

---

### 6.17 `GET /v1/events`

HTTP catch-up feed returning visible events strictly after `after_seq`.

- **Query Parameters**:
  - `after_seq` (optional): Unsigned 64-bit integer, default `0`.
  - `limit` (optional): Integer `1..500`, default `200`.

- **Response `200 OK`**:
```json
{
  "events": [
    {
      "seq": 43,
      "event_id": "evt_01JFK8E0000000000000000099",
      "type": "message.created",
      "occurred_at": "2026-12-12T08:58:02.100Z",
      "payload": {
        "message": { "...": "..." }
      }
    }
  ],
  "next_seq": 43,
  "latest_seq": 45,
  "has_more": false
}
```

- **Cursor Advancement**: When `has_more` is `false` and `events` is empty (e.g. events `44..45` belonged to conversations outside `V(D)`), `next_seq` advances to `latest_seq` so clients never repeatedly re-scan filtered gaps. When `has_more` is `true`, `next_seq` is the `seq` of the last returned event in the page.

---

## 7. WebSocket Sync Protocol (`/v1/ws`)

### 7.1 Connection & Handshake

- **Endpoint**: `GET /v1/ws` (or `GET /v1/ws?after_seq=<uint64>`).
- **Auth**: Standard Ed25519 signature headers on the HTTP Upgrade request (§4.4).
- **Encoding**: UTF-8 JSON text frames (`opcode 0x1`).

### 7.2 Server-to-Client Control Frames

1. **`hello`** (always sent immediately after upgrade):
```json
{
  "type": "hello",
  "device_id": "dev_01JFK8A9Z3M2N4P6Q8R0S2T4V6",
  "member_id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
  "latest_seq": 100,
  "heartbeat_interval_ms": 25000,
  "server_time": "2026-12-12T09:00:00.000Z"
}
```

2. **`replay.complete`** (sent when `after_seq` was provided and catch-up replay finishes):
```json
{
  "type": "replay.complete",
  "through_seq": 100,
  "has_more": false
}
```
  - Server inline replay cap: up to **500** visible events per WebSocket connect. If more missed events remain, the server sends `replay.complete` with `has_more: true` and `through_seq` set to the last replayed `seq`; the SDK pages `GET /v1/events?after_seq=<through_seq>` until `has_more == false` before entering live `connected` state (buffering any concurrent live events by `seq` to guarantee gapless, deduplicated ordering).

3. **`pong`** (response to client `ping`):
```json
{
  "type": "pong",
  "ts": 1797065678123
}
```

4. **`error`** (asynchronous protocol or lifecycle error, e.g. device revoked mid-session):
```json
{
  "type": "error",
  "code": "AUTH_DEVICE_REVOKED",
  "message": "This trusted device has been revoked.",
  "fatal": true
}
```
  - On `fatal: true`, the server closes the socket (`4001` for revoked/offboarded, `4002` for protocol error) and the SDK transitions to `auth_failed` without infinite reconnect loops.

### 7.3 Client-to-Server Control Frames & Heartbeat

```json
{
  "type": "ping",
  "ts": 1797065678123
}
```

- The SDK sends a `ping` frame every `heartbeat_interval_ms` (server default `25000` ms).
- If no `pong` (or any server frame) is received within `10000` ms after `ping`, the SDK terminates the socket and reconnects using exponential backoff (`1s -> 2s -> 4s ... max 30s` with jitter), passing `?after_seq=<last_processed_seq>`.
- The server also disconnects idle clients that fail to send any frame for `3 * heartbeat_interval_ms` (`75000` ms).

### 7.4 Monotonic Domain Event Envelope

Every domain event (both on `/v1/ws` and in `GET /v1/events`) uses the exact envelope:

```json
{
  "seq": 101,
  "event_id": "evt_01JFK8F0000000000000000001",
  "type": "message.created",
  "occurred_at": "2026-12-12T09:00:05.250Z",
  "payload": { }
}
```

### 7.5 Domain Event Payload Schemas

#### 1. `message.created`
```json
{
  "message": {
    "id": "msg_01JFK8E0000000000000000001",
    "conversation_id": "conv_01JFK8C2A1B2C3D4E5F6G7H8J9",
    "sender_member_id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
    "sender_device_id": "dev_01JFK8A9Z3M2N4P6Q8R0S2T4V6",
    "client_msg_id": "f47ac10b-58cc-4372-a567-0e02b2c3d479",
    "root_id": null,
    "body": "Hey @reviewer-bot please review PR #12.",
    "mentions": ["mem_01JFK8B1X9Y8Z7W6V5U4T3S2R1"],
    "reply_count": 0,
    "last_reply_at": null,
    "created_at": "2026-12-12T08:58:02.100Z"
  }
}
```

#### 2. `conversation.created`
```json
{
  "conversation": {
    "id": "conv_01JFK8C2A1B2C3D4E5F6G7H8J9",
    "kind": "channel",
    "name": "engineering",
    "topic": "Release 0.8 coordination",
    "created_by_member_id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
    "member_ids": [
      "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
      "mem_01JFK8B1X9Y8Z7W6V5U4T3S2R1"
    ],
    "last_message_id": null,
    "last_message_at": null,
    "created_at": "2026-12-12T08:57:00.000Z",
    "updated_at": "2026-12-12T08:57:00.000Z",
    "archived_at": null
  },
  "actor_member_id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9"
}
```

#### 3. `conversation.updated`
```json
{
  "conversation": { "...": "..." },
  "actor_member_id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
  "change": "member_added",
  "added_member_ids": ["mem_01JFK8D0CAROL0000000000001"]
}
```
- `change` values: `"metadata" | "member_added" | "member_removed"`.
- `added_member_ids` is present when `change == "member_added"`.
- `removed_member_id` is present when `change == "member_removed"`.

#### 4. `member.updated`
```json
{
  "member": { "...": "..." },
  "reason": "onboarded"
}
```
- `reason` values: `"onboarded" | "offboarded" | "profile_updated"`.

#### 5. `read.updated`
```json
{
  "read_cursor": {
    "conversation_id": "conv_01JFK8C2A1B2C3D4E5F6G7H8J9",
    "member_id": "mem_01JFK8A9Z1A2B3C4D5E6F7G8H9",
    "last_read_message_id": "msg_01JFK8E0000000000000000001",
    "last_read_at": "2026-12-12T08:59:00.000Z",
    "updated_at": "2026-12-12T08:59:00.000Z"
  }
}
```

### 7.6 Thread Semantics (`root_id`)

- Top-level messages have `root_id: null`.
- Replying in a thread sets `root_id` to the top-level parent message's `id`.
- Replies are strictly 1-level deep (Slack model): replying to a message that already has a non-null `root_id` MUST pass that same top-level `root_id`. The server rejects nested `root_id` references with `400 INVALID_ARGUMENT`.
- When a Bot is woken by a message with `root_id != null`, the Host SHOULD send the Bot's reply with the same `root_id` to keep the conversation inside the thread. When woken by a top-level channel message, Gian Host MAY reply in-thread by passing `root_id = incoming_message.id` or top-level (`root_id = null`) per Gian 0.8 UX rules.

### 7.7 Bot Wake & Routing Semantics (Host Responsibility)

The Gian-IM server is strictly a transport and persistence layer — it delivers `message.created` events to every connected device whose visibility set `V(D)` intersects `conversation.member_ids`. **Gian Host** (`packages/host`) decides when to wake locally hosted bots:

Let `LocalBots` be the set of active bots hosted on this device (`B.host_device_id == self.device_id && B.status == "active"`). On receiving a `message.created` event for conversation `C`:

1. **Self-Echo Avoidance (Mandatory)**:
   - NEVER wake bot `B` if `message.sender_member_id == B.id`.
   - When this Host sends a reply via `POST /v1/conversations/:id/messages` with `as_bot_id = B.id`, the echoed `message.created` event arrives with `sender_member_id = B.id` and `sender_device_id = self.device_id`. The Host uses it only to confirm/update local UI state and MUST NOT trigger another Bot turn.
2. **DM Wake Rule**:
   - If `C.kind == "dm"` and `B.id` is in `C.member_ids` and `message.sender_member_id != B.id`, wake `B`.
3. **Channel Wake Rule**:
   - If `C.kind == "channel"` and `B.id` is in `C.member_ids` and `message.mentions.includes(B.id)` and `message.sender_member_id != B.id`, wake `B`.
4. **Offboarded Guard**:
   - If `B.status != "active"`, never wake `B` and never send with `as_bot_id = B.id`.
5. **Loop Guard**:
   - If `sender.kind == "bot"` (a Bot mentioned another Bot), Gian Host SHOULD enforce a bounded consecutive bot-turn hop limit (e.g. max 5 consecutive bot messages without human intervention) to prevent infinite bot-to-bot ping-pong.

---

## 8. End-to-End Sequence Example

Scenario: Alice enrolls her Mac mini, onboards `reviewer-bot`, creates `#engineering` with Bob and `reviewer-bot`, Bob sends a message mentioning `@reviewer-bot` from his laptop, Alice's Mac mini receives the event, wakes `reviewer-bot`, and sends the Bot's reply.

```mermaid
sequenceDiagram
  autonumber
  participant Admin as Server Admin (CLI or /admin)
  participant Server as Gian-IM Server (Go + MySQL 8)
  participant AliceHost as Alice Host (Mac mini, @gian/im-client)
  participant BobHost as Bob Host (Laptop, @gian/im-client)

  Admin->>Server: Create one-time code (mode=new_human, handle=alice)
  Server-->>Admin: Plaintext code "GIAN-7K4M-9P2Q-X8RV" (shown once)

  Note over AliceHost: Generates Ed25519 keypair locally
  AliceHost->>Server: POST /v1/enroll {enrollment_code, public_key, device_label="Mac mini"}
  Server-->>AliceHost: 201 {device_id="dev_alice", member_id="mem_alice", ...}
  AliceHost->>Server: GET /v1/ws?after_seq=0 (Ed25519 signed headers)
  Server-->>AliceHost: {type:"hello", latest_seq:10, ...}

  Note over AliceHost: User creates Bot "reviewer-bot" in Gian
  AliceHost->>Server: POST /v1/bots {handle:"reviewer-bot", display_name:"Code Reviewer"}
  Server-->>AliceHost: 201 {bot:{id:"mem_bot1", host_device_id:"dev_alice", status:"active"}}
  Server-->>AliceHost: WS seq=11 member.updated (reason=onboarded)
  Server-->>BobHost: WS seq=11 member.updated (reason=onboarded)

  AliceHost->>Server: POST /v1/conversations {name:"engineering", member_ids:["mem_bot1","mem_bob"]}
  Server-->>AliceHost: 201 {conversation:{id:"conv_eng", ...}}
  Server-->>AliceHost: WS seq=12 conversation.created
  Server-->>BobHost: WS seq=12 conversation.created

  BobHost->>Server: POST /v1/conversations/conv_eng/messages {client_msg_id:"uuid-1", body:"@reviewer-bot check PR #12", mentions:["mem_bot1"]}
  Server-->>BobHost: 201 {message:{id:"msg_1", sender_member_id:"mem_bob", ...}}
  Server-->>BobHost: WS seq=13 message.created (msg_1)
  Server-->>AliceHost: WS seq=13 message.created (msg_1)

  Note over AliceHost: Routing check: conv_eng is channel, mentions includes mem_bot1,<br/>mem_bot1 is active & hosted on dev_alice, sender != mem_bot1 -> wake Bot!
  AliceHost->>Server: POST /v1/conversations/conv_eng/messages {client_msg_id:"uuid-2", root_id:"msg_1", body:"LGTM, 0 regressions.", as_bot_id:"mem_bot1"}
  Note over Server: Verifies mem_bot1.host_device_id == dev_alice && status == active
  Server-->>AliceHost: 201 {message:{id:"msg_2", sender_member_id:"mem_bot1", root_id:"msg_1"}}
  Server-->>AliceHost: WS seq=14 message.created (msg_2) [self-echo ignored by router]
  Server-->>BobHost: WS seq=14 message.created (msg_2) [rendered as thread reply from Code Reviewer]
```
