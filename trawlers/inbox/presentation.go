package inbox

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit"
	command "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/command"
	open "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/open"
	presentation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/presentation"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func inboxItemDisplayTitle(item storedInboxItemRecord) string {
	if title := strings.TrimSpace(item.title); title != "" {
		return title
	}
	if filename := strings.TrimSpace(item.originalFilename); filename != "" {
		return filename
	}
	if sourceURL := strings.TrimSpace(item.sourceURL); sourceURL != "" {
		return sourceURL
	}
	if firstLine := firstNonEmptyLine(item.userNote); firstLine != "" {
		return truncateUTF8StringToByteLimit(firstLine, 120)
	}
	if firstLine := firstNonEmptyLine(item.plainText); firstLine != "" {
		return truncateUTF8StringToByteLimit(firstLine, 120)
	}
	if firstLine := firstNonEmptyLine(item.extraction.extractedText); firstLine != "" {
		return truncateUTF8StringToByteLimit(firstLine, 120)
	}
	return "Inbox item " + string(item.itemIdentifier)
}

func firstNonEmptyLine(text string) string {
	for _, line := range strings.Split(text, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func inboxItemSourceContext(item storedInboxItemRecord) string {
	app := strings.TrimSpace(item.sourceApplicationName)
	device := strings.TrimSpace(item.sourceDeviceName)
	switch {
	case app != "" && device != "":
		return app + " (" + device + ")"
	case app != "":
		return app
	case device != "":
		return device
	default:
		return "Inbox"
	}
}

func inboxItemBodyTextForIndexing(item storedInboxItemRecord) string {
	var parts []string
	if note := strings.TrimSpace(item.userNote); note != "" {
		parts = append(parts, note)
	}
	if extracted := strings.TrimSpace(item.extraction.extractedText); extracted != "" {
		parts = append(parts, extracted)
	} else if plain := strings.TrimSpace(item.plainText); plain != "" {
		parts = append(parts, plain)
	}
	if triageNote := strings.TrimSpace(item.triage.triageNote); triageNote != "" {
		parts = append(parts, triageNote)
	}
	return truncateUTF8StringToByteLimit(strings.Join(parts, "\n\n"), maxIndexedExtractedTextBytes)
}

func inboxItemSearchableText(item storedInboxItemRecord) string {
	parts := []string{
		inboxItemDisplayTitle(item),
		item.userNote,
		item.plainText,
		item.extraction.extractedText,
		item.originalFilename,
		item.mimeType,
		item.sourceURL,
		item.sourceApplicationName,
		item.sourceDeviceName,
		string(item.triage.triageStatus),
		item.triage.triageNote,
		item.extraction.extractorName,
		string(item.extraction.extractionStatus),
	}
	parts = append(parts, item.tags...)
	var nonEmpty []string
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			nonEmpty = append(nonEmpty, trimmed)
		}
	}
	return truncateUTF8StringToByteLimit(strings.Join(nonEmpty, "\n"), maxIndexedExtractedTextBytes)
}

func inboxExtractionLabel(extraction storedInboxItemExtraction) string {
	if extraction.extractionStatus == inboxExtractionStatusExtracted && strings.TrimSpace(extraction.extractedText) == "" {
		return "No text found"
	}
	return inboxExtractionStatusDisplayLabel(extraction.extractionStatus)
}

func inboxItemExtractionCompactSummary(extraction storedInboxItemExtraction) string {
	label := inboxExtractionLabel(extraction)
	if name := strings.TrimSpace(extraction.extractorName); name != "" {
		return label + " (" + name + ")"
	}
	return label
}

func inboxItemExtractionDetailedSummary(extraction storedInboxItemExtraction) string {
	parts := []string{inboxExtractionLabel(extraction)}
	if name := strings.TrimSpace(extraction.extractorName); name != "" {
		if ver := strings.TrimSpace(extraction.extractorVersion); ver != "" {
			parts = append(parts, name+" "+ver)
		} else {
			parts = append(parts, name)
		}
	}
	if extraction.extractedAtUnix > 0 {
		parts = append(parts, time.Unix(extraction.extractedAtUnix, 0).UTC().Format(time.RFC3339))
	}
	summary := strings.Join(parts, " · ")
	if errText := strings.TrimSpace(extraction.extractionError); errText != "" {
		summary += " — " + errText
	}
	return summary
}

func formatInboxByteCount(byteCount int64) string {
	const (
		kib = 1024
		mib = 1024 * kib
	)
	switch {
	case byteCount >= mib:
		return fmt.Sprintf("%.2f MiB (%d bytes)", float64(byteCount)/float64(mib), byteCount)
	case byteCount >= kib:
		return fmt.Sprintf("%.1f KiB (%d bytes)", float64(byteCount)/float64(kib), byteCount)
	default:
		return strconv.FormatInt(byteCount, 10) + " bytes"
	}
}

func textValue(value string) *presentation.TrawlerSpecificCommandPresentationValue {
	return &presentation.TrawlerSpecificCommandPresentationValue{
		TypedValue: &presentation.TrawlerSpecificCommandPresentationValue_Text{Text: value},
	}
}

func exactTimeValue(unixSeconds int64) *presentation.TrawlerSpecificCommandPresentationValue {
	return &presentation.TrawlerSpecificCommandPresentationValue{
		TypedValue: &presentation.TrawlerSpecificCommandPresentationValue_ArchiveRecordAssociatedTimeForDisplay{
			ArchiveRecordAssociatedTimeForDisplay: inboxAssociatedTime(unixSeconds),
		},
	}
}

func inboxAssociatedTime(unixSeconds int64) *presentation.ArchiveRecordAssociatedTimeForDisplay {
	return &presentation.ArchiveRecordAssociatedTimeForDisplay{
		ArchiveRecordAssociatedTime: &presentation.ArchiveRecordAssociatedTimeForDisplay_ExactTime{
			ExactTime: timestamppb.New(time.Unix(unixSeconds, 0).UTC()),
		},
	}
}

func refValue(reference string) *presentation.TrawlerSpecificCommandPresentationValue {
	return &presentation.TrawlerSpecificCommandPresentationValue{
		TypedValue: &presentation.TrawlerSpecificCommandPresentationValue_CanonicalRecordReference{
			CanonicalRecordReference: trawlkit.NewCanonicalArchiveRecordReference(reference),
		},
	}
}

func declarativeTextCommand(label string, args ...string) *presentation.DeclarativeTrawlCommand {
	commandArgs := make([]*presentation.DeclarativeTrawlCommandArgument, 0, len(args))
	for _, arg := range args {
		commandArgs = append(commandArgs, &presentation.DeclarativeTrawlCommandArgument{
			ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: arg},
		})
	}
	return &presentation.DeclarativeTrawlCommand{
		CommandLabel:                         label,
		CommandArgumentsAfterTrawlInvocation: commandArgs,
	}
}

func buildInboxListPresentation(items []storedInboxItemRecord, statusFilter string) *command.TrawlerCommandResponse {
	rows := make([]*presentation.TrawlerSpecificCommandListPresentationRow, 0, len(items))
	for _, item := range items {
		rows = append(rows, &presentation.TrawlerSpecificCommandListPresentationRow{
			ColumnValuesInDisplayOrder: []*presentation.TrawlerSpecificCommandPresentationValue{
				exactTimeValue(item.droppedAtUnix),
				textValue(string(item.triage.triageStatus)),
				textValue(inboxItemDisplayTitle(item)),
				textValue(inboxItemSourceContext(item)),
				textValue(inboxItemExtractionCompactSummary(item.extraction)),
				refValue(item.canonicalReference),
			},
		})
	}

	emptyText := "No inbox items are archived yet."
	if strings.TrimSpace(statusFilter) != "" {
		emptyText = fmt.Sprintf("No %s inbox items are archived.", statusFilter)
	}
	list := &presentation.TrawlerSpecificCommandListPresentation{
		ConciseTextShownWhenListIsEmpty: emptyText,
		FootnotesInDisplayOrder: []string{
			"Run trawl open LINK to read extracted text and original path, or trawl inbox file ITEM_ID --status filed to triage.",
		},
	}
	if len(rows) > 0 {
		list.SectionsInDisplayOrder = []*presentation.TrawlerSpecificCommandListSection{{
			ColumnDisplayNamesInOrder: []string{"when", "status", "title", "source", "extraction", "link"},
			RowsInDisplayOrder:        rows,
		}}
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

func buildOpenedInboxItemPresentation(item storedInboxItemRecord, archiveDir string) *open.TrawlerSpecificOpenedRecordPresentation {
	fields := []*presentation.TrawlerSpecificCommandDetailPresentationField{
		{FieldDisplayName: "Item ID", FieldValue: textValue(string(item.itemIdentifier))},
	}
	if item.droppedAtUnix > 0 {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Dropped",
			FieldValue:       exactTimeValue(item.droppedAtUnix),
		})
	}
	triageValue := string(item.triage.triageStatus)
	if note := strings.TrimSpace(item.triage.triageNote); note != "" {
		triageValue += " — " + note
	}
	fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
		FieldDisplayName: "Triage status",
		FieldValue:       textValue(triageValue),
	})
	fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
		FieldDisplayName: "Source",
		FieldValue:       textValue(inboxItemSourceContext(item)),
	})
	if item.originalFilename != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Filename",
			FieldValue:       textValue(item.originalFilename),
		})
	}
	if item.mimeType != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "MIME type",
			FieldValue:       textValue(item.mimeType),
		})
	}
	if item.contentByteCount > 0 {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Size",
			FieldValue:       textValue(formatInboxByteCount(item.contentByteCount)),
		})
	}
	if originalPath := resolvedOriginalFilePath(archiveDir, item); originalPath != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Original file",
			FieldValue:       textValue(originalPath),
		})
	}
	if item.sourceURL != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Source URL",
			FieldValue:       textValue(item.sourceURL),
		})
	}
	if len(item.tags) > 0 {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Tags",
			FieldValue:       textValue(strings.Join(item.tags, ", ")),
		})
	}
	fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
		FieldDisplayName: "Extraction",
		FieldValue:       textValue(inboxItemExtractionDetailedSummary(item.extraction)),
	})
	if item.userNote != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Note",
			FieldValue:       textValue(item.userNote),
		})
	}

	var nextCommands []*presentation.DeclarativeTrawlCommand
	if item.triage.triageStatus == inboxTriageStatusUnfiled {
		nextCommands = append(nextCommands, declarativeTextCommand(
			"Mark filed", "inbox", "file", string(item.itemIdentifier), "--status", "filed",
		))
	}
	if item.extraction.extractionStatus == inboxExtractionStatusPendingExtractor ||
		item.extraction.extractionStatus == inboxExtractionStatusFailed {
		nextCommands = append(nextCommands, declarativeTextCommand(
			"Re-run extraction", "inbox", "reextract", string(item.itemIdentifier),
		))
	}

	detail := &presentation.TrawlerSpecificCommandDetailPresentation{
		DetailDisplayName:          inboxItemDisplayTitle(item),
		DetailDisplayNameAnchor:    trawlkit.NewRecordAnchorIdentifier(inboxDetailAnchorIdentifier),
		FieldsInDisplayOrder:       fields,
		NextCommandsInDisplayOrder: nextCommands,
	}

	bodyText := strings.TrimSpace(item.extraction.extractedText)
	if bodyText == "" {
		bodyText = strings.TrimSpace(item.plainText)
	}
	switch {
	case bodyText != "":
		detail.Body = &presentation.TrawlerSpecificCommandDetailPresentation_BodyText{BodyText: bodyText}
	case item.extraction.extractionStatus == inboxExtractionStatusPendingExtractor:
		reason := "Text extraction is pending a local extractor. Install the extractor and run: trawl inbox reextract " + string(item.itemIdentifier)
		if item.extraction.extractionError != "" {
			reason = item.extraction.extractionError + ". Run: trawl inbox reextract " + string(item.itemIdentifier)
		}
		detail.Body = &presentation.TrawlerSpecificCommandDetailPresentation_BodyUnavailableExplanation{BodyUnavailableExplanation: reason}
	case item.extraction.extractionStatus == inboxExtractionStatusFailed:
		reason := "Text extraction failed"
		if item.extraction.extractionError != "" {
			reason += ": " + item.extraction.extractionError
		}
		detail.Body = &presentation.TrawlerSpecificCommandDetailPresentation_BodyUnavailableExplanation{BodyUnavailableExplanation: reason}
	case item.storedOriginalRelativePath != "":
		detail.Body = &presentation.TrawlerSpecificCommandDetailPresentation_BodyUnavailableExplanation{
			BodyUnavailableExplanation: "Original archived. No text was extracted.",
		}
	}

	return &open.TrawlerSpecificOpenedRecordPresentation{
		DetailPresentation: detail,
	}
}

func detailCommandResponse(detail *presentation.TrawlerSpecificCommandDetailPresentation) *command.TrawlerCommandResponse {
	return &command.TrawlerCommandResponse{
		TypedTrawlerCommandResponse: &command.TrawlerCommandResponse_TrawlerSpecificCommandResponse{
			TrawlerSpecificCommandResponse: &command.TrawlerSpecificCommandResponse{
				TrawlerSpecificCommandPresentation: &command.TrawlerSpecificCommandResponse_TrawlerSpecificCommandDetailPresentation{
					TrawlerSpecificCommandDetailPresentation: detail,
				},
			},
		},
	}
}

func buildInboxAddReportPresentation(item storedInboxItemRecord, duplicate bool, archiveDir string) *command.TrawlerCommandResponse {
	heading := "Added inbox item"
	if duplicate {
		heading = "Inbox item already archived"
	}
	fields := []*presentation.TrawlerSpecificCommandDetailPresentationField{
		{FieldDisplayName: "Item ID", FieldValue: textValue(string(item.itemIdentifier))},
		{FieldDisplayName: "Link", FieldValue: refValue(item.canonicalReference)},
		{FieldDisplayName: "Title", FieldValue: textValue(inboxItemDisplayTitle(item))},
		{FieldDisplayName: "Triage status", FieldValue: textValue(string(item.triage.triageStatus))},
		{FieldDisplayName: "Extraction", FieldValue: textValue(inboxItemExtractionDetailedSummary(item.extraction))},
	}
	if originalPath := resolvedOriginalFilePath(archiveDir, item); originalPath != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Original file",
			FieldValue:       textValue(originalPath),
		})
	}
	return detailCommandResponse(&presentation.TrawlerSpecificCommandDetailPresentation{
		DetailDisplayName:       heading,
		DetailDisplayNameAnchor: trawlkit.NewRecordAnchorIdentifier(inboxDetailAnchorIdentifier),
		FieldsInDisplayOrder:    fields,
	})
}

func buildInboxFileReportPresentation(item storedInboxItemRecord) *command.TrawlerCommandResponse {
	fields := []*presentation.TrawlerSpecificCommandDetailPresentationField{
		{FieldDisplayName: "Item ID", FieldValue: textValue(string(item.itemIdentifier))},
		{FieldDisplayName: "Link", FieldValue: refValue(item.canonicalReference)},
		{FieldDisplayName: "Title", FieldValue: textValue(inboxItemDisplayTitle(item))},
		{FieldDisplayName: "Triage status", FieldValue: textValue(string(item.triage.triageStatus))},
	}
	if note := strings.TrimSpace(item.triage.triageNote); note != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Triage note",
			FieldValue:       textValue(note),
		})
	}
	return detailCommandResponse(&presentation.TrawlerSpecificCommandDetailPresentation{
		DetailDisplayName:       "Updated inbox triage",
		DetailDisplayNameAnchor: trawlkit.NewRecordAnchorIdentifier(inboxDetailAnchorIdentifier),
		FieldsInDisplayOrder:    fields,
	})
}

func buildInboxReextractReportPresentation(stats inboxContentReextractionStatistics) *command.TrawlerCommandResponse {
	fields := []*presentation.TrawlerSpecificCommandDetailPresentationField{
		{FieldDisplayName: "Evaluated", FieldValue: textValue(strconv.FormatUint(stats.itemsEvaluated, 10))},
		{FieldDisplayName: "Extracted", FieldValue: textValue(strconv.FormatUint(stats.itemsExtracted, 10))},
		{FieldDisplayName: "Pending extractor", FieldValue: textValue(strconv.FormatUint(stats.itemsStillPending, 10))},
		{FieldDisplayName: "Failed", FieldValue: textValue(strconv.FormatUint(stats.itemsFailed, 10))},
	}
	if stats.itemsNotNeeded > 0 {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Not needed",
			FieldValue:       textValue(strconv.FormatUint(stats.itemsNotNeeded, 10)),
		})
	}
	if stats.singleItem != nil {
		fields = append(fields,
			&presentation.TrawlerSpecificCommandDetailPresentationField{
				FieldDisplayName: "Item",
				FieldValue:       refValue(stats.singleItem.canonicalReference),
			},
			&presentation.TrawlerSpecificCommandDetailPresentationField{
				FieldDisplayName: "Extraction",
				FieldValue:       textValue(inboxItemExtractionDetailedSummary(stats.singleItem.extraction)),
			},
		)
	}
	return detailCommandResponse(&presentation.TrawlerSpecificCommandDetailPresentation{
		DetailDisplayName:       "Inbox extraction completed",
		DetailDisplayNameAnchor: trawlkit.NewRecordAnchorIdentifier(inboxDetailAnchorIdentifier),
		FieldsInDisplayOrder:    fields,
	})
}
