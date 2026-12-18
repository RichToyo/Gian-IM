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
