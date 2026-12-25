---
written_by: ai
---

# OpenTrawl for Mac

The Mac app is the human interface to the same local archives and contracts as
the `trawl` CLI. Both surfaces preserve source identities, match semantics,
record refs and failure meanings; they differ only in presentation and
interaction.

## Product promise

Search your local digital life from one calm Mac workspace. Recognise the right
item, see why it matched and read its source-owned context without losing your
place.

## Product model

A sidebar holds Overview, All items and each source app. Overview is the home.
Its constellation draws the source apps, this Mac, and the AI and other Macs
that can read the archive. Below it, a chart counts each app's items by the
week they are dated.

Search is a stable workspace:

```text
query -> matching row -> source-owned record at the match
```

There is no intermediate evidence page. A row helps someone recognise a
result. Selecting it opens the bounded record and anchors the exact match.

## Search matches

A result is a match, not merely a record. It carries the source, record ref,
target anchor, concise source-owned summary, labelled evidence and the small
facts needed to recognise it.

The source owns those meanings. Federation validates, combines and orders the
matches without rewriting them. The protobuf boundary and Swift client preserve
the same facts.

Evidence is exact provenance with a resolvable anchor. It may be message text,
an email passage, a calendar field, a contact field, OCR, an attachment name or
another source-native fact. It is not an invented ranking explanation.

## Opened records

An opened record is one shared typed message, conversation, person, calendar
event, calendar or note, or one bounded trawler-specific detail. A
trawler-specific detail has a name, ordered fields and an optional text body.
Its field values are limited to text, an unsigned count, a time or calendar
date, an amount of money, and a Trawl link.

Long conversations and histories open around the matched target and say when
more exists. The app never hides an unbounded dump behind a click.

## Search workspace

- All-source and source-scoped search use the same field and make the scope
  visible.
- The last committed result page stays stable while a revised query runs. Old
  results are never presented as the answer to a new draft query.
- A wide window keeps the result list and opened record together. A narrow
  window drills into the record and returns to the unchanged list.
- Keyboard and VoiceOver users can reach every source, result, selected state,
  record action and failure meaning.

Rows lead with the thing a person recognises: the conversation or people,
email subject, event, note, photo, post or contact. Detail leads with content,
not archive machinery.

## Record presentation

- Messages show conversation identity and bounded surrounding messages.
- Conversations show their people and recent activity.
- People show names, contact methods and contributing trawlers.
- Calendar events show their title, time, calendar, place, people and details.
- Notes show their folder, times and text.
- Other opened records, including photos and email, use the closed
  trawler-specific detail contract. The app shows a photo's detail beside its
  picture.

The app does not consume an arbitrary document grammar.

## Constellation

- Choosing a source app shows its items.
- Source apps keep a fixed order.
- Healthy sources stay quiet: they show a name and a count. A problem adds a
  dot, or a button in place of the count when the person can act on it there.
- This Mac shows when the archive was last updated.

The app does not show green health dots or `Needs update` housekeeping.

## Honest states

The app distinguishes no matches, partial source failure, total failure,
timeout and a source that is not set up. A problem appears once, next to the
work it affects, and states which sources contributed.

Result bounds are factual. The app may state how many results it shows and
whether more exist. It does not claim `Top 20` without a defined and tested
ranking policy.

## Cross-source ordering

Scores from separate source databases are not automatically comparable, and a
busy source must not silently crowd out the others. Evaluate ordering through
real archive searches for recall, time to the correct open, wrong opens, source
starvation, stability, evidence correctness and latency. Use the simplest
policy with a clear measured win and label it honestly.

## Design principles

1. One local memory, several clients.
2. The constellation is the corpus home and a real scope control.
3. A result identifies the match, not just its container.
4. The row supports recognition; selection opens the record at the match.
5. Sources own meaning; federation composes; clients render and interact.
6. Human presentation is required, bounded and source-authored.
7. Preserve place through stable refs, not a second private UI archive.
8. Remove anything that does not help someone choose a source, recognise a
   result, read a record or act on a problem.
9. Use motion, colour, size and status only for facts the product knows.
10. Prefer one obvious path, safe defaults and no settings zoo.

Verification may read a real archive, but its queries, results, screenshots,
contents, counts and other derived facts stay outside this public repository.
Synthetic data does not prove product behaviour.
