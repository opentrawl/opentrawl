package location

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

const locationDetailAnchorIdentifier = "location-details"

func locationTextValue(value string) *presentation.TrawlerSpecificCommandPresentationValue {
	return &presentation.TrawlerSpecificCommandPresentationValue{
		TypedValue: &presentation.TrawlerSpecificCommandPresentationValue_Text{Text: value},
	}
}

func locationCountValue(count uint64) *presentation.TrawlerSpecificCommandPresentationValue {
	return &presentation.TrawlerSpecificCommandPresentationValue{
		TypedValue: &presentation.TrawlerSpecificCommandPresentationValue_UnsignedCount{UnsignedCount: count},
	}
}

func locationExactTimeValue(unixSeconds int64) *presentation.TrawlerSpecificCommandPresentationValue {
	return &presentation.TrawlerSpecificCommandPresentationValue{
		TypedValue: &presentation.TrawlerSpecificCommandPresentationValue_ArchiveRecordAssociatedTimeForDisplay{
			ArchiveRecordAssociatedTimeForDisplay: locationAssociatedTime(unixSeconds, false, ""),
		},
	}
}

func locationCalendarDateValue(calendarDate string) *presentation.TrawlerSpecificCommandPresentationValue {
	return &presentation.TrawlerSpecificCommandPresentationValue{
		TypedValue: &presentation.TrawlerSpecificCommandPresentationValue_ArchiveRecordAssociatedTimeForDisplay{
			ArchiveRecordAssociatedTimeForDisplay: locationAssociatedTime(0, true, calendarDate),
		},
	}
}

func locationAssociatedTime(unixSeconds int64, calendarDateOnly bool, calendarDate string) *presentation.ArchiveRecordAssociatedTimeForDisplay {
	if calendarDateOnly {
		if parsed, err := time.Parse("2006-01-02", calendarDate); err == nil {
			return &presentation.ArchiveRecordAssociatedTimeForDisplay{
				ArchiveRecordAssociatedTime: &presentation.ArchiveRecordAssociatedTimeForDisplay_CalendarDate{
					CalendarDate: &presentation.CalendarDate{
						CalendarYear:        int32(parsed.Year()),
						CalendarMonthNumber: int32(parsed.Month()),
						CalendarDayOfMonth:  int32(parsed.Day()),
					},
				},
			}
		}
	}
	return &presentation.ArchiveRecordAssociatedTimeForDisplay{
		ArchiveRecordAssociatedTime: &presentation.ArchiveRecordAssociatedTimeForDisplay_ExactTime{
			ExactTime: timestamppb.New(time.Unix(unixSeconds, 0)),
		},
	}
}

func locationRefValue(reference string) *presentation.TrawlerSpecificCommandPresentationValue {
	return &presentation.TrawlerSpecificCommandPresentationValue{
		TypedValue: &presentation.TrawlerSpecificCommandPresentationValue_CanonicalRecordReference{
			CanonicalRecordReference: trawlkit.NewCanonicalArchiveRecordReference(reference),
		},
	}
}

func formatLocationDuration(duration time.Duration) string {
	if duration <= 0 {
		return "0 min"
	}
	if duration < time.Minute {
		return strconv.Itoa(int(duration.Round(time.Second).Seconds())) + " s"
	}
	rounded := duration.Round(time.Minute)
	hours := int(rounded.Hours())
	minutes := int(rounded.Minutes()) % 60
	if hours == 0 {
		return strconv.Itoa(minutes) + " min"
	}
	if minutes == 0 {
		return strconv.Itoa(hours) + " h"
	}
	return strconv.Itoa(hours) + " h " + strconv.Itoa(minutes) + " min"
}

func formatLocationDistance(meters float64) string {
	if meters < 1000 {
		return strconv.FormatFloat(meters, 'f', 0, 64) + " m"
	}
	return strconv.FormatFloat(meters/1000.0, 'f', 2, 64) + " km"
}

func formatLocationBounds(minLat, maxLat, minLon, maxLon float64) string {
	return fmt.Sprintf("lat %s..%s, lon %s..%s",
		strconv.FormatFloat(minLat, 'f', 4, 64),
		strconv.FormatFloat(maxLat, 'f', 4, 64),
		strconv.FormatFloat(minLon, 'f', 4, 64),
		strconv.FormatFloat(maxLon, 'f', 4, 64),
	)
}

func formatLocationCoordinates(lat, lon float64) string {
	return strconv.FormatFloat(lat, 'f', 5, 64) + ", " + strconv.FormatFloat(lon, 'f', 5, 64)
}

func formatCaptureModesList(modes []locationCaptureModeKey) string {
	if len(modes) == 0 {
		return ""
	}
	names := make([]string, 0, len(modes))
	for _, m := range modes {
		names = append(names, locationCaptureModeDisplayName(m))
	}
	return strings.Join(names, ", ")
}

func locationDayTitle(day locationDailyRollup) string {
	headline := day.primaryPlaceHeadline()
	if headline != "" {
		return "Location " + day.calendarDate + " — " + headline
	}
	return "Location " + day.calendarDate
}

func locationDaySummaryFacts(day locationDailyRollup) []string {
	var facts []string
	if day.pointCount > 0 {
		facts = append(facts, fmt.Sprintf("%d points", day.pointCount))
	}
	if day.distanceMeters > 0 {
		facts = append(facts, formatLocationDistance(day.distanceMeters))
	}
	if len(day.visits) > 0 {
		label := "visits"
		if len(day.visits) == 1 {
			label = "visit"
		}
		facts = append(facts, fmt.Sprintf("%d %s", len(day.visits), label))
	}
	if modes := formatCaptureModesList(day.captureModes); modes != "" {
		facts = append(facts, modes)
	}
	if headline := day.primaryPlaceHeadline(); headline != "" {
		facts = append(facts, headline)
	} else if day.hasBounds {
		facts = append(facts, formatLocationBounds(
			day.minLatitudeDegrees,
			day.maxLatitudeDegrees,
			day.minLongitudeDegrees,
			day.maxLongitudeDegrees,
		))
	}
	return facts
}

func locationDaySearchableText(day locationDailyRollup) string {
	parts := []string{
		"location day track",
		day.calendarDate,
	}
	parts = append(parts, day.places...)
	parts = append(parts, day.localities...)
	parts = append(parts, day.countries...)
	parts = append(parts, day.sources...)
	for _, m := range day.captureModes {
		parts = append(parts, string(m), locationCaptureModeDisplayName(m))
	}
	for _, v := range day.visits {
		parts = append(parts, v.placeName, v.locality, v.country)
	}
	return strings.TrimSpace(strings.Join(parts, " "))
}

func locationVisitTitle(visit storedLocationVisit) string {
	if p := strings.TrimSpace(visit.placeName); p != "" {
		return p
	}
	if region := locationVisitRegionText(visit); region != "" {
		return "Visit in " + region
	}
	return "Visit at " + formatLocationCoordinates(visit.latitudeDegrees, visit.longitudeDegrees)
}

func locationVisitRegionText(visit storedLocationVisit) string {
	var parts []string
	if l := strings.TrimSpace(visit.locality); l != "" {
		parts = append(parts, l)
	}
	if c := strings.TrimSpace(visit.country); c != "" {
		parts = append(parts, c)
	}
	return strings.Join(parts, ", ")
}

func locationVisitDurationText(visit storedLocationVisit) string {
	if visit.departureOnly() {
		return "arrival unknown"
	}
	if !visit.hasCompletedDeparture() {
		return "departure unknown"
	}
	return formatLocationDuration(time.Duration(visit.departureUnix-visit.arrivalUnix) * time.Second)
}

func locationVisitSummaryFacts(visit storedLocationVisit) []string {
	facts := []string{locationVisitDurationText(visit)}
	if region := locationVisitRegionText(visit); region != "" {
		facts = append(facts, region)
	}
	facts = append(facts, formatLocationCoordinates(visit.latitudeDegrees, visit.longitudeDegrees))
	if visit.sourceName != "" {
		facts = append(facts, visit.sourceName)
	}
	return facts
}

func locationVisitSearchableText(visit storedLocationVisit) string {
	parts := []string{
		"location visit place",
		visit.calendarDate,
		visit.placeName,
		visit.locality,
		visit.country,
		visit.sourceName,
		visit.deviceName,
		formatLocationCoordinates(visit.latitudeDegrees, visit.longitudeDegrees),
	}
	return strings.TrimSpace(strings.Join(parts, " "))
}

func locationListResponse(
	emptyText string,
	columns []string,
	rows []*presentation.TrawlerSpecificCommandListPresentationRow,
	footnotes []string,
) *command.TrawlerCommandResponse {
	list := &presentation.TrawlerSpecificCommandListPresentation{
		ConciseTextShownWhenListIsEmpty: emptyText,
		FootnotesInDisplayOrder:         footnotes,
	}
	if len(rows) > 0 {
		list.SectionsInDisplayOrder = []*presentation.TrawlerSpecificCommandListSection{{
			ColumnDisplayNamesInOrder: columns,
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

func locationDetailPresentation(
	title string,
	fields []*presentation.TrawlerSpecificCommandDetailPresentationField,
	bodyText string,
	nextCommands []*presentation.DeclarativeTrawlCommand,
) *presentation.TrawlerSpecificCommandDetailPresentation {
	detail := &presentation.TrawlerSpecificCommandDetailPresentation{
		DetailDisplayName:          title,
		DetailDisplayNameAnchor:    trawlkit.NewRecordAnchorIdentifier(locationDetailAnchorIdentifier),
		FieldsInDisplayOrder:       fields,
		NextCommandsInDisplayOrder: nextCommands,
	}
	if strings.TrimSpace(bodyText) != "" {
		detail.Body = &presentation.TrawlerSpecificCommandDetailPresentation_BodyText{BodyText: bodyText}
	}
	return detail
}

func wrapLocationDetailCommandResponse(detail *presentation.TrawlerSpecificCommandDetailPresentation) *command.TrawlerCommandResponse {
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

func buildLocationDaysPresentation(days []locationDailyRollup) *command.TrawlerCommandResponse {
	rows := make([]*presentation.TrawlerSpecificCommandListPresentationRow, 0, len(days))
	for _, day := range days {
		distanceText := ""
		if day.distanceMeters > 0 {
			distanceText = formatLocationDistance(day.distanceMeters)
		}
		placeText := day.primaryPlaceHeadline()
		if placeText == "" && day.hasBounds {
			placeText = formatLocationBounds(
				day.minLatitudeDegrees,
				day.maxLatitudeDegrees,
				day.minLongitudeDegrees,
				day.maxLongitudeDegrees,
			)
		}
		rows = append(rows, &presentation.TrawlerSpecificCommandListPresentationRow{
			ColumnValuesInDisplayOrder: []*presentation.TrawlerSpecificCommandPresentationValue{
				locationCalendarDateValue(day.calendarDate),
				locationCountValue(day.pointCount),
				locationTextValue(distanceText),
				locationTextValue(formatCaptureModesList(day.captureModes)),
				locationTextValue(placeText),
				locationRefValue(locationDayReference(day.calendarDate)),
			},
		})
	}
	return locationListResponse(
		"No location history is archived yet.",
		[]string{"day", "points", "distance", "modes", "places", "link"},
		rows,
		[]string{"Run trawl location track --after YYYY-MM-DD --before YYYY-MM-DD to export a walking track."},
	)
}

func locationVisitTimes(visit storedLocationVisit) (arrival, departure *presentation.TrawlerSpecificCommandPresentationValue) {
	arrival, departure = locationTextValue("Unknown"), locationTextValue("Unknown")
	if !visit.departureOnly() {
		arrival = locationExactTimeValue(visit.arrivalUnix)
	}
	if visit.departureUnix > 0 {
		departure = locationExactTimeValue(visit.departureUnix)
	}
	return arrival, departure
}

func buildLocationVisitsPresentation(visits []storedLocationVisit) *command.TrawlerCommandResponse {
	rows := make([]*presentation.TrawlerSpecificCommandListPresentationRow, 0, len(visits))
	for _, visit := range visits {
		arrival, departure := locationVisitTimes(visit)
		duration := "Unknown"
		if visit.hasCompletedDeparture() {
			duration = locationVisitDurationText(visit)
		}
		rows = append(rows, &presentation.TrawlerSpecificCommandListPresentationRow{
			ColumnValuesInDisplayOrder: []*presentation.TrawlerSpecificCommandPresentationValue{
				arrival, departure,
				locationTextValue(duration),
				locationTextValue(locationVisitTitle(visit)),
				locationTextValue(locationVisitRegionText(visit)),
				locationTextValue(visit.sourceName),
				locationRefValue(visit.canonicalReference()),
			},
		})
	}
	return locationListResponse(
		"No location visits are archived yet.",
		[]string{"arrived", "departed", "duration", "place", "region", "source", "link"},
		rows,
		nil,
	)
}

func buildLocationImportReportPresentation(importKindLabel, sourcePath string, stats locationImportStatistics) *command.TrawlerCommandResponse {
	fields := []*presentation.TrawlerSpecificCommandDetailPresentationField{
		{FieldDisplayName: "Source", FieldValue: locationTextValue(sourcePath)},
		{FieldDisplayName: "Files processed", FieldValue: locationCountValue(stats.filesProcessed)},
		{FieldDisplayName: "Points added", FieldValue: locationCountValue(stats.pointsAdded)},
	}
	if stats.pointsSkipped > 0 {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Invalid rows skipped",
			FieldValue:       locationCountValue(stats.pointsSkipped),
		})
	}
	if stats.visitsAdded > 0 {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Visits added",
			FieldValue:       locationCountValue(stats.visitsAdded),
		})
	}
	if stats.visitsUpdated > 0 {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Visits updated",
			FieldValue:       locationCountValue(stats.visitsUpdated),
		})
	}
	return wrapLocationDetailCommandResponse(locationDetailPresentation(
		importKindLabel+" import completed",
		fields,
		"",
		[]*presentation.DeclarativeTrawlCommand{{
			CommandLabel: "Days",
			CommandArgumentsAfterTrawlInvocation: []*presentation.DeclarativeTrawlCommandArgument{
				{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: "location"}},
				{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: "days"}},
			},
		}},
	))
}

func buildLocationTrackExportPresentation(res locationTrackExportResult) *command.TrawlerCommandResponse {
	fields := []*presentation.TrawlerSpecificCommandDetailPresentationField{
		{FieldDisplayName: "Format", FieldValue: locationTextValue(strings.ToUpper(string(res.format)))},
		{FieldDisplayName: "Exported points", FieldValue: locationCountValue(uint64(res.stats.exportedPointCount))},
	}
	if res.outputFilePath != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Output file",
			FieldValue:       locationTextValue(res.outputFilePath),
		})
	}
	if res.stats.rawPointCount != res.stats.exportedPointCount {
		filterText := fmt.Sprintf("%d raw (%d accuracy-filtered, %d duplicate-second collapsed)",
			res.stats.rawPointCount,
			res.stats.filteredOutAccuracyCount,
			res.stats.collapsedDuplicateTimestampCount,
		)
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Filtering",
			FieldValue:       locationTextValue(filterText),
		})
	}
	if res.maxAccuracy > 0 {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Max accuracy",
			FieldValue:       locationTextValue(strconv.FormatFloat(res.maxAccuracy, 'f', 0, 64) + " m"),
		})
	}
	if !res.stats.firstPointTimeUTC.IsZero() {
		fields = append(fields,
			&presentation.TrawlerSpecificCommandDetailPresentationField{
				FieldDisplayName: "Start",
				FieldValue:       locationExactTimeValue(res.stats.firstPointTimeUTC.Unix()),
			},
			&presentation.TrawlerSpecificCommandDetailPresentationField{
				FieldDisplayName: "End",
				FieldValue:       locationExactTimeValue(res.stats.lastPointTimeUTC.Unix()),
			},
			&presentation.TrawlerSpecificCommandDetailPresentationField{
				FieldDisplayName: "Duration",
				FieldValue:       locationTextValue(formatLocationDuration(res.stats.duration)),
			},
		)
	}
	if res.stats.exportedPointCount >= 2 {
		fields = append(fields,
			&presentation.TrawlerSpecificCommandDetailPresentationField{
				FieldDisplayName: "Distance",
				FieldValue:       locationTextValue(formatLocationDistance(res.stats.totalDistanceMeters)),
			},
			&presentation.TrawlerSpecificCommandDetailPresentationField{
				FieldDisplayName: "Median interval",
				FieldValue:       locationTextValue(strconv.FormatFloat(res.stats.medianIntervalSeconds, 'f', 1, 64) + " s"),
			},
			&presentation.TrawlerSpecificCommandDetailPresentationField{
				FieldDisplayName: "Median step",
				FieldValue:       locationTextValue(strconv.FormatFloat(res.stats.medianStepDistanceMeters, 'f', 1, 64) + " m"),
			},
		)
	}
	if modes := formatCaptureModesList(res.stats.captureModes); modes != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Capture modes",
			FieldValue:       locationTextValue(modes),
		})
	}
	if res.stats.hasBounds {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Bounds",
			FieldValue: locationTextValue(formatLocationBounds(
				res.stats.minLatitudeDegrees,
				res.stats.maxLatitudeDegrees,
				res.stats.minLongitudeDegrees,
				res.stats.maxLongitudeDegrees,
			)),
		})
	}

	title := "Location track"
	if res.outputFilePath != "" {
		title = "Location track written"
	} else if res.stats.exportedPointCount == 0 {
		title = "No location points matched this window"
	}

	bodyText := ""
	if res.outputFilePath == "" && res.stats.exportedPointCount > 0 {
		bodyText = res.renderedPayload
	}
	return wrapLocationDetailCommandResponse(locationDetailPresentation(title, fields, bodyText, nil))
}

func buildOpenedLocationDayPresentation(day locationDailyRollup) *open.TrawlerSpecificOpenedRecordPresentation {
	fields := []*presentation.TrawlerSpecificCommandDetailPresentationField{
		{FieldDisplayName: "Day", FieldValue: locationCalendarDateValue(day.calendarDate)},
		{FieldDisplayName: "Points", FieldValue: locationCountValue(day.pointCount)},
	}
	if day.filteredPointCount > 0 && day.filteredPointCount != day.pointCount {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Filtered track points",
			FieldValue:       locationCountValue(day.filteredPointCount),
		})
	}
	if day.distanceMeters > 0 {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Distance",
			FieldValue:       locationTextValue(formatLocationDistance(day.distanceMeters)),
		})
	}
	if day.firstPointUnix > 0 {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "First point",
			FieldValue:       locationExactTimeValue(day.firstPointUnix),
		})
	}
	if day.lastPointUnix > 0 && day.lastPointUnix != day.firstPointUnix {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Last point",
			FieldValue:       locationExactTimeValue(day.lastPointUnix),
		})
	}
	if modes := formatCaptureModesList(day.captureModes); modes != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Capture modes",
			FieldValue:       locationTextValue(modes),
		})
	}
	if len(day.sources) > 0 {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Sources",
			FieldValue:       locationTextValue(strings.Join(day.sources, ", ")),
		})
	}
	if len(day.localities) > 0 {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Localities",
			FieldValue:       locationTextValue(strings.Join(day.localities, ", ")),
		})
	}
	if len(day.countries) > 0 {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Countries",
			FieldValue:       locationTextValue(strings.Join(day.countries, ", ")),
		})
	}
	if day.hasBounds {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Bounds",
			FieldValue: locationTextValue(formatLocationBounds(
				day.minLatitudeDegrees,
				day.maxLatitudeDegrees,
				day.minLongitudeDegrees,
				day.maxLongitudeDegrees,
			)),
		})
	}

	var bodyLines []string
	if len(day.visits) > 0 {
		bodyLines = append(bodyLines, "Visits:")
		for _, visit := range day.visits {
			arrTime := time.Unix(visit.arrivalUnix, 0).In(time.Local).Format("15:04")
			window := arrTime + " (departure unknown)"
			if visit.departureOnly() {
				window = "Departed " + arrTime + " (arrival unknown)"
			} else if visit.hasCompletedDeparture() {
				depTime := time.Unix(visit.departureUnix, 0).In(time.Local).Format("15:04")
				dur := formatLocationDuration(time.Duration(visit.departureUnix-visit.arrivalUnix) * time.Second)
				window = arrTime + "–" + depTime + " (" + dur + ")"
			}
			line := fmt.Sprintf("  %s  %s", window, locationVisitTitle(visit))
			if region := locationVisitRegionText(visit); region != "" {
				line += " · " + region
			}
			bodyLines = append(bodyLines, line)
		}
	}
	if len(day.places) > 0 {
		bodyLines = append(bodyLines, "Observed places: "+strings.Join(day.places, ", "))
	}

	nextCommands := []*presentation.DeclarativeTrawlCommand{{
		CommandLabel: "Export track",
		CommandArgumentsAfterTrawlInvocation: []*presentation.DeclarativeTrawlCommandArgument{
			{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: "location"}},
			{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: "track"}},
			{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: "--after"}},
			{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: day.calendarDate}},
			{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: "--before"}},
			{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: day.calendarDate}},
		},
	}}

	return &open.TrawlerSpecificOpenedRecordPresentation{
		DetailPresentation: locationDetailPresentation(
			locationDayTitle(day),
			fields,
			strings.Join(bodyLines, "\n"),
			nextCommands,
		),
	}
}

func buildOpenedLocationVisitPresentation(visit storedLocationVisit) *open.TrawlerSpecificOpenedRecordPresentation {
	arrival, departure := locationVisitTimes(visit)
	fields := []*presentation.TrawlerSpecificCommandDetailPresentationField{
		{FieldDisplayName: "Arrived", FieldValue: arrival},
		{FieldDisplayName: "Departed", FieldValue: departure},
	}
	if visit.hasCompletedDeparture() {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Duration",
			FieldValue:       locationTextValue(locationVisitDurationText(visit)),
		})
	}
	if visit.placeName != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Place",
			FieldValue:       locationTextValue(visit.placeName),
		})
	}
	if visit.locality != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Locality",
			FieldValue:       locationTextValue(visit.locality),
		})
	}
	if visit.country != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Country",
			FieldValue:       locationTextValue(visit.country),
		})
	}
	fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
		FieldDisplayName: "Coordinates",
		FieldValue:       locationTextValue(formatLocationCoordinates(visit.latitudeDegrees, visit.longitudeDegrees)),
	})
	if visit.horizontalAccuracyMeters > 0 {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Accuracy",
			FieldValue:       locationTextValue(strconv.FormatFloat(visit.horizontalAccuracyMeters, 'f', 0, 64) + " m"),
		})
	}
	if visit.sourceName != "" {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Source",
			FieldValue:       locationTextValue(visit.sourceName),
		})
	}
	if visit.deviceName != "" && visit.deviceName != visit.sourceName {
		fields = append(fields, &presentation.TrawlerSpecificCommandDetailPresentationField{
			FieldDisplayName: "Device",
			FieldValue:       locationTextValue(visit.deviceName),
		})
	}

	nextCommands := []*presentation.DeclarativeTrawlCommand{{
		CommandLabel: "Day summary",
		CommandArgumentsAfterTrawlInvocation: []*presentation.DeclarativeTrawlCommandArgument{
			{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: "open"}},
			{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_CanonicalRecordReferenceArgument{
				CanonicalRecordReferenceArgument: trawlkit.NewCanonicalArchiveRecordReference(locationDayReference(visit.calendarDate)),
			}},
		},
	}}

	return &open.TrawlerSpecificOpenedRecordPresentation{
		DetailPresentation: locationDetailPresentation(
			locationVisitTitle(visit),
			fields,
			"",
			nextCommands,
		),
	}
}

func formatComparisonMetricRow(metricName, passiveValue, dawarichValue string) *presentation.TrawlerSpecificCommandListPresentationRow {
	return &presentation.TrawlerSpecificCommandListPresentationRow{
		ColumnValuesInDisplayOrder: []*presentation.TrawlerSpecificCommandPresentationValue{
			locationTextValue(metricName),
			locationTextValue(passiveValue),
			locationTextValue(dawarichValue),
		},
	}
}

func formatComparisonPointsText(metrics locationSourceComparisonMetrics) string {
	return fmt.Sprintf("%d / %d", metrics.rawPointCount, metrics.accuracyFilteredPointCount)
}

func formatComparisonActiveSpanText(metrics locationSourceComparisonMetrics) string {
	if metrics.accuracyFilteredPointCount == 0 {
		return "n/a"
	}
	return formatLocationDuration(metrics.activeSpan)
}

func formatComparisonActiveHoursText(metrics locationSourceComparisonMetrics) string {
	if metrics.accuracyFilteredPointCount == 0 {
		return "0"
	}
	return fmt.Sprintf("%d h", metrics.activeHourCount)
}

func formatComparisonDistanceKmText(metrics locationSourceComparisonMetrics) string {
	if metrics.accuracyFilteredPointCount == 0 {
		return "n/a"
	}
	return strconv.FormatFloat(metrics.totalDistanceMeters/1000.0, 'f', 2, 64) + " km"
}

func formatComparisonSecondsMetric(metrics locationSourceComparisonMetrics, seconds float64) string {
	if metrics.deduplicatedPointCount < 2 {
		return "n/a"
	}
	return strconv.FormatFloat(seconds, 'f', 1, 64) + " s"
}

func formatComparisonMetersMetric(metrics locationSourceComparisonMetrics, meters float64) string {
	if metrics.deduplicatedPointCount < 2 {
		return "n/a"
	}
	return strconv.FormatFloat(meters, 'f', 1, 64) + " m"
}

func formatComparisonAccuracyText(metrics locationSourceComparisonMetrics) string {
	if !metrics.hasMedianHorizontalAccuracy {
		return "n/a"
	}
	return strconv.FormatFloat(metrics.medianHorizontalAccuracyMeters, 'f', 1, 64) + " m"
}

func formatComparisonWakeupGapCountText(metrics locationSourceComparisonMetrics) string {
	if metrics.deduplicatedPointCount < 2 {
		return "n/a"
	}
	return strconv.Itoa(metrics.wakeupGapCount)
}

func formatComparisonLargestWakeupGapText(metrics locationSourceComparisonMetrics) string {
	if metrics.deduplicatedPointCount < 2 {
		return "n/a"
	}
	if metrics.wakeupGapCount == 0 {
		return "none"
	}
	return fmt.Sprintf("%.0f m in %.0f s",
		metrics.largestWakeupGap.displacementMeters,
		metrics.largestWakeupGap.durationSeconds,
	)
}

func formatComparisonBatteryDrainText(summary locationBatteryDrainSummary) string {
	if !summary.hasRate {
		return "n/a"
	}
	return fmt.Sprintf("%.2f %%/hr (%d seg, %.1f h)",
		summary.drainPercentPerHour,
		summary.dischargingSegmentCount,
		summary.totalDuration.Hours(),
	)
}

func buildLocationSourceComparisonPresentation(report locationSourceComparisonReport) *command.TrawlerCommandResponse {
	if report.passiveFullRawPointCount == 0 && report.dawarichFullRawPointCount == 0 {
		return locationListResponse(
			"No OpenTrawl Passive or Dawarich points matched this time window.",
			nil,
			nil,
			nil,
		)
	}

	windowRows := make([]*presentation.TrawlerSpecificCommandListPresentationRow, 0, 3)
	if report.hasOverlapWindow {
		windowRows = append(windowRows, &presentation.TrawlerSpecificCommandListPresentationRow{
			ColumnValuesInDisplayOrder: []*presentation.TrawlerSpecificCommandPresentationValue{
				locationTextValue("Overlap window"),
				locationExactTimeValue(report.overlapWindowStartUTC.Unix()),
				locationExactTimeValue(report.overlapWindowEndUTC.Unix()),
				locationTextValue(formatLocationDuration(report.overlapWindowEndUTC.Sub(report.overlapWindowStartUTC))),
			},
		})
	}
	if report.passiveFullRawPointCount > 0 {
		windowRows = append(windowRows, &presentation.TrawlerSpecificCommandListPresentationRow{
			ColumnValuesInDisplayOrder: []*presentation.TrawlerSpecificCommandPresentationValue{
				locationTextValue(locationCompareSourceLabelOpenTrawlPassive),
				locationExactTimeValue(report.passiveFullWindowStartUTC.Unix()),
				locationExactTimeValue(report.passiveFullWindowEndUTC.Unix()),
				locationTextValue(formatLocationDuration(report.passiveFullWindowEndUTC.Sub(report.passiveFullWindowStartUTC))),
			},
		})
	}
	if report.dawarichFullRawPointCount > 0 {
		windowRows = append(windowRows, &presentation.TrawlerSpecificCommandListPresentationRow{
			ColumnValuesInDisplayOrder: []*presentation.TrawlerSpecificCommandPresentationValue{
				locationTextValue(locationCompareSourceLabelDawarich),
				locationExactTimeValue(report.dawarichFullWindowStartUTC.Unix()),
				locationExactTimeValue(report.dawarichFullWindowEndUTC.Unix()),
				locationTextValue(formatLocationDuration(report.dawarichFullWindowEndUTC.Sub(report.dawarichFullWindowStartUTC))),
			},
		})
	}

	passive := report.passiveMetrics
	dawarich := report.dawarichMetrics
	metricRows := []*presentation.TrawlerSpecificCommandListPresentationRow{
		formatComparisonMetricRow("Points (raw / filtered)", formatComparisonPointsText(passive), formatComparisonPointsText(dawarich)),
		formatComparisonMetricRow("Active span", formatComparisonActiveSpanText(passive), formatComparisonActiveSpanText(dawarich)),
		formatComparisonMetricRow("Active hours (>=1 pt)", formatComparisonActiveHoursText(passive), formatComparisonActiveHoursText(dawarich)),
		formatComparisonMetricRow("Travelled distance", formatComparisonDistanceKmText(passive), formatComparisonDistanceKmText(dawarich)),
		formatComparisonMetricRow("Median interval", formatComparisonSecondsMetric(passive, passive.medianIntervalSeconds), formatComparisonSecondsMetric(dawarich, dawarich.medianIntervalSeconds)),
		formatComparisonMetricRow("p90 interval", formatComparisonSecondsMetric(passive, passive.p90IntervalSeconds), formatComparisonSecondsMetric(dawarich, dawarich.p90IntervalSeconds)),
		formatComparisonMetricRow("Median step distance", formatComparisonMetersMetric(passive, passive.medianStepDistanceMeters), formatComparisonMetersMetric(dawarich, dawarich.medianStepDistanceMeters)),
		formatComparisonMetricRow("p90 step distance", formatComparisonMetersMetric(passive, passive.p90StepDistanceMeters), formatComparisonMetersMetric(dawarich, dawarich.p90StepDistanceMeters)),
		formatComparisonMetricRow("Median accuracy", formatComparisonAccuracyText(passive), formatComparisonAccuracyText(dawarich)),
		formatComparisonMetricRow("Wakeup gaps (>60 s, >50 m)", formatComparisonWakeupGapCountText(passive), formatComparisonWakeupGapCountText(dawarich)),
		formatComparisonMetricRow("Largest wakeup gap", formatComparisonLargestWakeupGapText(passive), formatComparisonLargestWakeupGapText(dawarich)),
		formatComparisonMetricRow("Battery drain rate", formatComparisonBatteryDrainText(passive.batteryDrain), formatComparisonBatteryDrainText(dawarich.batteryDrain)),
	}

	accuracyNote := "accuracy filter disabled"
	if report.maxAccuracyMeters > 0 {
		accuracyNote = fmt.Sprintf("max accuracy %.0f m", report.maxAccuracyMeters)
	}

	var heading string
	var metricsSectionHeading string
	var footnotes []string
	switch {
	case report.hasOverlapWindow:
		heading = fmt.Sprintf("OpenTrawl Passive vs Dawarich (overlapping window, %s)", accuracyNote)
		metricsSectionHeading = "Metrics (overlapping window)"
		if report.passiveFullRawPointCount != passive.rawPointCount || report.dawarichFullRawPointCount != dawarich.rawPointCount {
			footnotes = append(footnotes, fmt.Sprintf(
				"Restricted both sources to their shared overlapping window (requested window held %d OpenTrawl Passive and %d Dawarich raw points).",
				report.passiveFullRawPointCount,
				report.dawarichFullRawPointCount,
			))
		}
	case report.passiveFullRawPointCount > 0 && report.dawarichFullRawPointCount > 0:
		heading = fmt.Sprintf("OpenTrawl Passive vs Dawarich (no overlapping window, %s)", accuracyNote)
		metricsSectionHeading = "Metrics (non-overlapping spans)"
		footnotes = append(footnotes, "OpenTrawl Passive and Dawarich do not overlap in this window; metrics reflect each source's own span.")
	default:
		heading = fmt.Sprintf("OpenTrawl Passive vs Dawarich (single source only, %s)", accuracyNote)
		metricsSectionHeading = "Metrics (requested window)"
		if report.passiveFullRawPointCount == 0 {
			footnotes = append(footnotes, "No OpenTrawl Passive points in this window yet; showing Dawarich baseline only.")
		} else {
			footnotes = append(footnotes, "No Dawarich points in this window; showing OpenTrawl Passive only.")
		}
	}

	if report.dawarichCSVFilePath != "" {
		footnotes = append(footnotes, "Dawarich points read directly from CSV without importing: "+report.dawarichCSVFilePath)
	} else {
		footnotes = append(footnotes, "Dawarich points read from location.db (capture_mode=dawarich).")
	}
	footnotes = append(footnotes, "Battery drain uses monotonic discharging intervals (dt >= 600 s, battery_next < battery_prev), excluding charging increases; reports n/a below 2 segments.")

	var nextCommands []*presentation.DeclarativeTrawlCommand
	if report.hasOverlapWindow {
		nextCommands = append(nextCommands, &presentation.DeclarativeTrawlCommand{
			CommandLabel: "Export overlapping track",
			CommandArgumentsAfterTrawlInvocation: []*presentation.DeclarativeTrawlCommandArgument{
				{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: "location"}},
				{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: "track"}},
				{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: "--after"}},
				{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: report.overlapWindowStartUTC.Format(time.RFC3339)}},
				{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: "--before"}},
				{ArgumentValue: &presentation.DeclarativeTrawlCommandArgument_TextArgument{TextArgument: report.overlapWindowEndUTC.Format(time.RFC3339)}},
			},
		})
	}

	list := &presentation.TrawlerSpecificCommandListPresentation{
		ListSummaryHeading: heading,
		SectionsInDisplayOrder: []*presentation.TrawlerSpecificCommandListSection{
			{
				SectionHeading:            "Time windows",
				ColumnDisplayNamesInOrder: []string{"scope", "start", "end", "span"},
				RowsInDisplayOrder:        windowRows,
			},
			{
				SectionHeading:            metricsSectionHeading,
				ColumnDisplayNamesInOrder: []string{"metric", locationCompareSourceLabelOpenTrawlPassive, locationCompareSourceLabelDawarich},
				RowsInDisplayOrder:        metricRows,
			},
		},
		FootnotesInDisplayOrder:    footnotes,
		NextCommandsInDisplayOrder: nextCommands,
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
