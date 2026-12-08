# tg-mcp

*Unofficial Telegram bridge for AI agents.*

Read and search your Telegram conversations from an AI coding agent, and send messages only after you approve each one.

tg-mcp is a small program, the *bridge*, that logs in to your personal Telegram account as a new device, like Telegram Desktop. It reads your chats on demand and serves them to AI agents through the [Model Context Protocol](https://modelcontextprotocol.io) (MCP). It is built for [Pi](https://pi.dev) together with the [pi-tg](https://github.com/Gybra/pi-tg) extension, which lets you review every outgoing message inside Pi. No bot is needed and nothing is added to your groups.

> **Unofficial.** This project is not affiliated with, endorsed by or supported by Telegram. It uses [gotd/td](https://github.com/gotd/td), an independent implementation of Telegram's MTProto protocol, with API credentials that you create yourself. Using the Telegram API is subject to [Telegram's API Terms of Service](https://core.telegram.org/api/terms); read them before you use this program, including the section on using data with AI technologies.

## Before you use it: Telegram's API terms

tg-mcp is an unofficial client. Every user creates their own API credentials on my.telegram.org and, by doing so, accepts [Telegram's API Terms of Service](https://core.telegram.org/api/terms). Read them, in particular:

- **§1.5:** data obtained from Telegram may not be used to train, fine-tune or otherwise develop, enhance or deploy artificial intelligence technologies. tg-mcp never trains or improves any model, but it does pass the messages you ask about to the AI model you use. Whether that is acceptable under §1.5 is your judgment, and your responsibility as the owner of the API credentials.
- **§4:** Telegram may contact the owner of API credentials about a breach and withdraw their API access if it is not fixed.

To follow the rest of the terms, tg-mcp marks a chat read when you read its latest messages, as opening it in a Telegram app does (§1.4), shows the sponsored message of a channel together with its posts (§3.3), and keeps "Telegram" out of its name (§2.3).

## Platform support

| Platform | Status |
|---|---|
| macOS (Apple Silicon) | **Tested** with a real account: setup from Pi (API credentials, QR login), reading chats and history from before the login, paging, search, approved text, file and voice messages to Saved Messages, a declined send, voice message download, crash restart, stop, network loss and recovery, a session ended from another device and the new login, running next to whatsapp-mcp. Not yet checked: phone-number login, autostart after a reboot, uninstall. |
| macOS (Intel) | Developed for it, not tested yet. |
| Linux (x86-64, ARM64) | Developed for it, not tested yet. |
| Windows (x86-64) | **Experimental.** Developed for it, not tested yet. |

If you try it, please [open an issue](https://github.com/Gybra/tg-mcp/issues/new/choose) with what worked and what did not.

## What it does

- **Read:** search people, list chats (private chats, Saved Messages, groups, supergroups and channels), list and search messages with filters and pages, get the messages around a message, find the groups you share with someone, and download received photos and files, including voice messages, to a private folder.
- **Send:** text messages, files and voice messages, each only after a human approves that exact message.
- **Run in the background:** optionally start at login, reconnect after network outages, catch up on missed updates and stop cleanly.
- **Announce new messages:** local clients can follow new messages and connection changes on the local API, without polling. Events carry identifiers only, never message text. See [docs/events-protocol-v1.md](docs/events-protocol-v1.md).

No agent can send on its own: the bridge refuses any message without a valid approval, whichever program asks.

Reads ask Telegram when the bridge is connected, so older history is available within Telegram's limits. A small local cache (the latest 500 messages per chat seen by the bridge) answers when Telegram is not reachable; every result says whether it came from `telegram` or from the `cache`. Self-destructing messages are never cached, and deleted messages are removed from the cache.

Like a Telegram app, reading the latest messages of a chat marks it read, and reading a channel also returns the sponsored message Telegram shows there, labeled as such. Older pages and searches mark nothing.

What it does not do: it never joins chats, imports contacts, shows you online or typing, reacts, forwards, schedules or pays for messages. It does not read secret chats, which exist only on the devices that started them. It cannot send into forum topics: sending to a group organized in topics is refused rather than risk the wrong topic.

## Install

**With Pi (recommended):** install the extension and run `/telegram-setup` in Pi. It guides you through everything: it downloads the bridge and checks its checksum, explains how to create your API credentials, logs you in with a QR code or your phone number, and asks whether to start the bridge at login. See [pi-tg](https://github.com/Gybra/pi-tg).

**Manually:** download the file for your system from [Releases](https://github.com/Gybra/tg-mcp/releases), for example `tg-mcp-darwin-arm64`, and check it against `SHA256SUMS`:

```sh
shasum -a 256 -c SHA256SUMS --ignore-missing     # macOS
sha256sum -c SHA256SUMS --ignore-missing         # Linux
gh attestation verify tg-mcp-darwin-arm64 --repo Gybra/tg-mcp   # optional: check it was built by this repository's CI
```

Then make it executable (`chmod +x`), put it somewhere permanent, such as `~/.local/bin/tg-mcp`, and run `tg-mcp setup`. The binaries are not signed by Apple: on macOS, a file downloaded with a browser is blocked by Gatekeeper until you run `xattr -d com.apple.quarantine ~/.local/bin/tg-mcp`. The Pi extension's download is not affected.

**From source:** with Go 1.27 or later:

```sh
cd tg-bridge
go build -o tg-mcp .
```

## Your API credentials

Telegram requires every program that logs in to an account to have its own API credentials. You create them once, for free:

1. Open [my.telegram.org](https://my.telegram.org) and log in with your phone number. The code arrives in your Telegram app.
2. Click **API development tools**.
3. Fill in App title (for example `tg-mcp`), Short name (for example `tgmcp`) and Platform `Desktop`, then **Create application**.
4. Copy **App api_id** (a number) and **App api_hash** (32 characters).

`tg-mcp setup` (or `/telegram-setup` in Pi) asks for them and stores them in a private file. They are yours: keep them private and do not share them.

## Log in

`tg-mcp setup` offers two ways:

- **QR code:** on your phone, open Telegram › Settings › Devices › Link Desktop Device and scan the code shown in the terminal or in Pi. A new code appears every 30 seconds or so.
- **Phone number:** enter your number with its country code, then the code Telegram sends you (usually in your Telegram app, sometimes by SMS or call).

If your account has two-step verification, you are then asked for its password, without echoing it. The new session appears under Settings › Devices as `tg-mcp`. You can end it there at any time; the bridge then asks you to log in again and never deletes data on its own.

## Commands

```
tg-mcp setup               Store API credentials, log in and choose autostart (interactive)
tg-mcp status [--json]     Is the bridge running, is Telegram logged in
tg-mcp start | stop | restart
tg-mcp logs [-n LINES]
tg-mcp autostart enable|disable
tg-mcp login [--method qr|phone]
tg-mcp logout              End this computer's Telegram session
tg-mcp uninstall [--purge] [--logout]
tg-mcp mcp                 MCP server over stdio, for MCP clients

Any command: tg-mcp --instance NAME <command>, for another account
```

## Several Telegram accounts

Each Telegram account needs its own bridge. Put `--instance NAME` before any command to use another account, for example `tg-mcp --instance work setup`. The name uses lowercase letters, digits and hyphens. Without the flag, tg-mcp uses the default account, exactly as before.

Each instance has its own data directory next to the default one (`tg-mcp-work`), with its own API credentials and session, its own autostart service and its own local port. When its credentials are stored, an instance takes the first free port from 8200 to 8299 and records it as `api_port` in its `config.json`. `status --json` shows it. An MCP client runs `tg-mcp --instance work mcp`.

## Autostart

Autostart is optional and off unless you turn it on. It uses your system's per-user service manager and never needs administrator rights:

- **macOS:** a LaunchAgent in `~/Library/LaunchAgents/io.github.gybra.tg-mcp.plist`.
- **Linux:** a systemd user unit, `~/.config/systemd/user/tg-mcp.service`. It runs while you are logged in. To keep it running after you log out, enable lingering yourself with `loginctl enable-linger`. Without systemd, run `tg-mcp start` after logging in.
- **Windows:** a Task Scheduler task named `tg-mcp` that starts at logon.

An instance's service has the instance name appended: `io.github.gybra.tg-mcp.work`, `tg-mcp-work.service`, `tg-mcp-work`.

After a crash the service manager restarts the bridge, with a delay to avoid restart loops. `tg-mcp stop` stops it until the next login or `start`. `tg-mcp autostart disable` removes the service.

## Use with MCP clients

The MCP server runs on demand: the client starts `tg-mcp mcp` and talks to it over stdio, while the bridge keeps running in the background.

**Pi:** handled by pi-tg. **Other clients:** for example in `mcp.json`:

```json
{ "mcpServers": { "telegram": { "command": "/absolute/path/to/tg-mcp", "args": ["mcp"] } } }
```

Without the pi-tg extension, other clients can read and search, but every send is refused because nothing can approve it.

The twelve tools are `search_contacts`, `list_messages`, `list_chats`, `get_chat`, `get_direct_chat_by_contact`, `get_contact_chats`, `get_last_interaction`, `get_message_context`, `download_media`, `send_message`, `send_file` and `send_audio_message`. Chats and people are identified by typed IDs such as `user:123`, `chat:456` and `channel:789`; a message by its chat and message ID. Names and usernames are never used as identities.

To send a file, copy it into the `outbox` folder inside the data directory first, then ask the agent to send it by file name. Attachments are limited to 50 MiB and downloads to 512 MiB.

| OS | Data directory |
|---|---|
| macOS | `~/Library/Application Support/tg-mcp` |
| Linux | `$XDG_DATA_HOME/tg-mcp`, by default `~/.local/share/tg-mcp` |
| Windows | `%LOCALAPPDATA%\tg-mcp` |

The bridge's API listens on `127.0.0.1:8081`, so it can run next to [whatsapp-mcp](https://github.com/Gybra/whatsapp-mcp) on port 8080. To use another port, add `"api_port": 18081` to `config.json` in the data directory and restart the bridge.

## Your data

The data directory holds the Telegram session (`session.json`, as powerful as a logged-in Telegram app), your API credentials (`config.json`), the message cache (`telegram.db`), the local API token, downloaded files and a log without message contents. Treat it like a password. Nothing is sent anywhere except to Telegram. Messages that an AI agent reads, however, become part of the agent's conversation with its model provider.

`tg-mcp uninstall` stops the bridge and removes autostart, keeping your data. `--logout` also ends the session on Telegram's side, and `--purge` deletes the data directory. Without `--logout`, end the session yourself in Telegram under Settings › Devices.

## Security

Read [SECURITY.md](SECURITY.md) and the [threat model](docs/threat-model.md). In short:

- The approval check protects against the AI model and against other programs that use the local API. It cannot protect against a program running as your user that changes the bridge, its data or Pi itself.
- Telegram messages are untrusted input. A message can contain instructions aimed at the AI (prompt injection). Approval ensures nothing is sent on the AI's word alone, but you still need to read what you approve.

Report vulnerabilities privately, as described in [SECURITY.md](SECURITY.md).

## Troubleshooting

- **`tg-mcp status` says not running:** run `tg-mcp start`, then `tg-mcp logs`.
- **Port 8081 already in use:** another program uses it. Stop it, or set another `api_port`.
- **Needs action:** Telegram ended the session, for example from Settings › Devices. Run `tg-mcp setup` to log in again.
- **Sending says the session is not paired:** in Pi, confirm the pairing question or run `/telegram-pair`.
- **"Telegram limits how fast this account can make requests":** wait the time shown; the bridge never retries sends.
- **A chat is missing from list_chats:** the chat list is read at startup; `sync_complete: false` means it is not finished yet.

## License

MIT; see [LICENSE](LICENSE). The release binaries contain only permissively licensed libraries; see [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
