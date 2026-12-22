# WhatsApp MCP

One Go service maintains the WhatsApp session, owns the SQLite history and
serves MCP over Streamable HTTP at `http://127.0.0.1:8080/mcp`.
All clients use the same process. The REST routes for send, download, groups
and backfill remain available on loopback. Clients need no database access.
File arguments and returned download paths refer to the bridge machine.

## Install on Linux

From a checkout of this version of the project, run as your regular user.

```sh
./install.sh --codex
```

You need Linux with a systemd user session, Go as specified in
`whatsapp-bridge/go.mod`, a C compiler for SQLite, uv, curl and iproute2
(`ss`). uv sets up the Python environment for Whisper. Install ffmpeg if
you want to send voice notes from files in formats other than Ogg/Opus.

The installer builds the bridge, prepares Whisper, registers the MCP URL when
you pass `--codex`, and enables the user service `whatsapp-mcp.service`. A fresh
installation starts without accounts. Choose a name, ask the MCP client to
add the account, then open the local QR link it gives you. Existing registries
and linked sessions are reused.

The service starts at login and retries after failures, including when the
network is briefly unavailable at startup. For a machine that should start
the bridge at boot **before you log in**, enable lingering for your account.
This also keeps the account's systemd user manager active after logout.

```sh
loginctl enable-linger "$USER"
```

Keep the checkout at its original path and run the installer again to rebuild
after updating. The service stores its state in the checkout's
`whatsapp-bridge/store/` directory for the primary number. It can take over the old transient
`whatsapp-bridge.service` when it uses the same checkout.

```sh
systemctl --user status whatsapp-mcp.service
journalctl --user -u whatsapp-mcp.service -f
systemctl --user restart whatsapp-mcp.service
systemctl --user disable --now whatsapp-mcp.service
```

The last command stops the bridge and disables startup. Your local session and
history are retained. While running, the bridge reconnects saved sessions automatically.

## Run in a terminal

This also works on macOS with Go, a C compiler and uv. Build and launch the
bridge, then register a profile and pair it using the steps below.

```sh
uv --directory whisper-worker sync --locked
cd whatsapp-bridge
go build -o whatsapp-bridge-bin .
./whatsapp-bridge-bin
```

Start from the bridge directory so the existing store and sibling worker are
found. Run one instance per store. The API is available during initial connection and reports the status per account.

## Connect an MCP client

The installer option `--codex` adds the local MCP URL if needed. To configure
it manually in `~/.codex/config.toml`, replace the former `command`/`args` entry
with the following. The longer timeout gives Whisper time to download weights
on the first request.

```toml
[mcp_servers.whatsapp]
url = "http://127.0.0.1:8080/mcp"
tool_timeout_sec = 900
```

Reopen existing Codex sessions to load the new connection. Other MCP clients
can use the same Streamable HTTP URL. The service can read private messages and
send as the connected account. It listens on loopback. Keep the port local and
the store private.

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

For terminal pairing, stop the Linux service first, then run this from the checkout.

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

## Tools

The Go binary embeds tool names, descriptions and input schemas from
`whatsapp-bridge/tools.json`. Clients discover them over the local HTTP
connection by calling the MCP method `tools/list`.
Read tools include list_accounts, search_contacts, list_chats, get_chat,
get_direct_chat_by_contact, get_contact_chats, list_messages,
get_message_context and get_last_interaction. The remaining tools are
send_message, send_file, send_audio_message, download_media, add_account,
rename_account and reconnect_account.

## Conversation context

`list_messages` returns one structured JSON format. It includes `messages`, `matched_count`, `returned_count`,
`has_more`, `next_page`, and `context_truncated`. Pages select the newest matches;
each page is returned chronologically. Neighbor context is deduplicated and marked
with `is_match: false`. `limit` is 1–100 matches; up to 500 messages including
neighbors can be returned. Date filters are exclusive ISO-8601 bounds with an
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
WhatsApp no longer supplies cannot be reconstructed. Only observed reactions are
available; history snapshots of reactions, read/delivery receipts, message edits,
deletions, poll votes and media understanding are not tracked. The local store is
not a guarantee of complete WhatsApp history. No raw protocol payloads, media keys
or thumbnails are exposed through the message reader.

Validation:

```sh
cd whatsapp-bridge
go test ./...
go vet ./...
python3 test_history.py
cd ../whisper-worker
uv run python -m unittest discover -v
```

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
Whisper or downloading audio. The idle timeout releases the model from RAM.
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
