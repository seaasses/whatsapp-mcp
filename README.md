# WhatsApp MCP

One Go service maintains the WhatsApp session, owns the SQLite history and
serves MCP over Streamable HTTP at `http://127.0.0.1:8080/mcp`.
All clients use the same process. The REST routes for send, download, groups
and backfill remain available on loopback. Clients need no database access.
File arguments and returned download paths refer to the bridge machine.

**Installing with an agent?** Start with [AGENTS.md](AGENTS.md). Claude Code
loads the same instructions through [CLAUDE.md](CLAUDE.md).

Choose [Linux](#install-on-linux) or [macOS](#install-on-macos), then
[register the HTTP client](#connect-an-mcp-client) and
[verify the installation](#verify-the-installation).

## Install on Linux

**For installation agents (Codex, Claude Code and others)** — The standard
Linux setup starts the bridge at boot, before the first login. Complete the
three steps below, including the boot checks and registration in the requested
MCP client. If the user explicitly wants login-only startup, skip lingering.

### 1. Install the bridge once

Use a regular Linux user with a systemd user session. Install Git, Go 1.26
or newer, a C compiler for SQLite, uv, curl and iproute2 (for `ss`). The
installer uses uv to prepare Python 3.11 and the locked Whisper and PyAV
dependencies. For macOS, follow [Install on macOS](#install-on-macos).

Clone this private repository with your GitHub credentials if needed.

```sh
git clone https://github.com/seaasses/whatsapp-mcp.git
cd whatsapp-mcp
```

Choose one installer command from the repository root.

| Client | Command | Registration |
| --- | --- | --- |
| Codex | `./install.sh --codex` | The installer registers the URL through the Codex CLI. |
| Claude Code | `./install.sh` | Register the HTTP endpoint in step 3. |
| Both | `./install.sh --codex` | Also register Claude Code in step 3. |
| Other MCP client | `./install.sh` | Configure the Streamable HTTP endpoint in step 3. |

The installer builds the bridge, prepares Whisper, starts and enables
`whatsapp-mcp.service`, and reuses existing registries and linked sessions.

### 2. Enable and verify startup before login

**Required for the standard always-on installation.** The installer enables
a systemd user service. With lingering disabled, it normally starts at login.
Run these commands as the user who owns the service. Lingering starts that
user's systemd manager at boot and keeps it running after logout. This
applies to all services managed by that user's systemd instance.

```sh
loginctl enable-linger "$USER"
loginctl show-user "$USER" -p Linger
systemctl --user is-enabled whatsapp-mcp.service
systemctl --user is-active whatsapp-mcp.service
```

Verify `Linger=yes`, `enabled` and `active`. If the system requires
administrator authorization, report the pending step and the exact command.
A service that is running right now can still be missing boot startup.
The checkout and user data must be accessible before login.

### 3. Register and verify the MCP client

Complete [client registration](#connect-an-mcp-client) and the
[installation checks](#verify-the-installation) below.

### Manage the Linux service

Keep the checkout at its original path and run the installer again to rebuild
after updating. New accounts live under `whatsapp-bridge/account-stores/`. An existing
legacy account can also use `whatsapp-bridge/store/`. It can take over the old transient
`whatsapp-bridge.service` when it uses the same checkout.

```sh
systemctl --user status whatsapp-mcp.service
journalctl --user -u whatsapp-mcp.service -f
systemctl --user restart whatsapp-mcp.service
systemctl --user disable --now whatsapp-mcp.service
```

The last command stops the bridge and disables startup. Your local session and
history are retained. While running, the bridge reconnects saved sessions automatically.

## Install on macOS

Use this manual path on macOS. `install.sh` targets Linux with systemd.
The macOS instructions below are designed for a Mac with local admin access.
CI currently tests Ubuntu. Verify the installation on the target Mac.

### 1. Prepare the Mac

Run as the Mac user who will own the WhatsApp data. Check `sw_vers -productVersion`,
`uname -m`, `xcode-select -p`, `go version` and `uv --version`. Install
Apple's Command Line Tools (`xcode-select --install` if needed), Git, Go 1.26+
and uv. Use a native arm64 shell and toolchain on Apple Silicon.

The current Python 3.11 lock targets **Apple Silicon with macOS 15+** for
the full MLX audio stack. It pins an arm64 MLX wheel requiring macOS 15+
and lacks a macOS Intel wheel for the pinned ONNX Runtime. On Intel or an
older macOS, test dependency resolution first. If it fails, a Go-only build
can still serve text and history. Report audio as unavailable and preserve
the lockfile. See [Whisper settings](#local-whisper-on-audio-download-linux-and-macos).

Use one persistent checkout accessible at startup, for example
`~/Developer/whatsapp-mcp`. Avoid temporary folders, cloud-only storage,
and folders requiring an interactive macOS privacy prompt. Reuse an existing
installation at its original path. For a fresh install with repository access:

```sh
mkdir -p "$HOME/Developer"
git clone https://github.com/seaasses/whatsapp-mcp.git "$HOME/Developer/whatsapp-mcp"
cd "$HOME/Developer/whatsapp-mcp"
```

From the repository root, check for an existing listener and launchd job.
If the same bridge is running, reuse it. Resolve an unrelated port conflict
before proceeding. An empty listener list and a missing job are expected on
a new machine.

```sh
lsof -nP -iTCP:8080 -sTCP:LISTEN
sudo launchctl print system/com.seaasses.whatsapp-mcp
```

### 2. Build and test

Use the repository root as the current directory. Run the
[validation suite](#validation-suite) before enabling the service. Build
the release binary as the regular user. Staging the binary keeps an old
one usable if the build fails.

```sh
uv --directory whisper-worker sync --locked
if CGO_ENABLED=1 go -C whatsapp-bridge build -o whatsapp-bridge-bin.new .; then
  mv -f whatsapp-bridge/whatsapp-bridge-bin.new whatsapp-bridge/whatsapp-bridge-bin
else
  echo 'Build failed. Stop here and fix the build before installing.' >&2
  false
fi
```

### 3. Configure startup before login

Use a system **LaunchDaemon** for boot startup. Set `UserName` to the
regular user who owns the checkout. A per-user LaunchAgent starts at login
and is suitable only when login-only startup is requested. FileVault can
require someone to unlock the startup volume before macOS and its services
can start. Startup also requires local access to the checkout and data.
[Apple launchd guide](https://developer.apple.com/library/archive/documentation/MacOSX/Conceptual/BPSystemStartup/Chapters/CreatingLaunchdJobs.html)
· [FileVault startup volume encryption](https://support.apple.com/guide/security/volume-encryption-with-filevault-sec4c6dc1b6e/1/web/1)

Generate the plist from the checkout root **without sudo**. This resolves
absolute paths, including spaces, and creates a private log directory.
The working directory locates the SQLite stores and the sibling audio worker.
Use the same terminal for the following commands.

```sh
label=com.seaasses.whatsapp-mcp
plist="/Library/LaunchDaemons/$label.plist"
staging_dir="$(mktemp -d)"
uv run --no-project --python 3.11 python - "$staging_dir/$label.plist" <<'PY'
import os
import pathlib
import plistlib
import pwd
import sys

owner = pwd.getpwuid(os.getuid())
if owner.pw_uid == 0:
    raise SystemExit("Run this generator as the intended Mac user")
bridge = pathlib.Path.cwd().resolve() / "whatsapp-bridge"
binary = bridge / "whatsapp-bridge-bin"
if not binary.is_file() or not os.access(binary, os.X_OK):
    raise SystemExit("Build the bridge first from the repository root")
logs = pathlib.Path(owner.pw_dir) / "Library" / "Logs" / "whatsapp-mcp"
logs.mkdir(mode=0o700, parents=True, exist_ok=True)
job = {
    "Label": "com.seaasses.whatsapp-mcp",
    "UserName": owner.pw_name,
    "WorkingDirectory": str(bridge),
    "ProgramArguments": [str(binary), "--require-paired"],
    "RunAtLoad": True,
    "KeepAlive": True,
    "ThrottleInterval": 10,
    "Umask": 0o077,
    "StandardOutPath": str(logs / "bridge.log"),
    "StandardErrorPath": str(logs / "bridge.err"),
}
with open(sys.argv[1], "xb") as stream:
    plistlib.dump(job, stream)
PY
plutil -lint "$staging_dir/$label.plist"
```

Continue only after lint succeeds. Inspect any existing plist with
`sudo plutil -p "$plist"`. Confirm its owner account, program and working
directory match this installation. If updating that running job, unload it
first with `sudo launchctl bootout "system/$label"`. On a fresh installation
skip the unload step. Use administrator privileges only for service management.

```sh
sudo install -o root -g wheel -m 0644 "$staging_dir/$label.plist" "$plist"
sudo launchctl enable "system/$label"
sudo launchctl bootstrap system "$plist"
sudo launchctl print "system/$label"
```

Look for `state = running`, a live PID and the expected executable. Check
`~/Library/Logs/whatsapp-mcp/bridge.err` and `bridge.log` if it exits.
After a successful bootstrap, remove the temporary copy with
`rm "$staging_dir/$label.plist"` followed by `rmdir "$staging_dir"`.
For a restart of this job use `sudo launchctl kickstart -k "system/$label"`.
For plist changes repeat the lint, unload, install and bootstrap sequence.
Keep only one process per store.

### 4. Register the client and pair

Follow [Connect an MCP client](#connect-an-mcp-client) and
[Verify the installation](#verify-the-installation). Use MCP pairing while
the daemon is running. The user scans the QR on their phone.

## Run in a terminal

For manual foreground use, build and launch the bridge from the checkout
root. Use the platform prerequisites above. Stop any managed instance first.
This process exits when you close the terminal.

```sh
uv --directory whisper-worker sync --locked
cd whatsapp-bridge
go build -o whatsapp-bridge-bin .
./whatsapp-bridge-bin
```

Start from the bridge directory so the existing store and sibling worker are
found. Run one instance per store. The API is available during initial connection and reports the status per account.

## Connect an MCP client

Register `whatsapp` as a **Streamable HTTP** server at
`http://127.0.0.1:8080/mcp` on the bridge machine. Use the CLI of each
requested client as the regular user. Check the existing entry first and
reuse it when the URL and transport match. For a legacy stdio registration,
replace just that entry in its original scope.

### Claude Code

Inspect with `claude mcp get whatsapp`. For a new entry, register at user
scope so the connection is available across projects.

```sh
claude mcp add --transport http --scope user whatsapp http://127.0.0.1:8080/mcp
claude mcp get whatsapp
```

### Codex

Check `codex mcp get whatsapp` first. On Linux, `./install.sh --codex`
handles registration. On macOS or when the entry is missing, run:

```sh
codex mcp add whatsapp --url http://127.0.0.1:8080/mcp
codex mcp get whatsapp
```

Alternatively, use the following entry in `~/.codex/config.toml`. The longer
timeout gives Whisper time to download weights on the first request.

```toml
[mcp_servers.whatsapp]
url = "http://127.0.0.1:8080/mcp"
tool_timeout_sec = 900
```

Reopen existing client sessions to load the new connection. Other MCP clients
can use the same Streamable HTTP URL. The service can read private messages and
send as the connected account. It listens on loopback. Keep the port local and
the store private.

## Verify the installation

From the repository root, check the actual MCP transport and tool registry.
The probe uses Python's standard library via uv. It prints counts and
connection states only. It does not pair a phone, send messages, mark a
chat read or change WhatsApp settings.

```sh
uv run --no-project --python 3.11 python - <<'PY'
import json
from urllib.request import ProxyHandler, Request, build_opener

url = "http://127.0.0.1:8080/mcp"
client = build_opener(ProxyHandler({}))

def rpc(request_id, method, params):
    body = {"jsonrpc": "2.0", "id": request_id, "method": method, "params": params}
    headers = {"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}
    req = Request(url, data=json.dumps(body).encode(), headers=headers)
    with client.open(req, timeout=15) as response:
        envelope = json.load(response)
    if "error" in envelope or envelope.get("result", {}).get("isError"):
        raise SystemExit(f"MCP failed at {method}")
    return envelope["result"]

info = rpc(1, "initialize", {
    "protocolVersion": "2025-06-18", "capabilities": {},
    "clientInfo": {"name": "install-check", "version": "1"},
})
if info["serverInfo"]["name"] != "whatsapp":
    raise SystemExit("Unexpected server on port 8080")
tools = rpc(2, "tools/list", {})["tools"]
actual = {t["name"] for t in tools}
with open("whatsapp-bridge/tools.json", encoding="utf-8") as stream:
    expected = {t["name"] for t in json.load(stream)}
if actual != expected:
    raise SystemExit("Tool list differs from checkout. Check the running binary and rebuild.")
result = rpc(3, "tools/call", {"name": "list_accounts", "arguments": {}})
accounts = result["structuredContent"]["accounts"]
print("HTTP OK", len(actual), "tools,", len(accounts), "accounts")
for entry in accounts:
    status = entry["sync_status"]
    print(status["connection"], status.get("sync_state"), status.get("offline_sync"))
PY
```

1. Expect `HTTP OK` and a matching tool set. Zero accounts is a valid fresh
   start. A configured URL alone does not verify the connection.
2. From **each requested client**, call `list_accounts`. If discovery is
   stale, reopen the session and compare the tool names with the probe.
3. For a new account, follow [Manage WhatsApp accounts](#manage-whatsapp-accounts).
   Once paired, check `connection=connected`, `needs_pairing=false` and
   `sync_status`. Report pending delivery, unconfirmed imports and storage
   errors separately. If the client has yet to reload, the HTTP check still
   verifies the service.
4. On a fresh setup, restart the service once using the platform commands
   above. Repeat the probe and verify the same account reconnects without a
   new QR. A restart verifies recovery. Confirm pre-login startup only after
   observing an actual boot. Avoid rebooting the user's computer as a test.

### Troubleshooting

| Symptom | What to check |
| --- | --- |
| Port 8080 already in use | Identify the listener with `ss -ltnp` on Linux or `lsof -nP -iTCP:8080 -sTCP:LISTEN` on macOS. Reuse an existing matching service. |
| The service keeps restarting | Check logs, working directory, owner, executable permissions, SQLite write access and whether the checkout is available before login. |
| MCP works in the probe only | Check client scope, the exact URL including `/mcp`, old stdio registrations and cached schemas. The client must reach the bridge's loopback interface. |
| Empty account list after an upgrade | Verify the service uses the original checkout and registry before registering a new alias. |
| QR pairing required | Check the selected alias and current pairing attempt. A linked phone is required for live WhatsApp access. |
| Whisper or voice conversion fails | Check the service user's access to `whisper-worker/.venv/bin/python`, Python architecture, wheel availability, disk space and first-use model downloads. |

## Validation suite

Run from the checkout root with the Go toolchain, a C compiler and uv.
Use the locked environment for the Python integration and audio tests.
The integration suite starts its own local test server with temporary data.

```sh
bash -n install.sh
bash -n whatsapp-bridge/backfill.sh
go -C whatsapp-bridge mod verify
CGO_ENABLED=1 go -C whatsapp-bridge test -race -count=1 ./...
go -C whatsapp-bridge vet ./...
uv run --no-project --python 3.11 python whatsapp-bridge/test_history.py
uv --directory whisper-worker run --locked python -m unittest discover -v
```

A successful suite covers simulated operations. Live QR pairing, real model
inference, actual WhatsApp delivery and boot behavior require separate evidence.

## Manage WhatsApp accounts

Register an account through the MCP tool `add_account` with a name you chose,
such as `{"alias":"pessoal"}`. The tool requires the alias, including for the
first account. Use `reconnect_account` to link it to your phone.
With a single registered account, omit `account` in message tools. With
multiple accounts, pass the intended alias in each message tool call and as
`?account=<alias>` on the older REST routes.

`list_accounts` shows the alias, stable account ID, paired phone number when
available, and connection and sync status. To change an alias, call
`rename_account` with the current `account` and the desired `new_alias`.
For example, rename `default` to `pessoal`. The new alias works immediately.
The old alias stops resolving. The account ID, paired device, history and
downloaded files stay in place.

### Disconnect a linked account

Call `disconnect_account` with the intended alias to unlink this bridge
from WhatsApp. Use `preview=true` to inspect the target first. This requires
account-wide admin access, and a linked device needs a working connection
for WhatsApp to confirm logout. The alias, owner binding and local message
history remain available. To use this account again, explicitly request a
new QR pairing with `reconnect_account`.

### Reconnect or pair through MCP

Call `reconnect_account` with the intended `account` alias. It uses the saved
session if possible. If a new pairing is needed, call it with `action: "status"`
until it returns a local `qr_url`. Open the link and scan it in
**WhatsApp → Linked devices → Link a device** using the phone for that account.
The QR can rotate. Refresh the link or check status again if it expires.

There is one active attempt per account. A second start while active returns
the same `attempt_id`. Cancel with `action: "cancel"` and that ID, then wait
for `cancelled` before starting again. Failed or expired attempts can also
be retried. Linking completes without a bridge restart. An existing account
can only re-pair to its recorded WhatsApp number. New sessions are paired in
a separate directory and activated only after the number is verified.

For terminal pairing on Linux, stop the service first. Run this from the checkout after registering the alias. On macOS, prefer MCP pairing with the daemon running.

```sh
systemctl --user stop whatsapp-mcp.service
cd whatsapp-bridge
./whatsapp-bridge-bin --pair --account pessoal
systemctl --user start whatsapp-mcp.service
```

On your phone, open **WhatsApp → Linked devices → Link a device** and scan
the QR. To use a pairing code, set `WA_PAIR_PHONE` to the number with country
code for the pairing command. If the bridge runs in a terminal, restart it
there after pairing so it loads the new session. The CLI
`./whatsapp-bridge-bin --add-account pessoal` is also available and registers
the account in the same database.

`whatsapp-bridge/account-stores/accounts.db` is the account registry. On
the first launch of this version, the bridge imports `WA_PRIMARY_ALIAS` and
`WA_ACCOUNTS` if set and keeps the existing storage paths. Later launches
use the registry. You can remove those legacy variables after upgrading.
The original account keeps using `whatsapp-bridge/store/`. New accounts
use `whatsapp-bridge/account-stores/<id>/`, where the ID is independent of
the alias. Keep the registry with the account directories when making a backup.
Message databases use SQLite WAL. For a filesystem backup stop the service
and copy the entire store including any WAL files, registry and sessions
before restarting it. For online database snapshots use the SQLite backup
API for each database. A copy of the main database alone may omit writes.

## Tools

The Go binary embeds tool names, descriptions and input schemas from
`whatsapp-bridge/tools.json`. Clients discover them over the local HTTP
connection by calling the MCP method `tools/list`.
The MCP exposes 45 tools. Reopen clients that cache schemas after updates.

### Agent workflows

- Use `get_capabilities` for account scopes, network requirements, experimental features and, with a group or channel JID, posting rights.
- Use `list_events` to inspect changes already recorded in the local journal. Pass `next_cursor` to page through the results with the same account and filters. An empty page returns immediately.
- Sequences track local observation order. Original event times are separate. Live inbound messages, linked-device activity, historical imports and bridge sends are distinguished. Missing events during downtime remain unknown. The bridge does not launch an agent or schedule jobs.
- `list_chats` supports unread, direct, groups, mentions, replies, channels, archived, pinned and muted filters. The local unread estimate combines an observed baseline and subsequent changes. A null count means the baseline is unknown. `observed_unread` only covers incoming events recorded by this installation.
- `list_messages` supports media, status, mentions, replies, reactions, filename, links, type, label and starred filters. `get_message_info` returns observed receipts, revisions and structured details. Read receipts and playback receipts are explicit `message_action` operations. Marking a chat read is a separate `chat_action` with a message anchor.
- `list_calls` shows observed signaling. `call_action` can reject incoming calls. `list_labels` shows observed label data. `search_address_book` includes contacts with no chat. `list_groups` supports common groups. `contact_info`, `account_info`, `group_info`, `channel_info` and `get_order` retrieve additional details.
- `message_action` supports reactions, removals, editing, revocation, deleting for yourself, starring, labels, pins, voting and receipts. `chat_action` handles read markers, organization, clearing, deletion, typing and timers. `group_action`, `account_action` and `channel_action` manage membership, settings, privacy, roles and subscriptions. See the schemas for operation-specific parameters.
- `send_structured` accepts polls, events, location, vCards, links, WebP stickers and looping MP4. Use `forward_message` for existing text/media, `reply_privately` for group and Status replies, `publish_status` for your configured audience, `send_album` for grouped media and ordinary text/file tools for channel posts.
- All mutations require user intent. Set `preview=true` to inspect a proposed operation. Previews do not establish remote permission or validate all server constraints. Preserve the same `idempotency_key` across retries. Check `list_actions` for logged commands and sends. A server error or interrupted request may have an unknown outcome. The remote client can reject unsupported formats, permissions or expired actions.
- For conditional sends pass `sync_status.event_cursor` from a recent history read as `if_unchanged_since`. The guard checks locally observed messages and revisions before dispatch. A remote event may still race with that check. `batch_actions` processes up to 50 operations in sequence, requiring stable individual keys for writes. Inspect every item, especially after partial success.
- The journal starts with the upgrade. Earlier data may lack flags, participant receipts, poll options and structured details. The read layer hides known expired, cleared, revoked and view-once items. This is not secure erasure of existing databases, exported files or backups. Status posts expire locally after 24 hours. The service never infers that an unobserved message was read.
- The installed client lacks a complete call media stack, native broadcast list delivery, live-location streaming, payment execution, full catalog management, RSVP handling, cloud restoration, protected/custom chat lists and management of all account devices. The bridge reports unsupported capabilities explicitly.

### Optional delegation

`WA_DELEGATION_FILE` points to a local JSON file keyed by immutable account ID. A file entry such as `{"account-id":{"scopes":["read","write"],"write_chats":["123@lid"]}}` grants account-wide reading and restricts write destinations. Scopes are `read`, `write`, `admin` and `privacy`. Administrative and privacy settings require the corresponding scope. Scope changes apply to subsequent calls. In restricted mode legacy REST API routes are disabled. Without a file the local user has all scopes. This policy is shared by local MCP clients. Use separate services for independent trust boundaries.

### Finding people and searching history

Search by contact name, local nickname, profile, business or phone. Use the
exact returned JID for actions. The local directory refreshes from WhatsApp
at startup, on sync and periodically. Unknown phone numbers are null.
Use set_contact_nickname with chat_jid and nickname, or pass an empty nickname
to clear it. This changes only the selected account's local label.

list_messages searches text, captions and saved transcripts while ignoring
case and accents. Direct chats linked by the session's LID and phone map
are searched together. Use exact_chat=true to query just the specified JID.
Each message retains its original chat_jid. When both linked histories have the same message ID and direction, the merged view prefers the LID copy before applying pagination. Use exact_chat to inspect either original. Repeat the same filters and pass
next_cursor as cursor without page for older matches while new events arrive.
Read tools accept wait_for_sync_seconds up to 30. Set with_status=true on
contact and chat lookups to receive result and sync_status, even for no hits.

### Quoted replies and retries

Use send_message, send_file or send_audio_message with the original chat_jid
as recipient and reply_to_chat_jid, plus reply_to_message_id. The bridge
reconstructs a preview from stored text or media metadata. It verifies the
original author and target before dispatch. For a preview without sending,
supply preview=true. Reuse the returned idempotency_key for the actual send.

A caller can also generate a fresh idempotency_key per intended send. Reuse
it only for retries of that same request. Without a supplied key each new
call is independent. Check get_send_status with the key after a timeout.
confirmed means the server acknowledged the send or the outgoing message
was observed locally. unknown can include an in-flight send. Never submit
it again with a fresh key without checking. A result of not_sent indicates
a pre-dispatch failure. Sent messages are stored immediately on confirmation.

### Filling a gap

Call backfill_history with chat_jid, an optional after bound and count (1–100).
Poll the same account and chat with request_id. Progress refers to messages
older than the request anchor within the given range. The phone may return
no data. The backfill.sh helper accepts CHAT_JID AFTER STOP_DATE [ACCOUNT]
and polls this account's progress. It can request up to 20 batches.


## Conversation context

`list_messages` returns one structured JSON format. It includes `messages`, `matched_count`, `returned_count`,
`has_more`, `next_page`, and `context_truncated`. Pages select the newest matches;
each page is returned chronologically. Neighbor context is deduplicated and marked
with `is_match: false`. The limit is 1–10,000 matches. Context adds neighbors up to 500 total rows. Larger match sets are preserved and omit neighbors. Date filters are exclusive ISO-8601 bounds with an
explicit timezone. Equal timestamps use IDs for deterministic ordering only.

Message reads report `sync_status` with the Whatsmeow connection and keepalive
state, delivery of events missed while offline, incoming history batches being
stored, and the newest message in the local history scope. In `list_messages`
this timestamp ignores search filters and pagination, including when no messages
match. An old timestamp can mean the chat was quiet. Offline delivery completion
means WhatsApp finished sending one queue of offline events. The phone can
send historical batches afterwards. `history_import` distinguishes announced
batches waiting for download, batches being processed, and old announcements
whose delivery could not be confirmed. `sync_state` stays `in_progress`
while awaiting initial history after QR pairing or while processing known
work. After an idle wait without completion evidence it is `unconfirmed`.
The bridge reports `observed_import_complete` only after importing every
observed chunk from the start of a full-history stream through the phone's
100% marker without storage errors. That describes one stream.
`history_completeness` stays `unverified` in all cases. A reconnect response
includes `sync_status` when the account is loaded, so a `connected` response
can still show an active or unconfirmed import.

The bridge checks loaded accounts every five seconds. A stale socket gets a
minute from the last successful keepalive to recover on its own. A request can
trigger recovery immediately. Concurrent requests share one attempt per account.
After failed attempts the retry delay doubles from five seconds to one minute.
WhatsApp permanent disconnects such as a replaced stream stop automatic retries.

Account discovery starts recovery in the background. An account operation waits
up to eight seconds for recovery before using the available state. If messages
are still arriving, report the latest local timestamp and recheck the read when
recency matters. During recovery, `sync_status.recovery` can be `reconnecting`
or `backoff` with `retry_at`. An automatic attempt never starts QR pairing.
Only ask for user input on `next_action.type=ask_to_reconnect` with
`reason=pairing_required`. An active interactive attempt returns
`check_reconnect_status`.

Every message has its ID and chat JID, timestamp with offset, sender, resolved name
when available, direction, content, media type and `metadata_status`. For newly
captured or re-synced messages, it also includes explicit `reply_to` references,
mentions, forwarding flags, ephemeral/view-once flags and relevant media metadata.
Media captions are preserved. Audio is transcribed on download only (see below).
Reaction updates are attached to their target message; removals remain tombstones
so an older history sync cannot resurrect them.

`reply_to` includes the parent's ID/chat/sender and the quoted text/type snapshot.
It also includes the stored parent preview when available, even outside the page.
`resolution` is `stored`, `quoted_only`, or `missing`. The snapshot and stored
parent are separate because they may differ. Links are never guessed from timing.

`get_message_context(message_id, chat_jid=..., before=5, after=5, replies_limit=20)`
returns the target, neighbors and known direct replies, with `has_more_replies`.
Always provide `chat_jid` when known: IDs can recur in different conversations.
Replies are not recursively expanded. `get_last_interaction` returns the same
structured message shape.

The schema migration adds `message_metadata` and `message_reactions` tables and
indexes without deleting existing messages. Old records have
`metadata_status: not_captured`: null reply/forwarding/mention data means
unknown, not absent. Re-synced payloads can enrich old messages, but metadata that
WhatsApp no longer supplies cannot be reconstructed. Receipts, message changes, reactions and poll votes depend on events observed by this device. The local store is
not a guarantee of complete WhatsApp history. No raw protocol payloads, media keys
or thumbnails are exposed through the message reader.

## Local Whisper on audio download (Linux and macOS)

Run `uv sync --locked` in `whisper-worker`. No Go rebuild or pairing is needed for transcription. Set these in
the environment of the Go bridge before starting it. With the Linux service,
put them in `~/.config/whatsapp-mcp/bridge.env` as `NAME=value` and restart the
service.

| Variable | Default | Values |
| --- | --- | --- |
| WHISPER_TTL_SECONDS | 300 | Idle seconds after a completed request. Zero exits after each request. |
| WHISPER_LANGUAGE | pt | Whisper language code or auto for detection |
| WHISPER_MODEL | auto | auto, tiny, base, small, large-v3-turbo |

The bridge checks the SHA-256 of the downloaded bytes against WhatsApp's
message metadata, including when it reuses an older file. A mismatched file
triggers a fresh download. A file with unverifiable contents is rejected before
transcription. `download_media` returns `chat_jid`, `message_id`, `file_path`,
`sha256` and `verified`.

For audio, successful transcripts are stored in the account's SQLite history.
The cache key combines the verified plaintext SHA-256, configured language,
model selection and transcription version. With `WHISPER_MODEL=auto`, the
first successful model is recorded and the same selection reuses that result
even if available memory changes. Identical audio within the same account can
share a transcript across messages. `transcription_id` identifies the saved
result, and `transcription_cached` indicates reuse. A failed transcription
leaves the verified file available and returns `transcription_error`. A cache
write failure returns the text and `transcription_cache_error` without a saved ID.

`list_messages` includes saved text and its ID under `media`, without starting
Whisper or downloading audio. Long recordings are decoded in chunks of about five minutes. The idle timeout releases the model from RAM.
Saved transcripts persist in the local history. Treat them as estimates and
check important names, numbers and dates against the recording.

The first request downloads model weights from Hugging Face if needed. The audio
is decoded with PyAV and processed locally. Clients with matching settings share
one serial worker via a private Unix socket in ~/.cache/whatsapp-whisper.
Worker exit frees memory while keeping weights cached on disk.

Apple Silicon uses MLX with available unified memory. NVIDIA uses faster-whisper
with CUDA when CTranslate2 detects it and nvidia-smi reports sufficient free
memory on the first GPU. Compatible CUDA libraries and drivers must be installed.
Intel Arc uses OpenVINO on x86-64 Linux with the Intel compute driver. Its budget
is estimated at 75% of reported total device memory. Unsupported devices and
inference failures fall back to CPU. OpenVINO can reuse Arc weights on CPU.

Auto sizing uses the largest matching row at load time. These are heuristic
budgets in GiB, not guarantees of fit. CPU selection is capped at small.

| Model | Available RAM | Accelerator budget when present |
| --- | ---: | ---: |
| large-v3-turbo | 7 | 5 (accelerator required) |
| small | 4 | 2 |
| base | 2 | 1.25 |
| tiny | 1 | below 1.25 |
