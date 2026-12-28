---
name: opentrawl
description: Search and open the user's local digital archives across messages, email, calendar, notes, contacts, photos, finances, and X history using OpenTrawl MCP tools or the trawl CLI. Use whenever a task needs ground truth from the user's own history.
---

# OpenTrawl (`trawl`)

OpenTrawl gives you read-only, repeatable access to the user's local archives in `~/.opentrawl` so you can find ground truth directly instead of guessing or scraping raw app databases.

## Rules

- OpenTrawl never sends messages, edits emails, or modifies source apps.
- Always open the full record before answering from a search snippet. Copy links verbatim (for example `gmail:abc123`, `imessage:def456`, or `photos:ghi789`).
- Respect source scope. When connected through a scoped MCP token, `trawl_status` lists the exact sources this session can read. Never imply "not found" for a source that is unavailable, stale, or outside your scope.
- Unless the user asks, use only commands that look things up. The others change archives, sign-ins, plugins, access tokens or settings on this Mac: `trawl telegram disconnect` signs the user out, and `trawl photos run write_photo_card` sends their photos to an AI model.
- Process exit codes: `0` complete, `1` failed, `2` bad usage, `3` partial result with usable stdout.

## 11 built-in sources

- `imessage`: Apple Messages conversations and messages
- `whatsapp`: WhatsApp Desktop chats, groups, and messages
- `telegram`: Telegram for macOS or direct sign-in without Full Disk Access (`trawl telegram connect --qr` or `--phone NUMBER`)
- `mail`: Apple Mail and iCloud Mail accounts
- `gmail`: Gmail mailbox via direct read-only Google OAuth (`trawl gmail connect`)
- `notes`: Apple Notes folders, notes, attachments, and recovered versions
- `contacts`: Apple Contacts and cross-source people resolution
- `calendar`: Apple Calendar events, calendars, and attendees
- `photos`: Apple Photos dates, places, albums, cameras, people tags, and favourites
- `money`: Bank accounts, balances, and transactions
- `twitter`: X posts, bookmarks, likes, mentions, and direct messages

## MCP tools

When the `opentrawl` MCP server is connected, prefer its read-only tools:

- `trawl_status`: Check which sources are archived, when each was last updated, and whether it works.
- `trawl_search`: Search across allowed sources (`query`, `trawler`, `who`, `after`, `before`, `limit`). Each match returns a link.
- `trawl_open`: Open one record in full by its link from `trawl_search`.
- `trawl_around`: Find related records across allowed sources near a link, date (`YYYY-MM-DD`), or `trip` window.
- `trawl_who`: Resolve a person by name, phone number, or email address across allowed sources.

## CLI commands

Bundled macOS CLI path: `/Applications/OpenTrawl.app/Contents/Helpers/trawl`.

Core read-only lookup:

- `trawl status [TRAWLER]`
- `trawl search [WORDS...] [--trawler TRAWLERS] [--who PERSON] [--after DATE] [--before DATE] [--limit N]`
- `trawl open LINK [--participants]`
- `trawl around [TARGET] [--trip NAME] [--window 3d] [--trawler TRAWLERS] [--limit N]`
- `trawl who NAME... [--limit N]`
- `trawl conversations [--with PERSON] [--unread] [--all] [--limit N]`
- `trawl messages --conversation=LINK [--after DATE] [--before DATE] [--limit N]`

Source-specific highlights:

- `trawl photos [--on DATE] [--after DATE] [--before DATE] [--place NAME] [--person NAME]` and `trawl photos days`
- `trawl notes [FOLDER]`, `trawl notes folders`, `trawl notes versions LINK`
- `trawl money accounts`, `trawl money transactions`
- `trawl calendar events [LINK]`, `trawl calendar calendars`
- `trawl twitter bookmarks|tweets|likes|mentions|conversations|messages`

Maintenance, semantic search, plugins, and agent setup (only when asked):

- `trawl update [TRAWLER...]` — refresh local archives from source apps or APIs
- `trawl index status|rebuild` — inspect or rebuild unified `index.db`
- `trawl semantic status|enable|build|disable` — manage optional Apple Silicon local hybrid semantic search (`semantic.db`)
- `trawl plugin list|inspect|install|remove` — inspect requested access before installing a standalone plugin. To add a source, follow the [Go plugin skill](https://raw.githubusercontent.com/opentrawl/opentrawl/main/skills/build-trawl-plugin/SKILL.md).
- `trawl connect [AGENT] [--sources TRAWLERS] [--transport stdio|http] [--skill] [--write]` — preview exact MCP and `SKILL.md` config diffs and write scoped setup
- `trawl mcp [--sources TRAWLERS] [--http] [--listen HOST:PORT]` — serve read-only MCP tools over stdio or Streamable HTTP
- `trawl token create|list|revoke` — manage per-agent source-scoped MCP bearer tokens
- `trawl skill` — print these canonical instructions

Run `trawl --help`, `trawl COMMAND --help`, or `trawl TRAWLER --help` for exact subcommands and flags.
