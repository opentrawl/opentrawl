# Reminders trawler

<!-- Updated by AI on 2026.12.26 by model gpt-6.3-astra. -->

Archives Apple Reminders from local macOS Reminders SQLite stores and
iPhone EventKit snapshots into `<stateRoot>/reminders/reminders.db`,
and exports reminder records into the unified OpenTrawl search index
(`index.db`).

## Supported sources

1. **Local macOS Apple Reminders SQLite (`~/Library/Group Containers/group.com.apple.reminders/Container_v1/Stores/Data-*.sqlite`)**
   - Snapshots each SQLite store file read-only into an isolated temporary
     directory before reading `ZREMCDBASELIST` and `ZREMCDREMINDER`; never
     opens Apple's live database for writing.
   - Guards optional columns with `PRAGMA table_info` across macOS versions
     and skips missing directories cleanly so iPhone-only users are never
     blocked.
2. **iPhone EventKit batches (`<stateRoot>/reminders/imports/`)**
   - Immutable `RemindersExportBatch` directories (`import.pb`, `import.txtpb`,
     or `import.json`, see [proto/trawl/reminders/reminders.proto](proto/trawl/reminders/reminders.proto))
     staged over HTTP ingest or dropped into `imports/`, replayed idempotently
     during `trawl update reminders`, and moved to `imports/applied/`.
   - The phone sends changed snapshots with explicit deletions. The Mac applies
     batches in sequence for each writer and retains deletion times so older
     observations cannot recreate a deleted reminder.
   - Identifiers seen together link Mac and iPhone observations. Distinct
     identifiers keep recurring items separate even if their titles match.
     Records without identifiers use a content hash.

## Commands

- `trawl reminders list [--completed] [--all] [--list NAME] [--limit N]`
- `trawl reminders lists`
- `trawl status reminders`, `trawl update reminders`, `trawl search WORDS --trawler reminders`, `trawl open reminders:<ref>`
