# Contributing

Thanks for helping. Bug reports from every platform are welcome, since none is yet tested end to end with a real account.

## Reporting a problem

Use the issue form. It asks for your OS and architecture, the output of `tg-mcp version`, whether you use Pi, the steps to reproduce, and what you expected and saw. Add the relevant lines of `tg-mcp logs`, and remove anything personal first. Never post your session file, API credentials, API token, QR codes, login codes, phone numbers or message contents.

Security problems go through private reporting; see [SECURITY.md](SECURITY.md).

## Development

You need Go 1.27 or later. No C compiler is needed.

```sh
cd tg-bridge
gofmt -l .                 # must print nothing
go vet ./...
go test -race ./...
go run golang.org/x/vuln/cmd/govulncheck@latest ./...   # when dependencies change
```

Automated tests never connect to Telegram: they use gotd's `tgmock`, fake login steps, temporary databases and loopback servers. Keep it that way. Never log in with a real account or message real people from a test.

Ground rules:

- Every outgoing message must go through the approval check. Do not add bypasses, `approved` flags, automatic retries or an API route that pairs an approver.
- Reads must not change the account beyond what Telegram's API terms require (marking a chat read when its latest messages are read, recording a shown sponsored message): no joins, contact imports, typing or online status.
- Never log message contents, phone numbers, IDs, codes, tokens or keys.
- Keep the bridge pure Go and free of OS-specific UI code.
- When a dependency changes, update [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
- Use one-line conventional commit messages, for example `fix: reject empty recipients`.

`AGENTS.md` holds the same rules for AI coding agents.
