# API Reference

## Health

- `GET /health` -- Unauthenticated on the domain router. The server returns
  200 after committing a change to a single probe row, or 503 on storage
  failure or timeout (750 ms). Each successful check writes to the database.

## Authentication

The default configuration trusts local callers. Set
`default_policy.allow_localhost_without_auth` to `false` to require a project
bearer key locally as well as remotely. The separate
`default_policy.require_agent_token` switch defaults to `false`.

With strict mode enabled, send the registration's `agent_id` in `X-Agent-ID`
and its `token` in `X-Agent-Token` on every authenticated route. Missing,
unknown or mismatched credentials return 403. Register the first agents in
a named project before enabling strict mode. Strict registration itself requires
an authenticated agent in that project and rejects caller-supplied session IDs.
The project in a bearer key, query, path or message must agree with the registration.

An operator can instead send `Authorization: Bearer <digest-key>` alone on
`GET /api/inbox/{agent}/stale-acks`. Configure these credentials under
`projects.<project>.digest_keys`. Each must be distinct from project keys
and other digest keys. The server restricts this role to that project's
stale acknowledgments, including their message bodies.

## Agent Management

- `POST /api/agents` -- Register agent (auto-generates Culture ship name if none provided)
- `GET /api/agents?project=...&capability=...` -- List agents (filter by capability, comma-separated)
- `GET /api/agents/presence?repo=...&active_bead_id=...` -- Compact presence read model for agents working in a repo and/or on a Beads issue ([beads](https://github.com/steveyegge/beads) issue IDs)
- `POST /api/agents/{id}/heartbeat` -- Update last_seen
- `PATCH /api/agents/{id}/metadata` -- Merge metadata keys (PATCH semantics: incoming keys overwrite, absent keys preserved)
- `GET /api/agents/{id}/policy` -- Get contact policy
- `POST /api/agents/{id}/policy` -- Set contact policy (open, auto, contacts_only, block_all)

Strict mode scopes the directory and presence to the registered project.
Heartbeat, metadata and policy routes require the caller's own agent ID.

### Agent presence

`GET /api/agents/presence` exposes a compact read path over agent metadata so operators can ask "who is working on this bead/repo?" without scraping Discord or full agent records.

Query parameters:

- `project` -- Optional project scope. Bearer-key requests default to the key's project and cannot query another project.
- `repo` -- Optional exact repository path/name from metadata key `repo`.
- `active_bead_id` -- Optional exact Beads issue ID from metadata key `active_bead_id`.

Response:

```json
{
  "agents": [
    {
      "agent_id": "agent-123",
      "kind": "claude-code",
      "status": "active",
      "last_seen": "2026-04-29T20:58:00Z",
      "repo": "~/projects/Sylveste/core/intermute",
      "files": ["internal/http/handlers_agents.go"],
      "objective": "Add bead presence read model",
      "confidence": "reported",
      "active_bead_id": "sylveste-kgfi.2",
      "thread_id": "sylveste-kgfi.2"
    }
  ]
}
```

Notes:

- `kind`, `repo`, `files`, `objective`, `confidence`, `active_bead_id`, and `thread_id` are projected from agent metadata keys (`agent_kind`, `repo`, `files_touched`, `objective`, `active_bead_confidence`, `active_bead_id`, `thread_id`).
- `confidence` follows the producer metadata vocabulary: `reported`, `observed`, or `unknown`.
- `status` prefers producer metadata key `status` when present, then falls back to the agent record status.
- `files_touched` is expected to be a JSON-encoded string array; invalid or blank values project as an empty `files` array.
- Ambiguous candidate-only metadata is not guessed: an `active_bead_id` query only matches the singular `active_bead_id` metadata value, not `active_bead_candidates`.
- `thread_id` can use the Beads issue ID as the message/thread correlation handle.

## Messaging

- `POST /api/messages` -- Send message (supports to, cc, bcc, subject, topic, importance, ack_required)
- `GET /api/inbox/{agent}?since_cursor=...&limit=...` -- Fetch inbox
- `GET /api/inbox/{agent}/counts` -- Inbox total/unread counts
- `GET /api/inbox/{agent}/stale-acks?ttl_seconds=...&limit=...` -- Ack-required messages past TTL
- `GET /api/inbox/pokes?project=...&agent=...` -- List pending peer pokes (deferred live-delivery notifications)
- `POST /api/inbox/pokes/{message_id}/ack?project=...&agent=...` -- Mark a poke as surfaced
- `POST /api/messages/{id}/ack` -- Acknowledge message (body: `{"agent": "..."}`)
- `POST /api/messages/{id}/read` -- Mark as read (body: `{"agent": "..."}`)
- `POST /api/messages/{id}/state` -- Advance the recipient state
- `POST /api/broadcast` -- Broadcast to all project agents (rate-limited: 10/min/sender)
- `GET /api/topics/{project}/{topic}?since_cursor=...&limit=...` -- Topic-based message discovery

### Async retries

An example request body for `POST /api/messages` follows.

```json
{"project":"example","from":"sender","to":["recipient"],"body":"Review the change","transport":"async","request_key":"review-1","ack_required":true}
```

Use registered IDs in strict mode. The sender must match the caller for sends
and broadcasts. A nonempty `request_key` is valid only for async delivery,
which is the default. Each project, sender and distinct requested recipient
has its own key space. Repeated addresses are delivered once, with precedence
in the order `to`, `cc`, `bcc`.

Retry the original request, including recipient order and roles. The response
reuses the original `message_id`, `cursor`, delivery outcome and denied list.
The server checks the receipt before applying current contact policies.
A different body, metadata or recipient list with an overlapping key returns
409. A fully denied new request returns 403 and creates no receipt.
Unkeyed sends with strict mode off retain the legacy update behavior for
existing unkeyed IDs. Keyed messages cannot be overwritten by resending an ID.

### Recipient state and formatting

Each inbox item starts in `recorded`. Post `{"state":"read"}`,
`{"state":"accepted"}` or `{"state":"completed"}` to
`/api/messages/{id}/state`. Later milestones include earlier ones.
Repeated or earlier actions cannot lower the state. The legacy `/read` and
`/ack` routes correspond to read and accepted. Stale acknowledgments include
unaccepted `ack_required` messages older than the requested TTL. Use
`ttl_seconds=0` for all outstanding items.

In strict mode only the authenticated recipient may act. Any supplied
`agent` must match. Otherwise supply the recipient as `agent` in the body
or query and specify `project` when using local access. Legacy read and ack
calls outside strict mode remain best effort. A 200 alone does not prove
that a recipient record changed.

Set `envelope=true` to wrap `body` in inbox, stale acknowledgment, thread
and topic responses, and `last_body` in thread lists. The envelope escapes
header delimiters and body markers. Other JSON fields retain their original
values. Fetching messages never advances their state.

## Threads

- `GET /api/threads?agent=...&cursor=...&limit=...` -- List threads (DESC by last_cursor, default limit 50)
- `GET /api/threads/{thread_id}?cursor=...` -- Fetch thread messages

In strict mode the thread list uses the caller's ID. Thread and topic reads
include only messages the caller sent or received, including copies.
A conflicting `agent` query or lack of participation returns 403. Only
the sender can see the BCC list. Filtering precedes pagination.

## File Reservations

- `POST /api/reservations` -- Create reservation (glob pattern, exclusive/shared, TTL in minutes)
- `GET /api/reservations?project=...` or `?agent=...` -- List active reservations
- `GET /api/reservations/check?project=...&pattern=...&exclusive=...` -- Check conflicts without creating
- `DELETE /api/reservations/{id}` -- Release reservation (agent must match)

## Window Identity

- `GET /api/windows?project=...` -- List window identities for a project
- `POST /api/windows` -- Upsert a window identity (body: `project`, `window_uuid`, `agent_id`, `display_name`, optional `tmux_target`, `registration_token`)
- `DELETE /api/windows/{window_uuid}?project=...` -- Expire a window identity

## Domain (specs/epics/stories/tasks/insights/sessions/cujs)

- `GET /api/{entity}?project=...` -- List entities (supports status/filter params per entity)
- `POST /api/{entity}` -- Create entity
- `GET /api/{entity}/{id}?project=...` -- Get entity
- `PUT /api/{entity}/{id}` -- Update entity (optimistic locking via version field)
- `DELETE /api/{entity}/{id}?project=...` -- Delete entity

## WebSocket

- `WS /ws/agents/{agent_id}?project=...` -- Real-time message stream
