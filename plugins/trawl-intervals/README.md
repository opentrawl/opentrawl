# Intervals.icu activity reader

Build this standalone Go plugin for your own Intervals.icu account. It reads
the live service and keeps a local activity history. It runs only if you
install it. You do not need an export or a separate MCP server.

**Coverage.** Intervals.icu returns placeholders for Strava imports. This
reader skips those placeholders. A ride recorded directly by another source
may still be available. The [Intervals.icu API guide](https://forum.intervals.icu/t/api-access-to-intervals-icu/609)
explains the restriction. Check your account before relying on its coverage.

## What it reads

The reader uses HTTPS GET requests to intervals.icu for the authenticated
athlete ID and selected activity fields. It saves the source ID, name,
description, recorder, sport, start time, offset, duration, moving time,
distance and ascent when available. It does not request routes, streams,
attachments, health readings or planned workouts.

The first update reads history in pages of 100. Each committed page becomes
searchable. If interrupted, the next update resumes from the boundary day.
A day that fills an entire page stops the import with an error. On refresh
the reader revisits the previous fortnight. The first update of each new
UTC month scans older activities for late uploads and edits. The latest
record replaces the previous one at the same link. A missing row does not
remove an archived activity.

## Build and connect

Use a version of OpenTrawl with `trawl skill --plugins`. Build from this
directory in a matching checkout with Go and a C compiler.

```sh
CGO_ENABLED=1 go build -tags=sqlite_fts5 -o ./trawl-intervals ./cmd/trawl-intervals
trawl plugin inspect ./trawl-intervals
```

Unrestricted local MCP sessions can read the new source immediately.
Check the exact binary hash, archive, hosts, credentials and agents with
access. Set approved_sha256 to the reviewed digest. If inspection requires
`--reuse-source intervals`, add it only after confirming the existing data
and agent access should belong to this reader.

```sh
trawl plugin install ./trawl-intervals --sha256 "${approved_sha256:?}" \
  --allow-host intervals.icu:443 --allow-read-secret api-key --allow-write-secret api-key
trawl intervals connect --file "${private_key_file:?}"
```

Use a private, short-lived file containing just your personal API key.
Remove the file immediately after connection. The key can authorise more
than reads. Keep it private. OpenTrawl uses the macOS Keychain for the
default archive and an encrypted credential file for separate state roots.
This personal reader does not collect keys on a server. For a service for
multiple users, follow the provider's [authorisation rules](https://www.intervals.icu/api-terms/).

```sh
trawl update intervals
trawl status intervals
trawl search --trawler intervals "${sport:?}"
```

Set sport to a sport in your history. Open the returned link with
`trawl open` and give that link to `trawl around` to see nearby photos,
calendar events or messages. An agent can read only the archives its
connection permits. Anything it reads can reach the agent's AI provider.

Run `trawl intervals disconnect` to forget the key and stop background
refresh. The archive stays available offline. Run `trawl plugin remove intervals`
after disconnect to remove the executable. This retains the local archive.

## Adapt the code

[The entry point](cmd/trawl-intervals/main.go) identifies the athlete,
reads a page and chooses the next position. [The activity type](cmd/trawl-intervals/activity.go)
owns the SQLite schema, measurements and search projection. The
[shared reader](../../trawlkit/livearchive) handles transactions, links,
presentation and the sandbox protocol. For an independent module, follow
`trawl skill --plugins` and pin the SDK instead of using a local replacement.
