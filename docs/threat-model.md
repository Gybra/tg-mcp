# Threat model

## What is worth protecting

- **The Telegram session** (`session.json`): whoever has it can read every cloud chat and send as you, like a logged-in Telegram app.
- **The API credentials** (`config.json`): your api_id and api_hash from my.telegram.org.
- **Login secrets**: the phone number, login codes and the two-step verification password typed during login.
- **The message cache and downloads** (`telegram.db`, `downloads/`).
- **Your account's reputation**: messages sent in your name, and Telegram's limits on accounts that misuse the API.
- **Files on your computer** that could be sent by mistake.

## Who could misuse the bridge

| Actor | Can | Protection |
|---|---|---|
| The AI model, manipulated by a message or document | Call the MCP tools, run Pi's file and shell tools | Sends need your approval in Pi; the pi-tg extension blocks its file and shell tools from the bridge's data, credentials and login, logout and pairing commands, except the outbox and downloads folders. |
| Another local program using the API | Send HTTP requests to the loopback API | Token on every request; sends still need a signed approval; no API route can create an approver or log in. The event stream needs the same token, carries no message text and is limited to 4 open streams. |
| A web page you visit | Send requests to localhost | Requests with an `Origin` or a host other than the bridge's own address are rejected (also DNS rebinding). |
| Someone on your network | Connect to your computer | The API listens only on loopback. |
| Someone on Telegram | Choose message text, names, usernames and file names | Treated as data, never as instructions; file names never become paths. |
| A program running as your user | Read and write all your files | **Not protected.** Use operating-system isolation if needed. |

## Approval flow

1. The agent asks to send a message through the `send_*` MCP tools.
2. The Pi extension asks the bridge to freeze the exact message. The bridge resolves the recipient among the chats it already knows, reads the file once and keeps those bytes, together with the sending account and a random message ID.
3. The extension shows you the frozen message in full: recipient name, kind, username and ID, the sending account, the text with control and invisible characters made visible, and the file.
4. Only if you choose *Approve and send* does the extension sign it, with a key that exists only in that Pi process.
5. The bridge checks the signature, the expiry, the account and that nothing changed, spends the approval, uploads the frozen file and sends.

Pairing the Pi session's key needs your confirmation in Pi once per Pi process. It cannot be done through the API.

## Login

Logging in creates a new session listed in Telegram under Settings › Devices. The bridge never reads the sessions of other Telegram apps. It writes the session file only after the login succeeded. You can end the session from any Telegram app; the bridge then reports that it needs a new login and does not reconnect in a loop.

## Residual risks

- **Same-user programs** can bypass everything above. This includes Pi's own shell tool used in ways the extension's checks do not recognise; those checks are a guard rail, not a sandbox.
- **Misleading messages:** approval proves you saw the message, not that it is wise to send.
- **Uncertain sends:** if the connection drops while sending, the bridge reports that delivery is uncertain. It never resends automatically, so check Telegram before asking again.
- **Incomplete reads:** answers from the local cache can miss messages; every result says where it came from.
- **Data reaching model providers:** messages the agent reads are sent to its model provider and stored in Pi's session files.
