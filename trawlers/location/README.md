# Location trawler


Archives multi-source passive location fixes, high-rate filming walks, place
visits, Dawarich exports, and GPX tracks into one typed SQLite archive
(`<stateRoot>/location/location.db`) and emits bounded daily summaries and
visits into the unified OpenTrawl search index (`index.db`).

The trawler makes no network requests and reads only batches staged in
`imports/` or files passed explicitly to `import-dawarich` or `import-gpx`.

## Unified multi-source schema

Points use a content hash of the recording time, coordinates, capture mode
and source. Visits have their own identity because Core Location can revise
a coordinate when it supplies the departure time.

1. **iPhone passive CoreLocation (`passive`)** and **Filming Walk (`filming_walk`)**
   - Immutable binary `LocationExportBatch` protobufs staged into
     `<stateRoot>/location/imports/` via `StageLocationExportBatchBinaryImport`
     (see [proto/trawl/location/location.proto](proto/trawl/location/location.proto)).
   - The phone identifies a `CLVisit` by the writer and precise arrival time.
     A departure with no known arrival uses its own timestamp. An absent
     departure means the end time is unknown.
   - On update, the archive also pairs separate arrival and completion
     reports from the same source when each has just one match, their
     arrival times agree within about a second and their accuracy circles
     overlap. Both links open the completed visit. The original reports
     remain in the immutable batches.
2. **Dawarich exports (`dawarich`)**
   - `trawl location import-dawarich PATH` auto-detects Dawarich GeoJSON
     `FeatureCollection`, flat JSON arrays / NDJSON, or CSV exports with a
     header row (such as `psql \copy` of Dawarich `points`).
3. **GPX tracks (`gpx`)**
   - `trawl location import-gpx PATH` stream-parses `.gpx` files or directories.

## Commands

- `trawl location import-dawarich PATH`
- `trawl location import-gpx PATH`
- `trawl location track --after TIME --before TIME [--format gpx|geojson|tsv] [--max-accuracy METERS] [--mode MODE] [--output PATH]`
- `trawl location compare [--after TIME] [--before TIME] [--max-accuracy METERS] [--dawarich-csv PATH]`
  Compares OpenTrawl passive iPhone tracking (`passive`) against Dawarich (`dawarich` rows in `location.db`, or a fresh Dawarich CSV export passed via `--dawarich-csv` without importing) over their overlapping time window, reporting point counts, active span and hours, Haversine distance, median/p90 interval and step distance, median horizontal accuracy, auto-pause wakeup gaps (`> 60 s` and `> 50 m`), and monotonic discharging battery drain rate (`% / hr`).
- `trawl location visits [--after DATE] [--before DATE] [--limit N]`
- `trawl location days [--after DATE] [--before DATE] [--limit N]`
- `trawl status location`, `trawl update location`, `trawl search WORDS --trawler location`, `trawl open location:<ref>`
