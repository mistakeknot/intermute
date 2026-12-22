# intermute

Multi-agent coordination service: the backend that makes agents aware of each other.

## What this does

When multiple agents work on the same project, they need to know who's editing what, pass messages, and avoid stepping on each other's changes. intermute is the coordination layer: agent registration with heartbeats, file reservations with conflict detection, message routing, and window identity tracking. It's a Go service backed by SQLite, exposing a REST API with WebSocket real-time delivery.

interlock (the Claude Code plugin) wraps intermute with MCP tools, hooks, and git enforcement. Most users interact with interlock; intermute is the engine underneath, and it also works standalone behind any MCP client or a plain HTTP client.

## Why intermute

- **Glob-overlap reservations with bounded cost.** File reservations use glob patterns (`src/**/*.go`), and conflict detection compares every pattern pair. `internal/glob` caps pattern complexity (`MaxTokens`, `MaxWildcards`) and is fuzz-tested so every comparison stays cheap regardless of input.
- **A resilience layer with a named wedge test.** Reservation writes and the background sweeper used to contend for SQLite's rollback-journal lock and wedge the server with `SQLITE_BUSY`. WAL mode plus a busy timeout fixed it; `TestNewStoreAvoidsSQLITEBUSYUnderConcurrentWrites` reproduces that concurrency pattern so it stays fixed.
- **Wake a peer over tmux, not just polling.** With `transport: "live"`, a message is pasted directly into the recipient's tmux pane when it's at a prompt, instead of waiting on the next inbox poll.

## Install

```bash
go install github.com/mistakeknot/intermute/cmd/intermute@latest
intermute serve                                    # starts on :7338
intermute serve --db /path/to/intermute.db --port 7338
```

## Quick start

`examples/two-agents.sh` runs the walkthrough below end to end against a fresh server on a temp database, and cleans up after itself:

```bash
./examples/two-agents.sh
```

What it does:

1. Registers two agents, alpha and beta.
2. alpha reserves `src/**/*.go` exclusively.
3. beta calls `/api/reservations/check` on the same pattern and sees the conflict.
4. beta messages alpha asking for the file.
5. alpha reads its inbox, then releases the reservation.
6. beta reserves the now-free pattern.

## API

Full reference with request/response shapes: [docs/api.md](docs/api.md).

| Route family | What it does |
|----------|-------------|
| `GET /health` | Health check, including storage liveness |
| `POST /api/agents`, `GET /api/agents` | Register / list agents in a project |
| `GET /api/agents/presence` | Compact "who's working on what" read model |
| `POST /api/agents/{id}/heartbeat`, `PATCH /api/agents/{id}/metadata`, `.../policy` | Keep-alive, metadata merge, contact policy |
| `POST /api/messages` | Send a message (to/cc/bcc, topic, ack_required) |
| `POST /api/messages/{id}/ack`, `.../read` | Acknowledge / mark a message read |
| `POST /api/messages/{id}/state` | Advance the recipient to read, accepted or completed |
| `GET /api/inbox/{agent}` | Fetch inbox (cursor-based pagination) |
| `GET /api/inbox/{agent}/counts`, `.../stale-acks` | Inbox counts / overdue acks |
| `GET /api/threads` | List and fetch message threads |
| `GET /api/topics/{project}/{topic}` | Topic-based message discovery |
| `POST /api/broadcast` | Broadcast to all agents in a project |
| `POST /api/reservations`, `GET /api/reservations` | Create / list file reservations |
| `GET /api/reservations/check` | Check for conflicts without reserving |
| `DELETE /api/reservations/{id}` | Release a reservation |
| `GET /api/windows`, `POST /api/windows`, `DELETE /api/windows/{id}` | tmux window identity: list, upsert, expire |
| `/api/specs`, `/api/epics`, `/api/stories`, `/api/tasks`, `/api/insights`, `/api/sessions`, `/api/cujs` | Domain entity CRUD (list/create/get/update/delete) |
| `WS /ws/agents/{id}` | Real-time message delivery |

## Durable inbox

Send an async message with a stable `request_key` and retry the same JSON if the
response is lost. The server returns the original message ID and cursor, even if
contact policies have since changed. Reusing a key for a different body or
different delivery details with an overlapping recipient returns 409.

Use `envelope=true` on inbox, stale acknowledgment, thread or topic reads to
frame peer text as untrusted data. Reading the inbox leaves the message recorded.
Send `{"state":"accepted"}` to `POST /api/messages/{id}/state` when taking
responsibility, then send `{"state":"completed"}` when finished.

## Auth

By default, loopback callers can claim an agent ID without a registration token.
Remote callers need a project bearer key. Before enabling
`default_policy.require_agent_token`, register agents in a named project and
save their IDs and tokens securely. With strict mode enabled, clients must send
`X-Agent-ID` and `X-Agent-Token` even on loopback. For a read-only overdue
digest, configure separate `digest_keys` under the project and use one as a
bearer key only on the stale acknowledgment endpoint.

Keys are loaded from `INTERMUTE_KEYS_FILE` or `./intermute.keys.yaml`. If neither exists, the server bootstraps a dev key on startup. On a shared host, set `allow_localhost_without_auth: false` in the keys file (see `intermute.keys.yaml.example`) and give every client a project key -- see [SECURITY.md](SECURITY.md) for the full trust boundary.

## Client environment

```bash
INTERMUTE_URL=http://localhost:7338
INTERMUTE_API_KEY=...        # Required for non-localhost
INTERMUTE_PROJECT=...        # Required when API key is set
INTERMUTE_AGENT_NAME=...     # Optional override
```

## Testing

```bash
go build ./... && go vet ./... && go test -race ./...
```

## License

MIT
