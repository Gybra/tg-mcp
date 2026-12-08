# Security policy

## Reporting a vulnerability

Do not open a public issue. Use GitHub's private reporting: **Security › Report a vulnerability** on this repository. Include the version (`tg-mcp version`), your operating system and the steps to reproduce. Never include your Telegram session, API credentials, API token, login codes, phone numbers or message contents.

Only the latest release is supported.

## What the bridge protects

- **Every outgoing message needs an approval** signed by the paired approver (the pi-tg extension) for that exact account, recipient, text and file. Approvals are single use, expire after 120 seconds and are checked by the bridge itself, whichever program calls it. See [docs/approval-protocol-v1.md](docs/approval-protocol-v1.md).
- **No retries of a send.** If a send is interrupted, the bridge reports that delivery is uncertain and never sends it again on its own.
- **No implicit account changes.** The bridge never joins chats, imports contacts, shows typing or online status, reacts, forwards, schedules or pays. The only change it makes while reading is the one Telegram's terms require: reading the latest messages of a chat marks it read, as opening it in a Telegram app does.
- **The local API** listens only on loopback (`127.0.0.1:8081` by default; an instance for another account on its own port from 8200 to 8299), requires a random 32-byte token on every request and rejects requests that come from web browsers or name another host.
- **Login secrets.** Phone numbers, login codes and 2FA passwords are read from the terminal or standard input, never from command arguments, and are not written to logs, files or events.
- **Files:** sending reads only regular files placed in the `outbox` folder. Downloads get generated names. Obvious credential files and PEM private keys are refused. Self-destructing media is not downloaded.
- **Data** is stored in the user's data directory with owner-only permissions. Logs contain no message contents, phone numbers, IDs, tokens or keys.

## What it does not protect against

- **Programs running as your user.** They can read the data directory, including the Telegram session, change the bridge or Pi, or write the approver file directly. Separate them with operating-system isolation if that matters to you.
- **Prompt injection.** Messages are untrusted text that the AI model reads. They can steer the model; approval makes sure nothing is sent without you, but you must read what you approve.
- **Data at rest.** Files are protected by permissions, not encrypted.
- **Account restrictions.** Telegram may limit accounts whose API use breaks its terms, for example by sending too much.

The full analysis is in [docs/threat-model.md](docs/threat-model.md).
