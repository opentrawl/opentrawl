package calendar

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/calendar/internal/archive"
	"github.com/opentrawl/opentrawl/calendar/internal/calendarstore"
	"github.com/opentrawl/opentrawl/trawlkit"
	update "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/update"
	"google.golang.org/protobuf/proto"
)

func (c *Crawler) Update(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*update.TrawlerArchiveUpdateReport, error) {
	updateStarted := time.Now()
	req.ReportTrawlerCommandProgress(trawlkit.Progress{Phase: "source", Message: "reading Calendar data"})
	data, err := calendarstore.Read(ctx, calendarstore.DefaultPath())
	if err != nil {
		return nil, sourceErr(fmt.Errorf("read Calendar data: %w", err))
	}
	readElapsed := time.Since(updateStarted)
	eventCount := int64(len(data.Events))
	req.ReportTrawlerCommandProgress(trawlkit.Progress{Phase: "archive", Total: eventCount, Message: "writing archive"})
	st, err := archive.Use(ctx, req.OpenedTrawlerArchiveStore)
	if err != nil {
		return nil, err
	}
	writeStarted := time.Now()
	stats, err := st.ApplySnapshot(ctx, archiveCalendars(data.Calendars), archiveEvents(data.Events), archive.NewRunID(), writeStarted)
	if err != nil {
		return nil, err
	}
	req.ReportTrawlerCommandProgress(trawlkit.Progress{Phase: "archive", Done: eventCount, Total: eventCount, Message: "wrote archive"})
	_ = req.TrawlerCommandLog.Info("update_done", strings.Join([]string{
		"calendars=" + strconv.Itoa(stats.Calendars),
		"events=" + strconv.Itoa(stats.Events),
		"new=" + strconv.Itoa(stats.NewEvents),
		"changed=" + strconv.Itoa(stats.ChangedEvents),
		"deleted=" + strconv.Itoa(stats.DeletedEvents),
		"read_ms=" + elapsedMS(readElapsed),
		"write_ms=" + elapsedMS(time.Since(writeStarted)),
	}, " "))
	return &update.TrawlerArchiveUpdateReport{
		ArchiveRecordCountAddedByThisUpdate:   proto.Uint64(uint64(stats.NewEvents)),
		ArchiveRecordCountUpdatedByThisUpdate: proto.Uint64(uint64(stats.ChangedEvents)),
		ArchiveRecordCountRemovedByThisUpdate: proto.Uint64(uint64(stats.DeletedEvents)),
	}, nil
}

func archiveCalendars(calendars []calendarstore.Calendar) []archive.Calendar {
	out := make([]archive.Calendar, 0, len(calendars))
	for _, calendar := range calendars {
		out = append(out, archive.Calendar{
			ID:              archive.CalendarIdentifier(strconv.FormatInt(calendar.RowID, 10)),
			SourceRowID:     calendar.RowID,
			Title:           strings.TrimSpace(calendar.Title),
			Type:            calendar.Type,
			ExternalID:      strings.TrimSpace(calendar.ExternalID),
			StoreID:         calendar.StoreID,
			AccountName:     strings.TrimSpace(calendar.StoreName),
			AccountType:     calendar.StoreType,
			AccountDisabled: calendar.StoreDisabled,
		})
	}
	return out
}

func archiveEvents(events []calendarstore.Event) []archive.Event {
	out := make([]archive.Event, 0, len(events))
	for _, event := range events {
		uid := eventUID(event)
		calendarIdentifier := archive.CalendarIdentifier(strconv.FormatInt(event.Calendar.RowID, 10))
		attendees := archiveAttendees(event.Attendees)
		location := archive.Location{Title: strings.TrimSpace(event.Location.Title), Address: strings.TrimSpace(event.Location.Address)}
		out = append(out, archive.Event{
			UID:              uid,
			SourceRowID:      event.RowID,
			UUID:             strings.TrimSpace(event.UUID),
			UniqueIdentifier: strings.TrimSpace(event.UniqueIdentifier),
			Calendar: archive.CalendarProvenance{
				ID:         calendarIdentifier,
				Title:      strings.TrimSpace(event.Calendar.Title),
				Type:       event.Calendar.Type,
				ExternalID: strings.TrimSpace(event.Calendar.ExternalID),
			},
			Account: archive.AccountProvenance{
				Name: strings.TrimSpace(event.Calendar.StoreName),
				Type: event.Calendar.StoreType,
			},
			Start:              event.Start.Value,
			End:                event.End.Value,
			StartUnix:          event.Start.Unix,
			EndUnix:            event.End.Unix,
			AllDay:             event.AllDay,
			Summary:            strings.TrimSpace(event.Summary),
			Description:        strings.TrimSpace(event.Description),
			Status:             archive.NormalizeEventStatus(event.Status),
			URL:                strings.TrimSpace(event.URL),
			HasRecurrences:     event.HasRecurrences,
			Availability:       event.Availability,
			Organizer:          archivePerson(event.Organizer),
			Location:           location,
			Attendees:          attendees,
			ParticipantsText:   participantsText(attendees),
			LocationSearchText: locationSearchText(location),
		})
	}
	return out
}

func eventUID(event calendarstore.Event) string {
	for _, value := range []string{event.UUID, event.UniqueIdentifier} {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return "row:" + strconv.FormatInt(event.RowID, 10)
}

func archivePerson(person calendarstore.Person) archive.Person {
	return archive.Person{
		DisplayName: strings.TrimSpace(person.DisplayName),
		Email:       strings.TrimSpace(person.Email),
		PhoneNumber: strings.TrimSpace(person.PhoneNumber),
	}
}

func archiveAttendees(items []calendarstore.Participant) []archive.Attendee {
	out := make([]archive.Attendee, 0, len(items))
	for _, item := range items {
		out = append(out, archive.Attendee{
			DisplayName: strings.TrimSpace(item.DisplayName),
			Email:       strings.TrimSpace(item.Email),
			PhoneNumber: strings.TrimSpace(item.PhoneNumber),
			Address:     strings.TrimSpace(item.Address),
			RSVPStatus:  strings.TrimSpace(item.RSVPStatus),
			Role:        strings.TrimSpace(item.Role),
			Self:        item.Self,
			Comment:     strings.TrimSpace(item.Comment),
		})
	}
	return out
}

func participantsText(attendees []archive.Attendee) string {
	parts := make([]string, 0, len(attendees)*3)
	for _, attendee := range attendees {
		parts = appendIfNotEmpty(parts, attendee.DisplayName)
		parts = appendIfNotEmpty(parts, attendee.Email)
		parts = appendIfNotEmpty(parts, attendee.PhoneNumber)
	}
	return strings.Join(parts, " ")
}

func locationSearchText(location archive.Location) string {
	return strings.TrimSpace(strings.Join([]string{location.Title, location.Address}, " "))
}

func appendIfNotEmpty(values []string, value string) []string {
	if strings.TrimSpace(value) == "" {
		return values
	}
	return append(values, strings.TrimSpace(value))
}

func elapsedMS(value time.Duration) string {
	return strconv.FormatInt(value.Milliseconds(), 10)
}
