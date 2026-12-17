# Remote Web API V1 contract

Status: frozen on Day 0. Existing fields and endpoint meanings are stable; future changes must be additive. `packages/im-web/src/api/contract.ts` in Gian-Dev is the TypeScript mirror.

## Conventions

- Web routes use the `/v1/web` prefix. JSON timestamps are RFC 3339 UTC strings, IDs are strings, and sequence numbers are unsigned 64-bit integers.
- Login is multi-company only. Owner login sends `company`, `password`, and exactly one of `totp_code` or `recovery_code` in one request. Member login additionally sends `identifier`. Company existence and individual credential failures are never disclosed.
- The browser may persist only the last company name, never passwords, TOTP codes, or recovery codes.
- Sessions use `__Host-gian_im=<opaque>; Path=/; HttpOnly; Secure; SameSite=Lax` with no `Domain`. Idle expiry is 30 minutes and absolute expiry is 12 hours.
- Every write requires an exact trusted `Origin` match. Authenticated writes also require `X-CSRF-Token` matching the session token. WebSocket upgrade requires the cookie and exact `Origin`; authentication failure closes with `4401`.
- Recovery-code login atomically consumes the code, revokes all prior Web sessions, returns `must_rebind_totp=true`, and permits only TOTP rebind until completed. Successful rebind rotates recovery codes.
- `GET /v1/web/session` is authoritative for `capabilities`. A missing capability hides its feature completely. Values: `reactions`, `attachments`, `unread`, `also_send`, `asks`, `home`, `threads`, `search`, `edit`, `receipts`.
- V1 excludes forward, passkeys, Web Push, bot management, Agent Session, Terminal, Git, local file opening, message deletion, inline pin, Later, and translation.
- Authentication, rate limiting, CSRF, Origin, and Owner middleware must run before each handler. The Day 0 registration functions intentionally add no routes.

Auth column values: `public` (no session), `session`, `restricted` (rebind-only session), `owner` (active human Owner), and `device` (signed Desktop device). All session writes require CSRF; all writes require Origin. `TOTP` marks an additional six-digit re-verification body field.

## Authentication and profile

| Method | Path | Auth | Request -> response |
|---|---|---|---|
| GET | `/v1/web/auth/config` | public | -> `AuthConfigResponse`; `mode` is always `multi` |
| POST | `/v1/web/auth/bootstrap/verify-token` | public | `BootstrapVerifyTokenRequest` -> `SetupResponse` |
| POST | `/v1/web/auth/bootstrap` | public | `BootstrapRequest` -> `SetupResponse`; no session before TOTP |
| POST | `/v1/web/auth/register/verify-invite` | public | `RegisterVerifyRequest` -> `SetupResponse` |
| POST | `/v1/web/auth/register` | public | `RegisterRequest` -> `SetupResponse`; no session before TOTP |
| POST | `/v1/web/auth/login` | public | `LoginRequest` -> `LoginResponse`; sets cookie |
| POST | `/v1/web/auth/totp/setup` | setup or restricted | `TOTPSetupRequest` -> `TOTPSetupResponse` |
| POST | `/v1/web/auth/totp/confirm` | setup or restricted | `TOTPConfirmRequest` -> `TOTPConfirmResponse` |
| POST | `/v1/web/auth/totp/rebind` | session | `TOTPRebindRequest` -> `TOTPSetupResponse`; current password and TOTP |
| POST | `/v1/web/auth/recovery/regenerate` | session | `RecoveryRegenerateRequest` -> `RecoveryRegenerateResponse` |
| GET | `/v1/web/session` | session | -> `SessionResponse` |
| POST | `/v1/web/session/refresh` | session | empty -> `SessionResponse`; rotates token, preserves absolute expiry |
| POST | `/v1/web/auth/logout` | session | empty -> `EmptyResponse`; clears cookie |
| POST | `/v1/web/auth/revoke-all` | session + TOTP | `TOTPConfirmation` -> `EmptyResponse`; revokes all own sessions including current |
| GET | `/v1/web/members` | session | -> `MembersResponse`; visibility-filtered |
| PATCH | `/v1/web/members/me` | session | `UpdateProfileRequest` -> `MemberResponse` |

## Conversations and messages

`C` means `/v1/web/conversations/{id}`. List messages accepts `before_id` or `after_id`, optional `root_id`, and `limit=1..100`. Message creation accepts empty `body` only when attachments are present. `client_msg_id` is the idempotency key and must be reused on retries. `as_bot_id` is never accepted from Web clients.

| Method | Path | Auth | Request -> response |
|---|---|---|---|
| GET | `/v1/web/conversations` | session | -> `ConversationsResponse` |
| POST | `/v1/web/conversations` | session | `CreateConversationRequest` -> `ConversationResponse` |
| POST | `/v1/web/conversations/dm` | session | `CreateDMRequest` -> `ConversationResponse`; creates or reuses |
| GET | `C` | session | -> `ConversationResponse` |
| PATCH | `C` | session | `UpdateConversationRequest` -> `ConversationResponse` |
| GET | `/v1/web/channels/discoverable?q=` | session | -> `ConversationsResponse` |
| POST | `C/join` | session | empty -> `AddMembersResponse` |
| POST | `C/members` | session | `MembersRequest` -> `AddMembersResponse` |
| DELETE | `C/members/{memberId}` | session | empty -> `RemoveMemberResponse` |
| GET | `C/messages` | session | -> `MessagesResponse` |
| POST | `C/messages` | session | `SendMessageRequest` -> `MessageResponse` |
| PATCH | `C/messages/{messageId}` | session + `edit` | `EditMessageRequest` -> `MessageResponse`; own messages only |
| POST | `C/read` | session | `MarkReadRequest` -> `ReadCursorResponse`; monotonic |
| POST | `C/threads/{rootId}/read` | session + `unread` | `MarkReadRequest` -> `ReadCursorResponse`; monotonic |
| POST | `C/threads/{rootId}/follow` | session + `threads` | `ThreadFollowRequest` -> `EmptyResponse` |
| POST | `C/attachments` | session + `attachments` | multipart `file` -> `AttachmentResponse` |
| GET | `C/attachments/{attachmentId}` | session + `attachments` | -> authenticated bytes; membership checked |
| PUT | `C/messages/{messageId}/reactions` | session + `reactions` | `ReactionRequest` -> `ReactionsResponse`; idempotent |
| GET | `C/messages/{messageId}/reactions` | session + `reactions` | -> `ReactionsResponse` |
| GET | `C/search?q=&cursor=` | session + `search` | -> `SearchResponse` |
| GET | `/v1/web/home` | session + `home` | -> `HomeResponse` |
| GET | `/v1/web/threads?cursor=` | session + `threads` | -> `ThreadsResponse` |

## Sync

| Method | Path | Auth | Request -> response |
|---|---|---|---|
| GET | `/v1/web/events?after_seq=&limit=` | session | -> `EventsResponse`; visible events only, serial catch-up |
| GET | `/v1/web/ws?after_seq=` | session | WebSocket wake-up stream; clients still catch up through `/events` |

Event envelope: `{seq,type,conversation_id,message_id,data,created_at}`. Clients deduplicate by `seq` and advance their watermark only after successful application; sequence gaps are valid. Frozen event types are `message.created`, `message.updated`, `conversation.created`, `conversation.updated`, `member.updated`, `read.updated`, `reaction.updated`, `attachment.created`, `attachment.updated`, `attachment.deleted`, `ask.updated`, `ask.answered`, `ask.acked`, `ask.expired`, `ask.cancelled`, and `receipt.updated`.

`Message.kind=security_notice` is reserved for server-created private security notices. `kind=ask` is backed by an `im_asks` record, never parsed from Markdown. Both kinds require their structured data; user-supplied text cannot create either card.

## Asks

| Method | Path | Auth | Request -> response |
|---|---|---|---|
| POST | `/v1/asks` | device | `PublishAskRequest` -> `AskResponse`; publish to recipient's DM |
| POST | `/v1/web/asks/{id}/answer` | session + `asks` | `AnswerAskRequest` -> `AskResponse`; same `answer_id` retries return same result |
| GET | `/v1/asks/pending` | device | -> `PendingAsksResponse`; source device's answered/unacknowledged asks |
| POST | `/v1/asks/{id}/ack` | device | `AckAskRequest` -> `AskResponse`; confirms Host processing |

A conflicting answer returns `409 ALREADY_ANSWERED` with the final `AskResponse`. Only the target recipient may answer. `awaiting_device` becomes `answered` only after Host acknowledgement.

## Company Admin

All routes require `owner`, CSRF, and exact Origin. Admin never exposes private message content. `A` means `/v1/web/admin`.

| Method | Path | Auth | Request -> response |
|---|---|---|---|
| GET | `A/members?q=&role=&status=&cursor=` | owner | -> `AdminMembersResponse` |
| GET | `A/members/{id}/devices` | owner | -> `DevicesResponse` |
| GET | `A/members/{id}/sessions` | owner | -> `WebSessionsResponse` |
| POST | `A/devices/{id}/revoke` | owner | empty -> `EmptyResponse` |
| POST | `A/sessions/{id}/revoke` | owner | empty -> `EmptyResponse` |
| POST | `A/members/{id}/offboard` | owner + TOTP | `OffboardRequest` -> `EmptyResponse`; keeps history, revokes access, disables Bots |
| POST | `A/sessions/revoke-all` | owner + TOTP | `TOTPConfirmation` -> `EmptyResponse`; company-wide including caller |
| GET | `A/invites?status=&cursor=` | owner | -> `InvitesResponse` |
| POST | `A/invites` | owner | `CreateInviteRequest` -> `CreateInviteResponse`; plaintext code returned once |
| POST | `A/invites/{id}/revoke` | owner | empty -> `EmptyResponse` |
| GET | `A/channels?cursor=` | owner | -> `AdminChannelsResponse` |
| POST | `A/channels` | owner | `CreateConversationRequest` -> `ConversationResponse` |
| PATCH | `A/channels/{id}` | owner | `UpdateConversationRequest` -> `ConversationResponse` |
| POST | `A/channels/{id}/archive` | owner | empty -> `ArchiveChannelResponse`; reversible |
| DELETE | `A/channels/{id}` | owner + TOTP | `DeleteChannelRequest` -> `EmptyResponse`; soft delete |
| POST | `A/channels/{id}/members` | owner | `MembersRequest` -> `AddMembersResponse` |
| DELETE | `A/channels/{id}/members/{memberId}` | owner | empty -> `RemoveMemberResponse` |
| GET | `A/bots` | owner | -> `BotsResponse`; overview only |
| PATCH | `A/bots/{id}/external-channels` | owner | `ExternalChannelsRequest` -> `BotResponse`; pending until Host confirms |
| GET | `A/audit?actor=&action=&from=&to=&cursor=` | owner | -> `AuditResponse`; redacted, append-only |
| GET | `A/settings` | owner | -> `SettingsResponse` |
| PATCH | `A/settings` | owner | `UpdateSettingsRequest` -> `SettingsResponse` |
| POST | `A/settings/logo` | owner | multipart `logo` -> `SettingsResponse`; validated image |
| DELETE | `A/settings/logo` | owner | empty -> `SettingsResponse` |

The last Owner cannot be removed or demoted, and an Owner cannot offboard themselves. Web registration and Desktop enrollment invite purposes are not interchangeable.

## Errors

Error envelope: `{error:{code,message,details?}}`. Canonical codes and statuses:

| Code | HTTP | Meaning |
|---|---:|---|
| `INVALID_CREDENTIALS` | 401 | Any failed company, identifier, password, TOTP, or recovery credential |
| `SESSION_EXPIRED` | 401 | Idle or absolute session expiry |
| `SESSION_REVOKED` | 401 | Session explicitly revoked |
| `TOTP_REBIND_REQUIRED` | 403 | Restricted session attempted a non-rebind operation |
| `FORBIDDEN` | 403 | Authenticated but not permitted |
| `INVITE_INVALID` | 400 | Invite missing, expired, revoked, consumed, or wrong purpose |
| `VALIDATION_ERROR` | 400 | Invalid fields or query parameters |
| `NOT_FOUND` | 404 | Missing resource, including concealed inaccessible resources |
| `ALREADY_INITIALIZED` | 409 | Owner bootstrap already completed |
| `ALREADY_ANSWERED` | 409 | Ask has a final answer; include final state |
| `CONFLICT` | 409 | Other state or uniqueness conflict |
| `RATE_LIMITED` | 429 | Retry later; include `Retry-After` and optional details |

## Migration reservations

The repository has `001_init.sql`, `002_idempotency_keys.sql`, and `003_profile_and_channel_discovery.sql`; `003` is latest. Reserve exactly:

- `004_web_identity.sql`, `005_web_sessions.sql`: T1 identity and sessions.
- `006_admin.sql`: T3 Company Admin.
- `007_messages_ext.sql`, `008_unread.sql`: T2 attachments, reactions, and unread cursors.
- `009_im_asks.sql`: T5 ask bridge.

## Existing routes and wiring

Existing signed-device routes remain under `/v1` in `server/internal/api`; existing `/admin` HTML uses a separate cookie and must not be reused for Web authorization. The Web API wraps the same business rules where possible but uses human sessions, forbids `as_bot_id`, and adds Web visibility checks. Existing Desktop routes and their event consumers must remain backward compatible.

`webapi.Register(mux, deps)` is ready for wiring from the server composition root. Day 0 deliberately does not call it, so no existing route behavior changes. Track owners implement only their designated `register_*.go` files: T1 auth/sync, T2 messaging, T3 admin, and T5 asks.
