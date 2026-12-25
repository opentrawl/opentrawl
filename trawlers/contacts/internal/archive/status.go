package archive

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit/state"
	ckstore "github.com/opentrawl/opentrawl/trawlkit/store"
)

func (s *Store) Status(ctx context.Context) (Status, error) {
	out := Status{}
	db := s.store.DB()
	archivedPersonCount, err := countTable(ctx, db, "people")
	if err != nil {
		return Status{}, err
	}
	out.People = archivedPersonCount
	out.LastSuccessfullyCompletedArchiveUpdateTime, err = lastSuccessfullyCompletedArchiveUpdateTime(ctx, db)
	if err != nil {
		return Status{}, err
	}
	out.NewestArchivedRecordTime, err = newestContactsArchiveRecordTime(ctx, db)
	if err != nil {
		return Status{}, err
	}
	return out, nil
}

func newestContactsArchiveRecordTime(ctx context.Context, db *sql.DB) (time.Time, error) {
	var newestPersonUpdatedAt sql.NullString
	if err := db.QueryRowContext(ctx, `select max(updated_at) from people where trim(updated_at) <> ''`).Scan(&newestPersonUpdatedAt); err != nil {
		return time.Time{}, err
	}
	return parseTime(newestPersonUpdatedAt.String), nil
}

func lastSuccessfullyCompletedArchiveUpdateTime(ctx context.Context, db *sql.DB) (time.Time, error) {
	record, found, err := state.New(db).Get(
		ctx,
		AppID,
		contactsArchiveUpdateMarkerEntityType,
		lastSuccessfullyCompletedContactsArchiveUpdateTimeMarkerIdentity,
	)
	if err != nil || !found {
		return time.Time{}, err
	}
	completedAt, err := time.Parse(time.RFC3339Nano, record.Value)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse last successfully completed Contacts archive update time: %w", err)
	}
	return completedAt, nil
}

func countTable(ctx context.Context, db *sql.DB, table string) (int64, error) {
	var count int64
	err := db.QueryRowContext(ctx, `select count(*) from `+ckstore.QuoteIdent(table)).Scan(&count)
	return count, err
}
