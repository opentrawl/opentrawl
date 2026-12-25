package reminders

import (
	"strconv"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit"
	command "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/command"
	open "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/open"
	presentation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/presentation"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	reminderDetailAnchorIdentifier     = "reminder-details"
	reminderListDetailAnchorIdentifier = "reminder-list-details"
	maxInlineListPreviewReminders      = 25
)

type reminderListSummaryRow struct {
	list           *storedReminderList
	displayTitle   string
	reference      string
	openCount      uint64
	completedCount uint64
	sourceLabel    string
}

func reminderDisplayTitle(title string) string {
	cleaned := strings.Join(strings.Fields(title), " ")
	if cleaned == "" {
		return "(untitled reminder)"
	}
	return cleaned
}

func reminderListDisplayTitle(title string) string {
	cleaned := strings.Join(strings.Fields(title), " ")
	if cleaned == "" {
		return "(untitled list)"
	}
	return cleaned
}

func reminderStatusDisplayText(item storedReminderItem) string {
	if item.completed {
		return "Completed"
	}
	if item.flagged {
		return "Open (flagged)"
	}
	return "Open"
}

func reminderConciseSummaryLine(item storedReminderItem) string {
	var parts []string
	parts = append(parts, reminderStatusDisplayText(item))
	if item.listTitle != "" {
		parts = append(parts, item.listTitle)
	}
	if priorityLabel := item.priority.displayLabel(); priorityLabel != "" {
		parts = append(parts, priorityLabel+" priority")
	}
	if item.url != "" {
		parts = append(parts, item.url)
	}
	return strings.Join(parts, " · ")
}

func textPresentationValue(value string) *presentation.TrawlerSpecificCommandPresentationValue {
	return &presentation.TrawlerSpecificCommandPresentationValue{
		TypedValue: &presentation.TrawlerSpecificCommandPresentationValue_Text{Text: value},
	}
}

func unsignedCountPresentationValue(count uint64) *presentation.TrawlerSpecificCommandPresentationValue {
	return &presentation.TrawlerSpecificCommandPresentationValue{
		TypedValue: &presentation.TrawlerSpecificCommandPresentationValue_UnsignedCount{UnsignedCount: count},
	}
}

func referencePresentationValue(reference string) *presentation.TrawlerSpecificCommandPresentationValue {
	return &presentation.TrawlerSpecificCommandPresentationValue{
		TypedValue: &presentation.TrawlerSpecificCommandPresentationValue_CanonicalRecordReference{
			CanonicalRecordReference: trawlkit.NewCanonicalArchiveRecordReference(reference),
		},
	}
}

func reminderAssociatedTimeForDisplay(unixSeconds int64, allDay bool, timeZoneName string, utcOffsetSeconds int32) *presentation.ArchiveRecordAssociatedTimeForDisplay {
	if unixSeconds <= 0 {
		return nil
	}
	loc := time.Local
	var offsetPtr *int32
	if trimmedTZ := strings.TrimSpace(timeZoneName); trimmedTZ != "" {
		if loaded, err := time.LoadLocation(trimmedTZ); err == nil {
			loc = loaded
			_, offset := time.Unix(unixSeconds, 0).In(loc).Zone()
			offsetVal := int32(offset)
			offsetPtr = &offsetVal
		}
	} else if utcOffsetSeconds != 0 {
		loc = time.FixedZone("", int(utcOffsetSeconds))
		offsetVal := utcOffsetSeconds
		offsetPtr = &offsetVal
	}
	t := time.Unix(unixSeconds, 0).In(loc)
	if allDay {
		return &presentation.ArchiveRecordAssociatedTimeForDisplay{
			EventUtcOffsetSecondsRecordedBySourceArchive: offsetPtr,
			ArchiveRecordAssociatedTime: &presentation.ArchiveRecordAssociatedTimeForDisplay_CalendarDate{
				CalendarDate: &presentation.CalendarDate{
					CalendarYear:        int32(t.Year()),
					CalendarMonthNumber: int32(t.Month()),
					CalendarDayOfMonth:  int32(t.Day()),
				},
			},
		}
	}
	return &presentation.ArchiveRecordAssociatedTimeForDisplay{
		EventUtcOffsetSecondsRecordedBySourceArchive: offsetPtr,
		ArchiveRecordAssociatedTime: &presentation.ArchiveRecordAssociatedTimeForDisplay_ExactTime{
			ExactTime: timestamppb.New(time.Unix(unixSeconds, 0).UTC()),
		},
	}
}

func dueTimePresentationValue(item storedReminderItem) *presentation.TrawlerSpecificCommandPresentationValue {
	if item.dueUnix <= 0 {
		return textPresentationValue("")
	}
	return &presentation.TrawlerSpecificCommandPresentationValue{
		TypedValue: &presentation.TrawlerSpecificCommandPresentationValue_ArchiveRecordAssociatedTimeForDisplay{
			ArchiveRecordAssociatedTimeForDisplay: reminderAssociatedTimeForDisplay(
				item.dueUnix,
				item.allDay,
				item.timeZone,
				item.utcOffsetSeconds,
			),
		},
	}
}

func exactTimePresentationValue(unixSeconds int64, timeZoneName string, utcOffsetSeconds int32) *presentation.TrawlerSpecificCommandPresentationValue {
	if unixSeconds <= 0 {
		return textPresentationValue("")
	}
	return &presentation.TrawlerSpecificCommandPresentationValue{
		TypedValue: &presentation.TrawlerSpecificCommandPresentationValue_ArchiveRecordAssociatedTimeForDisplay{
			ArchiveRecordAssociatedTimeForDisplay: reminderAssociatedTimeForDisplay(
				unixSeconds,
				false,
				timeZoneName,
				utcOffsetSeconds,
			),
		},
	}
}

func remindersListCommandResponse(
	emptyText string,
	columns []string,
	rows []*presentation.TrawlerSpecificCommandListPresentationRow,
	totalCount uint64,
	moreRowsExist bool,
	footnotes []string,
) *command.TrawlerCommandResponse {
	list := &presentation.TrawlerSpecificCommandListPresentation{
		ConciseTextShownWhenListIsEmpty: emptyText,
		MoreRowsExist:                   moreRowsExist,
		FootnotesInDisplayOrder:         footnotes,
	}
	if totalCount > 0 {
		list.TotalRowCount = &presentation.TrawlerSpecificCommandListPresentation_ExactTotalRowCount{
			ExactTotalRowCount: totalCount,
		}
	}
	if len(rows) > 0 {
		list.SectionsInDisplayOrder = []*presentation.TrawlerSpecificCommandListSection{
			{
				ColumnDisplayNamesInOrder: columns,
				RowsInDisplayOrder:        rows,
			},
		}
	}
	return &command.TrawlerCommandResponse{
		TypedTrawlerCommandResponse: &command.TrawlerCommandResponse_TrawlerSpecificCommandResponse{
			TrawlerSpecificCommandResponse: &command.TrawlerSpecificCommandResponse{
				TrawlerSpecificCommandPresentation: &command.TrawlerSpecificCommandResponse_TrawlerSpecificCommandListPresentation{
					TrawlerSpecificCommandListPresentation: list,
				},
			},
		},
	}
}

func buildRemindersListPresentation(
	items []storedReminderItem,
	totalMatchingCount uint64,
	emptyText string,
) *command.TrawlerCommandResponse {
	rows := make([]*presentation.TrawlerSpecificCommandListPresentationRow, 0, len(items))
	for _, item := range items {
		rows = append(rows, &presentation.TrawlerSpecificCommandListPresentationRow{
			ColumnValuesInDisplayOrder: []*presentation.TrawlerSpecificCommandPresentationValue{
				textPresentationValue(reminderStatusDisplayText(item)),
				dueTimePresentationValue(item),
				textPresentationValue(reminderDisplayTitle(item.title)),
				textPresentationValue(item.listTitle),
				textPresentationValue(item.priority.displayLabel()),
				referencePresentationValue(item.reference),
			},
		})
	}
	return remindersListCommandResponse(
		emptyText,
		[]string{"status", "due", "title", "list", "priority", "link"},
		rows,
		totalMatchingCount,
		uint64(len(items)) < totalMatchingCount,
		nil,
	)
}

func buildReminderListsPresentation(summaries []reminderListSummaryRow) *command.TrawlerCommandResponse {
	rows := make([]*presentation.TrawlerSpecificCommandListPresentationRow, 0, len(summaries))
	for _, entry := range summaries {
		linkVal := textPresentationValue("")
		if entry.reference != "" {
			linkVal = referencePresentationValue(entry.reference)
		}
		rows = append(rows, &presentation.TrawlerSpecificCommandListPresentationRow{
			ColumnValuesInDisplayOrder: []*presentation.TrawlerSpecificCommandPresentationValue{
				textPresentationValue(entry.displayTitle),
				unsignedCountPresentationValue(entry.openCount),
				unsignedCountPresentationValue(entry.completedCount),
				unsignedCountPresentationValue(entry.openCount + entry.completedCount),
				textPresentationValue(entry.sourceLabel),
				linkVal,
			},
		})
	}
	return remindersListCommandResponse(
		"No reminder lists are archived yet.",
		[]string{"list", "open", "completed", "total", "source", "link"},
		rows,
		uint64(len(summaries)),
		false,
		nil,
	)
}

func buildOpenedReminderItemPresentation(
	item storedReminderItem,
	subtasks []storedReminderItem,
) *open.TrawlerSpecificOpenedRecordPresentation {
	fields := []*presentation.TrawlerSpecificCommandDetailPresentationField{
		{FieldDisplayName: "Status", FieldValue: textPresentationValue(reminderStatusDisplayText(item))},
	}
	if item.listTitle != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "List",
			FieldValue:       textPresentationValue(item.listTitle),
		})
	}
	if item.listCanonicalIdentifier != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "List link",
			FieldValue:       referencePresentationValue(canonicalReminderListReference(item.listCanonicalIdentifier)),
		})
	}
	if item.dueUnix > 0 {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Due",
			FieldValue:       dueTimePresentationValue(item),
		})
	}
	if item.startUnix > 0 {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Start",
			FieldValue:       exactTimePresentationValue(item.startUnix, item.timeZone, item.utcOffsetSeconds),
		})
	}
	if item.completed && item.completedUnix > 0 {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Completed",
			FieldValue:       exactTimePresentationValue(item.completedUnix, item.timeZone, item.utcOffsetSeconds),
		})
	}
	if priorityLabel := item.priority.displayLabel(); priorityLabel != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Priority",
			FieldValue:       textPresentationValue(priorityLabel),
		})
	}
	if item.flagged {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Flagged",
			FieldValue:       textPresentationValue("Yes"),
		})
	}
	if item.parentCanonicalIdentifier != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Parent reminder",
			FieldValue:       referencePresentationValue(canonicalReminderReference(item.parentCanonicalIdentifier)),
		})
	}
	if item.url != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "URL",
			FieldValue:       textPresentationValue(item.url),
		})
	}
	if item.createdUnix > 0 {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Created",
			FieldValue:       exactTimePresentationValue(item.createdUnix, "", 0),
		})
	}
	if item.lastModifiedUnix > 0 {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Last modified",
			FieldValue:       exactTimePresentationValue(item.lastModifiedUnix, "", 0),
		})
	}
	if sourceLabel := formatContributingSourceOriginsForDisplay(item.contributingSourceOrigins); sourceLabel != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Source",
			FieldValue:       textPresentationValue(sourceLabel),
		})
	}
	if item.deviceName != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Device",
			FieldValue:       textPresentationValue(item.deviceName),
		})
	}

	detail := &presentation.TrawlerSpecificCommandDetailPresentation{
		DetailDisplayName:       reminderDisplayTitle(item.title),
		DetailDisplayNameAnchor: trawlkit.NewRecordAnchorIdentifier(reminderDetailAnchorIdentifier),
		FieldsInDisplayOrder:    fields,
	}
	if strings.TrimSpace(item.notes) != "" {
		detail.Body = &presentation.TrawlerSpecificCommandDetailPresentation_BodyText{
			BodyText: item.notes,
		}
		detail.BodyAnchor = trawlkit.NewRecordAnchorIdentifier("notes")
	}
	if len(subtasks) > 0 {
		detail.RelatedRecordsHeading = "Subtasks (" + strconv.Itoa(len(subtasks)) + ")"
		for _, sub := range subtasks {
			subFields := []*presentation.TrawlerSpecificCommandDetailPresentationField{
				{FieldDisplayName: "Status", FieldValue: textPresentationValue(reminderStatusDisplayText(sub))},
				{FieldDisplayName: "Link", FieldValue: referencePresentationValue(sub.reference)},
			}
			if sub.dueUnix > 0 {
				subFields = append(subFields, &presentation.TrawlerSpecificCommandDetailPresentationField{
					FieldDisplayName: "Due",
					FieldValue:       dueTimePresentationValue(sub),
				})
			}
			subDetail := &presentation.TrawlerSpecificCommandDetailPresentation{
				DetailDisplayName:       reminderDisplayTitle(sub.title),
				DetailDisplayNameAnchor: trawlkit.NewRecordAnchorIdentifier(reminderDetailAnchorIdentifier),
				FieldsInDisplayOrder:    subFields,
			}
			if strings.TrimSpace(sub.notes) != "" {
				subDetail.Body = &presentation.TrawlerSpecificCommandDetailPresentation_BodyText{BodyText: sub.notes}
			}
			detail.RelatedRecordsInDisplayOrder = append(detail.RelatedRecordsInDisplayOrder, subDetail)
		}
	}
	return &open.TrawlerSpecificOpenedRecordPresentation{
		DetailPresentation: detail,
	}
}

func buildOpenedReminderListPresentation(
	list storedReminderList,
	openCount uint64,
	completedCount uint64,
	previewItems []storedReminderItem,
) *open.TrawlerSpecificOpenedRecordPresentation {
	fields := []*presentation.TrawlerSpecificCommandDetailPresentationField{
		{FieldDisplayName: "Open reminders", FieldValue: unsignedCountPresentationValue(openCount)},
		{FieldDisplayName: "Completed reminders", FieldValue: unsignedCountPresentationValue(completedCount)},
		{FieldDisplayName: "Total reminders", FieldValue: unsignedCountPresentationValue(openCount + completedCount)},
	}
	if list.accountName != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Account",
			FieldValue:       textPresentationValue(list.accountName),
		})
	}
	if sourceLabel := formatContributingSourceOriginsForDisplay(list.contributingSourceOrigins); sourceLabel != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Source",
			FieldValue:       textPresentationValue(sourceLabel),
		})
	}
	if list.deviceName != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Device",
			FieldValue:       textPresentationValue(list.deviceName),
		})
	}

	detail := &presentation.TrawlerSpecificCommandDetailPresentation{
		DetailDisplayName:       reminderListDisplayTitle(list.title),
		DetailDisplayNameAnchor: trawlkit.NewRecordAnchorIdentifier(reminderListDetailAnchorIdentifier),
		FieldsInDisplayOrder:    fields,
	}
	if list.title != "" {
		detail.NextCommandsInDisplayOrder = []*presentation.DeclarativeTrawlCommand{
			{
				CommandLabel: "List reminders in this list",
				CommandArgumentsAfterTrawlInvocation: []*presentation.DeclarativeTrawlCommandArgument{
					{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: "reminders"}},
					{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: "list"}},
					{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: "--list"}},
					{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: list.title}},
				},
			},
		}
	}
	if len(previewItems) > 0 {
		detail.RelatedRecordsHeading = "Open reminders"
		limit := min(len(previewItems), maxInlineListPreviewReminders)
		for _, item := range previewItems[:limit] {
			itemFields := []*presentation.TrawlerSpecificCommandDetailPresentationField{
				{FieldDisplayName: "Status", FieldValue: textPresentationValue(reminderStatusDisplayText(item))},
				{FieldDisplayName: "Link", FieldValue: referencePresentationValue(item.reference)},
			}
			if item.dueUnix > 0 {
				itemFields = append(itemFields, &presentation.TrawlerSpecificCommandDetailPresentationField{
					FieldDisplayName: "Due",
					FieldValue:       dueTimePresentationValue(item),
				})
			}
			if priorityLabel := item.priority.displayLabel(); priorityLabel != "" {
				itemFields = append(itemFields, &presentation.TrawlerSpecificCommandDetailPresentationField{
					FieldDisplayName: "Priority",
					FieldValue:       textPresentationValue(priorityLabel),
				})
			}
			related := &presentation.TrawlerSpecificCommandDetailPresentation{
				DetailDisplayName:       reminderDisplayTitle(item.title),
				DetailDisplayNameAnchor: trawlkit.NewRecordAnchorIdentifier(reminderDetailAnchorIdentifier),
				FieldsInDisplayOrder:    itemFields,
			}
			if strings.TrimSpace(item.notes) != "" {
				related.Body = &presentation.TrawlerSpecificCommandDetailPresentation_BodyText{BodyText: item.notes}
			}
			detail.RelatedRecordsInDisplayOrder = append(detail.RelatedRecordsInDisplayOrder, related)
		}
	}
	return &open.TrawlerSpecificOpenedRecordPresentation{
		DetailPresentation: detail,
	}
}
