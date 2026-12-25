package unifiedindex

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	status "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/status"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func refreshTrawlerWeeklyHistoryInsideTx(ctx context.Context, tx *sql.Tx, trawler string) error {
	if _, err := tx.ExecContext(ctx, `delete from indexed_trawler_weekly_counts where trawler = ?`, trawler); err != nil {
		return fmt.Errorf("clear weekly counts for %s: %w", trawler, err)
	}
	if _, err := tx.ExecContext(ctx, `delete from indexed_trawler_history_summary where trawler = ?`, trawler); err != nil {
		return fmt.Errorf("clear history summary for %s: %w", trawler, err)
	}
	// Group dated records into Monday 00:00:00 UTC weeks.
	if _, err := tx.ExecContext(ctx, `
insert into indexed_trawler_weekly_counts(trawler, utc_week_start_unix_seconds, record_count)
select
  trawler,
  cast(strftime('%s', date(occurred_unix, 'unixepoch', 'weekday 0', '-6 days')) as integer) as utc_week_start_unix_seconds,
  count(*)
from indexed_archive_records
where trawler = ?
  and occurred_unix is not null
  and occurred_unix <> 0
  and strftime('%Y', occurred_unix, 'unixepoch') is not null
  and cast(strftime('%Y', occurred_unix, 'unixepoch') as integer) > 0
group by utc_week_start_unix_seconds
`, trawler); err != nil {
		return fmt.Errorf("rebuild weekly counts for %s: %w", trawler, err)
	}
	if _, err := tx.ExecContext(ctx, `
insert into indexed_trawler_history_summary(trawler, oldest_occurred_unix, undated_record_count)
select
  ?,
  min(case
    when occurred_unix is not null
     and occurred_unix <> 0
     and strftime('%Y', occurred_unix, 'unixepoch') is not null
     and cast(strftime('%Y', occurred_unix, 'unixepoch') as integer) > 0
    then occurred_unix
  end),
  coalesce(sum(case
    when occurred_unix is null
      or occurred_unix = 0
      or strftime('%Y', occurred_unix, 'unixepoch') is null
      or cast(strftime('%Y', occurred_unix, 'unixepoch') as integer) <= 0
    then 1 else 0
  end), 0)
from indexed_archive_records
where trawler = ?
`, trawler, trawler); err != nil {
		return fmt.Errorf("rebuild history summary for %s: %w", trawler, err)
	}
	return nil
}

// ReadAllTrawlerWeeklyHistories reads the precomputed per-week record counts
// and undated totals from index.db without writing to the database.
func ReadAllTrawlerWeeklyHistories(
	ctx context.Context,
	db *sql.DB,
) (map[string]*status.ArchiveWeeklyHistory, error) {
	if db == nil {
		return nil, nil
	}
	histories := make(map[string]*status.ArchiveWeeklyHistory, 16)

	summaryRows, err := db.QueryContext(ctx, `
select trawler, oldest_occurred_unix, undated_record_count
from indexed_trawler_history_summary
order by trawler asc
`)
	if err != nil {
		return nil, fmt.Errorf("read trawler history summaries: %w", err)
	}
	for summaryRows.Next() {
		var trawler string
		var oldestUnix sql.NullInt64
		var undatedCount int64
		if scanErr := summaryRows.Scan(&trawler, &oldestUnix, &undatedCount); scanErr != nil {
			_ = summaryRows.Close()
			return nil, fmt.Errorf("scan trawler history summary: %w", scanErr)
		}
		history := &status.ArchiveWeeklyHistory{}
		if oldestUnix.Valid {
			history.OldestArchivedRecordTime = timestamppb.New(time.Unix(oldestUnix.Int64, 0).UTC())
		}
		if undatedCount > 0 {
			history.UndatedRecordCount = uint64(undatedCount)
		}
		histories[trawler] = history
	}
	if err := summaryRows.Err(); err != nil {
		_ = summaryRows.Close()
		return nil, err
	}
	_ = summaryRows.Close()

	countRows, err := db.QueryContext(ctx, `
select trawler, utc_week_start_unix_seconds, record_count
from indexed_trawler_weekly_counts
order by trawler asc, utc_week_start_unix_seconds asc
`)
	if err != nil {
		return nil, fmt.Errorf("read trawler weekly counts: %w", err)
	}
	defer func() { _ = countRows.Close() }()

	for countRows.Next() {
		var trawler string
		var weekStartUnix int64
		var count int64
		if scanErr := countRows.Scan(&trawler, &weekStartUnix, &count); scanErr != nil {
			return nil, fmt.Errorf("scan trawler weekly count: %w", scanErr)
		}
		if count <= 0 {
			continue
		}
		history, ok := histories[trawler]
		if !ok {
			history = &status.ArchiveWeeklyHistory{}
			histories[trawler] = history
		}
		history.WeeklyRecordCountsInChronologicalOrder = append(
			history.WeeklyRecordCountsInChronologicalOrder,
			&status.ArchiveWeeklyRecordCount{
				UtcWeekStartUnixSeconds: weekStartUnix,
				RecordCount:             uint64(count),
			},
		)
	}
	if err := countRows.Err(); err != nil {
		return nil, err
	}
	return histories, nil
}
