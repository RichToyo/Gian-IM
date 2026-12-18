# ADR: one IM core, two storage adapters

Status: accepted. Phase 1 adds the Go domain and local SDK; it does not change V1.

## Ownership and modules

Keep the SDK and service in Gian-IM. Gian imports
`github.com/RichToyo/Gian-IM/pkg/sdk` from the root module. The nested
`server` module stays independent until Phase 2, when it will require the root
module and call the same `pkg/core`. Test both modules separately.

`pkg/contract` defines wire values and policy without HTTP or database imports.
Core owns validation, membership permissions, idempotency and event semantics.
Both SQLite (local, CGO, no FTS required) and MySQL (cloud, Phase 2) implement
`pkg/store.Store` and must pass `storetest.Run`. A transaction commits state,
operation receipt and ordered events together. Reuse the same actor, scope,
command and key on retry. Changed input with the same key is a conflict.
Read events by company and exclusive sequence watermark; gaps are valid.
Private drafts, Later items and follows are member-scoped, not broadcast.

## One API and projection

Use one canonical cloud API for every client, not divergent `/v1/*` and
`/v1/web/*` semantics. The server authenticates actors and filters reads,
including events, before exposing the trusted core. Transport adapters must not
fork domain rules. A thread reply is one message row with `root_id` and
optionally `also_send = true`. Main: `root_id IS NULL OR also_send = 1`.
Thread: `id = :root OR root_id = :root`. Both projections share edits,
reactions and tombstones.

## Dynamic A+ fallback

Online, every conversation goes directly to the server; there is no local/cloud
switch. Model A remains one bot per DM. Offline, Gian evaluates current
membership on every send. Only the human Owner plus one or more bots hosted
on this machine qualify. Unknown placement or any remote participant means
read-only. Presence is not placement. Never edit or delete offline.

For eligible conversations Gian appends only `SendMessage`, marks it pending,
then wakes the local bot. Replay the durable FIFO on reconnect with unchanged
`client_msg_id`. Acknowledgement reconciles the pending row, not a second
message. Record terminal 4xx failures and advance; network and 5xx failures
retain the head for retry. PA bot wake, steer and queue, MCP tools,
`pa.active_origin` and local agent sessions remain in Gian.

Phase 1 provides the eligibility check, in-process service subscriptions and
remote auth/queue interfaces. The local client is a direct domain adapter,
not an offline mode. Phase 2 wires HTTP/WS, replay, MySQL and server migration.

## Phase 2a: canonical V2 transport

The nested server module now imports the root via a local replace. Build
the server image from the repository root with
`docker build -f server/Dockerfile .`. V2 is **off by default**. With
`GIAN_IM_V2_ENABLED=true`, the existing MySQL pool backs a separate
`im_v2_` schema. Enable auto-migration for first setup or run
`mysql.New(pool).Migrate(ctx)` separately. No V1 data is imported.
The adapter uses InnoDB and takes a singleton counter lock before receipt
lookup. This trades write concurrency for commit ordering across processes.
Use a fresh disposable MySQL 8 database for `GIAN_IM_TEST_MYSQL_DSN`:
conformance cases roll back, but schema installation persists.
Ask storage is available via GetAsk and the transaction's PutAsk extension;
there are no Phase 1 core Ask commands or public V2 Ask endpoints yet.

Use the same signed requests as V1 devices (including the exact query
string) or active web sessions with existing Origin and CSRF protections.
Devices need a web identity mapping to obtain a company. Auth determines the
company and actor, never a role from the request. The server bridge does not
issue or accept bearer tokens; the SDK also supports bearer-based deployments
with a different Authenticator.

All paths below are relative to `/v2/`. GET returns the corresponding JSON
value or list. POST takes the matching contract command and returns the
created conversation, sent message or JSON null. Errors are
`{code,message,retryable}`. Include `conversation_id` on scoped reads,
`member_id` for individual member, cursor and private reads,
`message_id` for one message and `root_id` to select a thread.

- GET: conversations, conversation, members, member, messages, message,
  pins, read, threads/read, later, drafts, threads/follows.
- POST: conversations/create, conversations/update, conversations/delete,
  members/upsert, members/remove, messages/send, messages/edit,
  messages/delete, reactions/toggle, pins/set, read, threads/read,
  threads/read-all, later/set, drafts/save, threads/follow.
- GET events/latest returns the company watermark. GET
  `events?after_seq=0&limit=100` returns visible events in ascending order
  (limit 1..1000). GET ws upgrades to live JSON events, one per frame.
  Subscribe before catching up; deduplicate by Seq. Notifications are
  process-local; use catch-up on reconnect and for multi-instance deployments.

For Gian, provide RemoteConfig.SignRequest for HTTP and WS, a separate
`sqlitequeue.Open` file per server/company/account in private storage,
and one active Remote per queue. Never reuse a client after changing accounts.
Refresh ListMembers to warm the in-memory placement cache after startup
and after membership or conversation changes. Unknown membership fails
closed. Supply the current Actor and a stable ClientMsgID. OnPending runs
after durable enqueue. Call FlushOfflineQueue on reconnect and retry with
backoff on transient failures; new sends also drain older pending work first.
OnDelivered reconciles by ClientMsgID. OnFailed reports quarantined commands
retained in Queue.Failures. A crash can interrupt callbacks; use event
catch-up and queue state for recovery. The queue stores commands, not tokens.
Bot wake, membership directory mapping, and account lifecycle remain Gian
integration responsibilities.
