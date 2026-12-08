# Events protocol v1

The bridge announces new messages and connection changes to local clients, so that a client such as the pi-messaging-bridge Pi extension can notify the user without polling. Events carry identifiers and states only, never message text, names or files: a client that wants the content reads it with the existing read routes.

The bridge never acts on an event. Sending still requires an approval for every message ([approval protocol v1](approval-protocol-v1.md)).

## Route

`GET /api/events` on the local API (loopback address and port shown by `tg-mcp status --json`, `api_port`), with the same rules as every other route: bearer token, `Host` equal to that address, no `Origin` or forwarding headers.

The response is `200` with `Content-Type: application/x-ndjson`: one JSON object per line, flushed as it happens, for as long as the connection stays open.

| Status | `error` | When |
|---|---|---|
| `401` / `403` | `unauthorized` | Missing or wrong token, or a browser or rebinding request |
| `429` | `busy` | Already 4 open streams |
| `503` | `offline` | The bridge is stopping |

## Events

The first line always reports the current state. Fields are exactly as listed.

| `type` | Fields | Sent when |
|---|---|---|
| `state` | `state` (`not_logged_in`, `connecting`, `online`, `offline`, `action_required`, `stopped`), `connected` (boolean) | First line, then whenever the state changes |
| `message` | `chat_id`, `message_id`, `date` (RFC 3339), `outgoing` (boolean) | Telegram delivered a new message, including messages missed while offline that Telegram replays on reconnect. Edits, deletions and service messages are not announced. |
| `ping` | – | Every 25 seconds without other events, so a client can detect a dead connection |

```
{"type":"state","state":"online","connected":true}
{"type":"message","chat_id":"user:1000002","message_id":"42","date":"2026-12-08T10:00:00Z","outgoing":false}
{"type":"ping"}
```

`chat_id` and `message_id` are the same identifiers the read tools return, so `get_message_context` or `list_messages` with `chat_id` gives the content. Reading the latest messages of a chat marks it read, as the read tools document. Clients must ignore unknown event types and unknown fields; later versions only add them.

## Delivery

- Events are not stored or replayed. A client that was disconnected misses what happened meanwhile and catches up with the read tools after it reconnects.
- The first `state` line is the latest state: no older state follows it.
- A client that does not read fast enough (64 pending events) is disconnected instead of slowing the bridge down; its pending events are dropped. It reconnects and catches up the same way.
- When the bridge stops, every stream ends.
