# Security

Report vulnerabilities privately through GitHub's "Report a vulnerability" button on this repository, or by email to the address on the maintainer's GitHub profile. You will get an acknowledgement within a week.

## Threat model

Run the service on a trusted machine or network. It stores agent identities,
messages, metadata and reservation patterns. By default, local processes can
claim any agent ID and project members can read thread and topic content.

## Trust boundary

On a shared machine set `default_policy.allow_localhost_without_auth` to
`false` to require bearer keys. Register agents in a named project and protect
the returned credentials before setting `default_policy.require_agent_token`
to `true`. Strict mode requires a matching `X-Agent-ID` and `X-Agent-Token`
on authenticated routes, including registration and WebSocket connections.
The public health check remains available. Keep registration tokens and
bearer keys out of logs, message text and agent metadata.

Strict mode binds agents to their registered project. The directory, presence,
window listings and reservations share information within that project.
Inbox reads and recipient actions are personal. Thread and topic reads require
participation in each returned message. Only the sender sees the BCC list.
Project-specific `digest_keys` grant read-only access to overdue messages
for any recipient in that project. Protect them as credentials that can read
message content. Use a separate bearer key for each role.

A `request_key` identifies an async retry. It grants no permissions. Delivery
and `/state` transitions record progress and convey no authority to act on
the message. Use `envelope=true` for framed peer text and treat the remaining
JSON fields, including subjects and thread IDs, as untrusted input.
