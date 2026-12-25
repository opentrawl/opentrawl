package archive

import (
	"context"
	"fmt"
	"strings"
	"time"
)

func (s *Store) ListCalendarsWithActiveOrFutureEventCounts(
	ctx context.Context,
	activeOrFutureCalendarEventSelectionTime time.Time,
) ([]Calendar, error) {
	rows, err := s.store.DB().QueryContext(ctx, `
select c.calendar_id, c.source_row_id, c.title, c.type, c.external_id,
       c.store_id, c.account_name, c.account_type, c.account_disabled,
       c.meaning, c.meaning_stated_at, count(e.event_uid),
       count(case when e.end_unix >= ? then e.event_uid end)
from calendars c
left join events e on e.calendar_id = c.calendar_id
group by c.calendar_id, c.source_row_id, c.title, c.type, c.external_id,
         c.store_id, c.account_name, c.account_type, c.account_disabled,
         c.meaning, c.meaning_stated_at
order by c.account_name, c.title, c.calendar_id`, activeOrFutureCalendarEventSelectionTime.Unix())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	calendars := []Calendar{}
	for rows.Next() {
		calendar, err := scanCalendarWithActiveOrFutureEventCount(rows)
		if err != nil {
			return nil, err
		}
		calendars = append(calendars, calendar)
	}
	return calendars, rows.Err()
}

func (s *Store) SetCalendarOwnerOrPurposeAnnotation(
	ctx context.Context,
	calendarIdentifier CalendarIdentifier,
	ownerOrPurposeDescription string,
	statedTime time.Time,
) error {
	result, err := s.store.DB().ExecContext(ctx, `
update calendars
set meaning = ?, meaning_stated_at = ?
where calendar_id = ?`, ownerOrPurposeDescription, statedTime.Format(time.DateOnly), string(calendarIdentifier))
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		return fmt.Errorf("calendar not found: %s", calendarIdentifier)
	}
	return nil
}

func (s *Store) CalendarWithActiveOrFutureEventCount(
	ctx context.Context,
	calendarIdentifier CalendarIdentifier,
	activeOrFutureCalendarEventSelectionTime time.Time,
) (Calendar, error) {
	row := s.store.DB().QueryRowContext(ctx, `
select c.calendar_id, c.source_row_id, c.title, c.type, c.external_id,
       c.store_id, c.account_name, c.account_type, c.account_disabled,
       c.meaning, c.meaning_stated_at, count(e.event_uid),
       count(case when e.end_unix >= ? then e.event_uid end)
from calendars c
left join events e on e.calendar_id = c.calendar_id
where c.calendar_id = ?
group by c.calendar_id, c.source_row_id, c.title, c.type, c.external_id,
         c.store_id, c.account_name, c.account_type, c.account_disabled,
         c.meaning, c.meaning_stated_at`, activeOrFutureCalendarEventSelectionTime.Unix(), string(calendarIdentifier))
	return scanCalendarWithActiveOrFutureEventCount(row)
}

type calendarScanner interface {
	Scan(dest ...any) error
}

func scanCalendarWithActiveOrFutureEventCount(row calendarScanner) (Calendar, error) {
	var calendar Calendar
	var disabled int64
	var ownerOrPurposeDescription, ownerOrPurposeDescriptionStatedDate string
	if err := row.Scan(&calendar.ID, &calendar.SourceRowID, &calendar.Title, &calendar.Type, &calendar.ExternalID,
		&calendar.StoreID, &calendar.AccountName, &calendar.AccountType, &disabled, &ownerOrPurposeDescription,
		&ownerOrPurposeDescriptionStatedDate, &calendar.EventCount, &calendar.ActiveOrFutureEventCount); err != nil {
		return Calendar{}, err
	}
	annotation, err := calendarOwnerOrPurposeAnnotationFromStoredValues(
		ownerOrPurposeDescription,
		ownerOrPurposeDescriptionStatedDate,
	)
	if err != nil {
		return Calendar{}, err
	}
	calendar.AccountDisabled = disabled != 0
	calendar.CalendarOwnerOrPurposeAnnotation = annotation
	return calendar, nil
}

func calendarOwnerOrPurposeAnnotationFromStoredValues(
	description string,
	descriptionStatedDate string,
) (*CalendarOwnerOrPurposeAnnotation, error) {
	description = strings.TrimSpace(description)
	descriptionStatedDate = strings.TrimSpace(descriptionStatedDate)
	if description == "" && descriptionStatedDate == "" {
		return nil, nil
	}
	if description == "" || descriptionStatedDate == "" {
		return nil, fmt.Errorf("calendar owner or purpose annotation is incomplete")
	}
	parsedDescriptionStatedDate, err := time.Parse("2006-01-02", descriptionStatedDate)
	if err != nil {
		return nil, fmt.Errorf("parse calendar owner or purpose annotation stated date: %w", err)
	}
	return &CalendarOwnerOrPurposeAnnotation{
		CalendarOwnerOrPurposeDescription: description,
		CalendarOwnerOrPurposeDescriptionStatedDate: CalendarOwnerOrPurposeDescriptionStatedDate{
			CalendarYear:        int32(parsedDescriptionStatedDate.Year()),
			CalendarMonthNumber: int32(parsedDescriptionStatedDate.Month()),
			CalendarDayOfMonth:  int32(parsedDescriptionStatedDate.Day()),
		},
	}, nil
}
