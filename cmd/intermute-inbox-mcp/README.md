# Thread inbox MCP server

Build with `go build ./cmd/intermute-inbox-mcp`. Run the executable directly
as a Linux T3 stdio server with one argument, the absolute path of a private
JSON registry. Use a trusted single-user host and a local Intermute service
with Inbox Contract v1 and `require_agent_token` enabled. The connector uses
IPv4 loopback, ignores proxies and refuses redirects.

## Provisioning

Register one distinct Intermute agent per thread in the same dedicated
project. Save the registration results outside the repository in an
owner-only file (0600, parent directory 0700). Never put credentials in MCP
settings, tool arguments, command lines or transcripts.

| Registry field | Value |
| --- | --- |
| `port` | Numeric Intermute port |
| `project` | Registered project name |
| `bearer` | Optional ordinary project key if loopback requires it |
| `threads` | Object keyed by exact T3 thread ID. Each value contains the registration's `agent_id` and `token` strings |

Keep the mapping stable across provider changes. Start fresh stdio processes
after registry changes. Bootstrap credentials before strict mode or register
through an authenticated agent in the same project. Never reuse session IDs.
The connector does no registration or credential rotation.

## Identity and limits

Use T3-managed, per-thread stdio processes. Leave `T3CODE_THREAD_ID` and
`T3CODE_MCP_SERVER` to the host. The adapter checks Linux process ancestry
on startup. Claude and Antigravity ACP children must match their provider's
thread ID. Codex uses a shared app-server without a thread ID and distinct
MCP children with the host marker and thread ID. Unknown launch shapes,
missing process metadata and missing registrations fail closed.

This depends on the host routing each stdio channel to exactly one thread.
Recheck that guarantee after provider upgrades. Process metadata can be
imitated and processes under the same account can read the same registry.
This protects against accidental misrouting and sender arguments. It cannot
authenticate a human or isolate mutually hostile processes.

## Tools

- `inbox_send(to, body, request_key)` stores one asynchronous message. Supply
  the destination thread ID, up to 64 KiB of text and a stable key up to
  512 bytes. After a lost reply retry exactly the same triple. A different
  body for that sender, recipient and key conflicts. A failed attempt says
  nothing about earlier attempts.
- `inbox_unread(cursor?)` returns untrusted messages in pages of ten inbox
  entries. Pass `next_cursor` as `cursor` while present, even for an empty
  page. Start at zero for a new scan. Listing leaves messages unread.
- `inbox_mark(message_id, state)` advances the recipient's receipt to
  `read`, `accepted` or `completed`. Keep the message ID for later updates.
  Acknowledgement never grants permission to carry out a request.

There is no wake operation, terminal injection, automatic polling or T3 API
client. Keep the endpoint and strict policy stable while the adapter runs.
The preflight checks for rejection without an agent token, but cannot
authenticate the local service or prevent a service replacement mid-call.
