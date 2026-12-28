package main

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit/livearchive"
	"github.com/opentrawl/opentrawl/trawlkit/proto/trawl/index"
	"github.com/opentrawl/opentrawl/trawlkit/render"
)

type sport string
type recorder string
type metres float64
type seconds int64

type activity struct {
	ID        activityID `json:"id"`
	Sport     sport      `json:"type"`
	Source    recorder   `json:"source"`
	Title     string     `json:"name"`
	Notes     string     `json:"description"`
	Start     time.Time  `json:"start_date"`
	WallClock string     `json:"start_date_local"`
	Duration  *seconds   `json:"elapsed_time"`
	Moving    *seconds   `json:"moving_time"`
	Length    *metres    `json:"distance"`
	Climb     *metres    `json:"total_elevation_gain"`
}

const activitySchema livearchive.ArchiveSchema = `
CREATE TABLE IF NOT EXISTS activities(
 id TEXT PRIMARY KEY, sport TEXT NOT NULL, recorder TEXT NOT NULL, title TEXT NOT NULL, notes TEXT NOT NULL,
 started_utc INTEGER NOT NULL, local_time TEXT NOT NULL, elapsed_seconds INTEGER, moving_seconds INTEGER,
 distance_metres REAL, climbing_metres REAL
) STRICT;`

func (a activity) writeActivity(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO activities
 (id,sport,recorder,title,notes,started_utc,local_time,elapsed_seconds,moving_seconds,distance_metres,climbing_metres)
 VALUES(?,?,?,?,?,?,?,?,?,?,?)`, a.ID, a.Sport, a.Source, a.Title, a.Notes, a.Start.Unix(), a.WallClock, a.Duration, a.Moving, a.Length, a.Climb)
	return err
}

func (a activity) save(local time.Time, original []byte, changes *livearchive.Changes[activityID]) error {
	number, ok := strings.CutPrefix(string(a.ID), "i")
	if _, err := strconv.ParseUint(number, 10, 64); !ok || err != nil || a.Start.IsZero() || a.Sport == "" || a.Source == "" {
		return render.ExternalPluginOperationFailed("Activity has no usable identifier, sport, recorder or start time")
	}
	offset := local.Sub(a.Start)
	if offset < -14*time.Hour || offset > 14*time.Hour {
		return render.ExternalPluginOperationFailed("Inconsistent local and UTC activity times")
	}
	title := strings.TrimSpace(a.Title)
	if title == "" {
		title = string(a.Sport)
	}
	doc := &index.IndexedArchiveRecordUpsert{
		RecordKind: index.ArchiveRecordKind_ARCHIVE_RECORD_KIND_HEALTH_RECORD,
		Title:      title, BodyText: a.description(local), DisplayContextTitle: string(a.Sport),
		ObservedSourceLabels: []string{string(a.Source)}, OccurredUnixSeconds: a.Start.Unix(),
		HasOccurredTime: true, HasTimeOfDay: true, UtcOffsetSeconds: int32(offset / time.Second),
	}
	if a.Duration != nil {
		doc.HasEndTime = true
		doc.EndUnixSeconds = doc.OccurredUnixSeconds + int64(*a.Duration)
	}
	return changes.Upsert(livearchive.Record[activityID]{
		ID: a.ID, Index: doc, Original: original, Store: a.writeActivity,
		URL: livearchive.RecordURL("https://intervals.icu/activities/" + string(a.ID)),
	})
}

func (a activity) description(local time.Time) string {
	fields := []string{string(a.Sport), local.Format("2 Jan 2006 15:04 local"), string(a.Source)}
	if a.Length != nil {
		fields = append(fields, fmt.Sprintf("%.2f km", *a.Length/1000))
	}
	if a.Climb != nil {
		fields = append(fields, fmt.Sprintf("%.0f m ascent", *a.Climb))
	}
	if a.Moving != nil {
		fields = append(fields, (time.Duration(*a.Moving)*time.Second).String()+" moving")
	}
	if a.Duration != nil {
		fields = append(fields, (time.Duration(*a.Duration)*time.Second).String()+" elapsed")
	}
	return strings.TrimSpace(strings.Join(fields, " · ") + "\n\n" + a.Notes)
}
