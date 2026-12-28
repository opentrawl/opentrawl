# trawl-beeper

Standalone MIT external OpenTrawl plugin that archives full message history from Beeper Desktop's local read-only HTTP API (`http://127.0.0.1:23373`).

## What it archives

- Connected Beeper accounts and network names (for example Instagram, LinkedIn, WeChat, Slack, Discord, Messenger)
- Conversations, participants, and full paginated message history (`GET /v1/chats` and `GET /v1/chats/{chatID}/messages`)
- After the first update, only new messages; an update that was cut short is finished by the next one
- Unified `index.db` export so Beeper messages join cross-source `trawl search`, `trawl around`, `trawl open`, `trawl who`, and semantic search

Networks that OpenTrawl archives from their own apps (`WhatsApp`, `Telegram`, `iMessage`, `SMS`) are skipped so that messages do not appear twice. `exclude_networks` in `<stateRoot>/beeper/config.toml` skips more networks. With `include_networks`, only the networks you name are archived, and WhatsApp can be one of them.

All requests to Beeper Desktop are strictly read-only (`GET` only). No Full Disk Access is required.

## Build and install

Build with SQLite FTS5 enabled:

```sh
CGO_ENABLED=1 go build -tags=sqlite_fts5 -o ./trawl-beeper ./cmd/trawl-beeper
```

Inspect the binary and review the archive, agent access and permissions.

```sh
trawl plugin inspect ./trawl-beeper
```

Set `approved_sha256` to the digest you reviewed. If inspection requires
`--reuse-source beeper`, add it only after confirming that this build should
use that source's existing data and agent access.

```sh
trawl plugin install ./trawl-beeper --sha256 "${approved_sha256:?}" \
  --allow-self-hosted 127.0.0.1:23373=127.0.0.1/32 \
  --allow-read-secret beeper_access_token \
  --allow-write-secret beeper_access_token
```

Connect your Beeper Desktop read-only Bearer token. The default macOS archive uses Keychain. Other state roots use an encrypted file under that root, with the key in the user configuration directory.

```sh
trawl beeper connect --file ~/.config/beeper-readonly/token
```

Run an update and search:

```sh
trawl update beeper
trawl status beeper
trawl beeper networks
trawl search --trawler beeper "<query>"
```

## Configuration

Optional `<stateRoot>/beeper/config.toml`:

```toml
api_base_url = "http://127.0.0.1:23373"
include_networks = ["Instagram", "LinkedIn"]
request_timeout_seconds = 15
max_message_pages_per_chat = 0
```

When you cannot use the macOS Data Protection Keychain (for example in an unsigned local development build), you may pass `--allow-read-path <path>` at install time and set `token_file = "<path>"` in `config.toml`.
