# Reminders trawler


Archives Apple Reminders from local macOS Reminders SQLite stores and
incremental iPhone EventKit export batches into `<stateRoot>/reminders/reminders.db`,
and exports reminder records into the unified OpenTrawl search index
(`index.db`). Both sources share one canonical schema and deduplicate
automatically without duplicates.

## Supported sources

1. **Local macOS Apple Reminders SQLite (`~/Library/Group Containers/group.com.apple.reminders/Container_v1/Stores/Data-*.sqlite`)**
   - Snapshots each SQLite store file read-only into an isolated temporary
     directory before reading `ZREMCDBASELIST` and `ZREMCDREMINDER`; never
     opens Apple's live database for writing.
   - Guards optional columns with `PRAGMA table_info` across macOS versions
     and skips missing directories cleanly so iPhone-only users are never
     blocked.
2. **Incremental iPhone EventKit batches (`<stateRoot>/reminders/imports/`)**
   - Immutable `RemindersExportBatch` directories (`import.pb`, `import.txtpb`,
     or `import.json`, see [proto/trawl/reminders/reminders.proto](proto/trawl/reminders/reminders.proto))
     staged over HTTP ingest or dropped into `imports/`, replayed idempotently
     during `trawl update reminders`, and moved to `imports/applied/`.
   - Deduplicates Mac SQLite and iPhone EventKit observations on canonical
     `external_identifier` and `cloudkit_identifier` (with fallback to
     normalized list title and deterministic SHA-256 content hash), merging by
     latest `last_modified_at` while preserving contributing source provenance.

## Commands

- `trawl reminders list [--completed] [--all] [--list NAME] [--limit N]`
- `trawl reminders lists`
- `trawl status reminders`, `trawl update reminders`, `trawl search WORDS --trawler reminders`, `trawl open reminders:<ref>`
