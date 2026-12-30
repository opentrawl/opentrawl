# Location trawler


Archives multi-source passive location fixes, high-rate filming walks, place
visits, Dawarich exports, and GPX tracks into one typed SQLite archive
(`<stateRoot>/location/location.db`) and emits bounded daily summaries and
visits into the unified OpenTrawl search index (`index.db`).

The trawler makes no network requests and reads only batches staged in
`imports/` or files passed explicitly to `import-dawarich`, `import-gpx` or
`compare --dawarich-csv`.

## Unified multi-source schema

Points use a content hash of the source, full recording timestamp and
measurements. Redelivery with a different callback time, battery level or
place label does not create another fix. Visits have their own identity
because Core Location can revise a coordinate when it supplies the
departure time.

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
- `trawl location track --after TIME --before TIME [--format gpx|geojson|tsv|raw-tsv] [--max-accuracy METERS] [--mode MODE] [--output PATH]`
- `trawl location compare [--after TIME] [--before TIME] [--max-accuracy METERS] [--dawarich-csv PATH]`
  Compares passive iPhone fixes against imported Dawarich observations or a
  CSV read directly without importing. The report distinguishes the overlap
  from each source's full time span. Battery drain covers the whole device.
- `trawl location visits [--after DATE] [--before DATE] [--limit N]`
- `trawl location days [--after DATE] [--before DATE] [--limit N]`
- `trawl status location`, `trawl update location`, `trawl search WORDS --trawler location`, `trawl open location:<ref>`

## Observations and tracks

Use `--format raw-tsv` for every archived fix in the requested window and
capture mode. Empty measurement fields mean unknown. Negative accuracy marks
an invalid measurement. Callback times remain in the phone's original batches.

Derived tracks, comparisons and daily summaries use at most one fix per second.
By default a fix qualifies if its horizontal accuracy is unknown or at most
65 metres. An explicit positive `--max-accuracy` requires a known value within
that limit. Zero removes the upper limit. Invalid coordinates and measurements
stay out of derived tracks. Use `--mode` to isolate one recording method.

A new source segment or a gap of more than 60 seconds **and** more than
50 metres starts a new track segment. Interval statistics include pauses.
Distance and step statistics exclude the line between segments. Track length
can include GPS drift and does not establish how far someone travelled.

GPX uses separate `trkseg` elements. GeoJSON has one feature per segment,
with isolated fixes as points. Its `coordTimes` and `observations` follow
coordinate order. TSV numbers the segments. Use `--output` to save a file.
