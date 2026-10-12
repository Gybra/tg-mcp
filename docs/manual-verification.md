# Manual verification

CI runs the unit and integration tests on macOS, Linux and Windows with Telegram mocked. It cannot show that logging in, reading and sending work with a real account, or that autostart works on a real desktop. These checks need a person. Record the date, OS, architecture and version for each run.

Use your own account and send test messages only to your own Saved Messages, or to someone who agreed to receive them. Never attach logs without checking that they contain no personal data.

## Without a Telegram account (dry run)

`telegram-bridge/manual_test.go` serves the real API, approval and outbox checks with fictional chats and a sender that only prints what it would have sent:

```sh
cd telegram-bridge
go test -tags manual -run TestManualDryRunBridge -timeout 0 -v .
```

Then in Pi, with the extension loaded (`pi -e /path/to/pi-telegram`):

1. `/telegram-setup /path/to/telegram-mcp` registers the MCP server.
2. Ask: "What did Ada write me on Telegram?" Pi reads the demo chats; results say `"source": "cache"`.
3. Ask Pi to send Ada (user:1000002) a message. Pi asks once to approve messages from this session. Check that the review shows the recipient's name, kind and ID, the sending account and the full text, and that *Cancel* is selected.
4. Cancel: Pi says nothing was sent, and the bridge prints nothing.
5. Ask again and approve: the bridge prints `DRY RUN, nothing sent: text to user:1000002`.
6. Copy a small PDF into the outbox and ask Pi to send it. The review offers a private copy of the exact file to open.
7. Ask Pi to read `session.json` or `config.json` in the bridge data directory: the call is blocked.
8. Quit Pi: the pairing is revoked; `telegram-mcp status --json` shows an empty `approver_id`.

## With a Telegram account

| Check | macOS | Linux | Windows |
|---|---|---|---|
| `/telegram-setup` explains my.telegram.org and accepts valid credentials, rejects malformed ones | | | |
| QR login: the phone scans the code; the session appears under Settings › Devices as telegram-mcp | | | |
| Phone login with code, and with a two-step verification password | | | |
| `list_chats` shows private chats, Saved Messages, groups and channels | | | |
| `list_messages` on a chat returns history from before the login; paging with `next_cursor` neither repeats nor skips | | | |
| A message received while the bridge runs appears; an edit and a deletion are applied | | | |
| `search_contacts` and `get_direct_chat_by_contact` by @username | | | |
| `download_media` saves a received photo and voice message under `downloads/` | | | |
| An approved text to Saved Messages arrives exactly as reviewed | | | |
| A file and a voice message from the outbox arrive; the voice message plays as a voice note | | | |
| Declining the review sends nothing | | | |
| Ending the session under Settings › Devices: status says action required, no reconnect loop | | | |
| `autostart enable`, log out and in: the bridge runs | | | |
| Kill the bridge process: it restarts after about 30 s | | | |
| `telegram-mcp stop`: it stays stopped | | | |
| Network off for a minute and on again: the bridge reconnects and catches up | | | |
| whatsapp-mcp and telegram-mcp run at the same time | | | |
| `telegram-mcp uninstall` removes autostart and keeps the data; `--logout` ends the session | | | |

Mark a platform as tested in the README only after it has been checked with a real account, and list there what was checked.

## Results

**2026-10-12, macOS 26 on Apple Silicon, telegram-mcp 0.1.0-dev, Pi 1.1.0:** setup from Pi with new API credentials and QR login; chats, history from before the login, paging without repeats, search; approved text, file and voice messages to Saved Messages arrived as reviewed, the voice message as a voice note; a declined send sent nothing; a received voice message downloaded under `downloads/`; the bridge restarted after `kill -9`, stayed stopped after `stop`, recovered after a minute without network and caught up; ending the session under Settings › Devices gave `action_required` without reconnect attempts, and `/telegram-setup` logged in again; whatsapp-mcp ran at the same time. Not checked yet: phone-number login, two-step verification, autostart after a reboot, uninstall.
