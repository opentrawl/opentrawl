# Inbox trawler


Archives files, URLs, notes, and voice memos dropped from the iPhone Share
Sheet, App Intents, `<stateRoot>/inbox/imports/`, or `trawl inbox add` into
`<stateRoot>/inbox/inbox.db` while keeping every original file immutable under
`<stateRoot>/inbox/originals/<item_id>/<safe_filename>`.

Derived text extraction is stored separately from observed source facts with
extractor provenance (`extractor_name`, `extractor_version`, `extracted_at_unix`,
`extraction_status`, `extraction_error`) so stronger local extractors can
reprocess archived originals at any time via `trawl inbox reextract`.

## Local extractor seam

- **Plain text, Markdown, JSON, CSV, XML, plain URLs, and text-only drops:**
  direct UTF-8 read (`direct-utf8`, capped at 1 MiB for indexed text).
- **PDFs and images (`.pdf`, `.png`, `.jpg`, `.jpeg`, `.heic`, `.heif`, `.webp`, `.tif`, `.tiff`, `.bmp`):**
  runs `OPENTRAWL_INBOX_OCR_CMD` when set, otherwise resolves
  `~/.local/share/opentrawl/extractors/liteparse-ocria/run` or `liteparse-ocria`
  on `PATH` / standard system binary directories (LiteParse + OCRia-nano, 120 s
  timeout). HEIC/HEIF images are transcoded to a temporary PNG via
  `/usr/bin/sips` before invoking the OCR command while leaving the archived
  original untouched. Only when that extractor is not installed and the file is
  a PDF does it fall back to `pdftotext -layout <path> -`
  (`pdftotext-fallback`). Apple Vision OCR is never used.
- **Office documents (`.docx`, `.xlsx`, `.pptx`, `.doc`, `.xls`, `.ppt`, `.odt`, `.rtf`):**
  runs `OPENTRAWL_INBOX_OFFICE_CMD` when set, otherwise resolves `markitdown`
  from `~/.local/share/opentrawl/extractors/markitdown`, `PATH`, or standard
  system binary directories (`/opt/homebrew/bin`, `/usr/local/bin`,
  `/run/current-system/sw/bin`, `/usr/bin`).
- **Audio and voice memos (`.m4a`, `.mp3`, `.wav`, `.aac`, `.ogg`, `.opus`, `.flac`):**
  runs `OPENTRAWL_INBOX_ASR_CMD` when set, otherwise resolves `whisper-cli`
  from `~/.local/share/opentrawl/extractors/whisper-cli`, `PATH`, or standard
  system binary directories together with a model file from
  `OPENTRAWL_INBOX_WHISPER_MODEL` or
  `~/.local/share/opentrawl/extractors/whisper/model.bin`. If no model is
  configured, items stay `pending_extractor` instead of failing.
- Missing or failing extractors never block ingest: the original is archived
  safely and marked `pending_extractor` or `failed` so its title, note, and
  filename remain immediately searchable.

## Commands

- `trawl inbox list [--unfiled] [--status unfiled|filed|archived] [--limit N]`
- `trawl inbox add [PATH] [--title TEXT] [--note TEXT] [--source NAME] [--url URL] [--text TEXT]`
- `trawl inbox file ITEM_ID [--status filed|archived|unfiled] [--note TEXT]`
- `trawl inbox reextract [ITEM_ID] [--all]`
- `trawl status inbox`, `trawl update inbox`, `trawl search WORDS --trawler inbox`, `trawl open inbox:<ref>`
