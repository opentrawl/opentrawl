package render

import (
	"io"
	"strings"

	identity "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/identity"
	search "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/search"
)

const (
	searchResultWhoMinimumWidth   = 12
	searchResultWhereMinimumWidth = 12
	searchResultWhatMinimumWidth  = 12
	// Every column of a row wraps to the same height, so a name is not cut
	// while the matched text beside it still has lines to fill.
	searchResultMaximumWrappedLines = 3
	// Each matched field in search results is bounded to a match-centred
	// snippet so a long OCR dump or email body does not swamp the result list.
	maximumSearchResultMatchingTextFieldRunes = 300
)

// SearchResults are the facts of one search: what was asked, what matched,
// and how many more there are.
type SearchResults struct {
	SearchQueryWords                        string
	PersonDisplayNameTheSearchInvolves      string
	SearchStartDateAsTyped                  string
	SearchEndDateAsTyped                    string
	SearchMatchesInDisplayOrder             []SearchResultPresentationForRootTrawlHumanOutput
	RecordsSimilarInMeaning                 []SearchResultPresentationForRootTrawlHumanOutput
	TotalSearchMatchCount                   int
	TrawlCommandArgumentsShowingMoreMatches []string
	EmptySearchNextCommands                 []NextCommand
}

type SearchResultPresentationForRootTrawlHumanOutput struct {
	SearchMatchPresentation   *search.SearchMatchPresentation
	GloballyRoutableTrawlLink *identity.GloballyRoutableTrawlLink
}

// WriteSearchResults writes a heading that restates the search, one row per
// match, then the records that are only similar in meaning, and the command
// that shows more matches.
func (output TrawlCommandOutput) WriteSearchResults(searchResults SearchResults) error {
	writer := output.standardOutput
	heading := searchResultsHeading(searchResults)
	if len(searchResults.SearchMatchesInDisplayOrder) == 0 {
		heading = searchResultsEmptySentence(searchResults)
	}
	if err := writeLines(writer, Wrap(heading, OutputWidth(writer))); err != nil {
		return err
	}
	for _, section := range []struct {
		heading string
		records []SearchResultPresentationForRootTrawlHumanOutput
	}{
		{records: searchResults.SearchMatchesInDisplayOrder},
		{heading: "Similar in meaning, but not a match:", records: searchResults.RecordsSimilarInMeaning},
	} {
		if len(section.records) == 0 {
			continue
		}
		if section.heading != "" {
			if err := writeLines(writer, []string{"", section.heading}); err != nil {
				return err
			}
		}
		if err := writeLine(writer, ""); err != nil {
			return err
		}
		if err := writeSearchResultRows(writer, section.records); err != nil {
			return err
		}
	}
	nextCommands := append([]NextCommand(nil), searchResults.EmptySearchNextCommands...)
	if shownRecords := append(
		append([]SearchResultPresentationForRootTrawlHumanOutput(nil), searchResults.SearchMatchesInDisplayOrder...),
		searchResults.RecordsSimilarInMeaning...,
	); len(shownRecords) > 0 {
		nextCommands = append(nextCommands, nextCommandOpeningRecord(globallyRoutableTrawlLinkText(shownRecords[0].GloballyRoutableTrawlLink)))
	}
	if len(searchResults.TrawlCommandArgumentsShowingMoreMatches) > 0 {
		nextCommands = append(nextCommands, NextCommandShowingMoreRows(searchResults.TrawlCommandArgumentsShowingMoreMatches))
	}
	return writeNextCommands(writer, nextCommands)
}

func writeSearchResultRows(writer io.Writer, records []SearchResultPresentationForRootTrawlHumanOutput) error {
	searchResultRows := make([]searchResultRow, 0, len(records))
	for _, presentation := range records {
		searchResultRows = append(searchResultRows, searchResultRowFromPresentation(presentation))
	}
	columnSpecifications := searchResultColumnSpecifications(searchResultRows)
	columns := make([]TableColumn, 0, len(columnSpecifications))
	tableRows := make([][]string, 0, len(searchResultRows))
	for _, columnSpecification := range columnSpecifications {
		columns = append(columns, columnSpecification.humanOutputColumn)
	}
	for _, searchResultRow := range searchResultRows {
		tableRows = append(tableRows, searchResultTableRow(searchResultRow, columnSpecifications))
	}
	primaryColumn := searchResultPrimaryHumanContentColumnIndex(columnSpecifications)
	return writeHumanRecordRowsWithPrimaryContentColumn(writer, columns, tableRows, primaryColumn)
}

func searchResultsEmptySentence(searchResults SearchResults) string {
	if description := searchDescription(searchResults); description != "" {
		return "Nothing matches " + description + "."
	}
	return "Nothing matches."
}

func searchResultsHeading(searchResults SearchResults) string {
	heading := "Search"
	if description := searchDescription(searchResults); description != "" {
		heading += " " + description
	}
	return heading + ": showing " + FormatInteger(int64(len(searchResults.SearchMatchesInDisplayOrder))) +
		" of " + FormatInteger(int64(searchResults.TotalSearchMatchCount)) + "."
}

// searchDescription restates the query words, person and date bounds.
func searchDescription(searchResults SearchResults) string {
	parts := make([]string, 0, 3)
	if queryWords := strings.TrimSpace(searchResults.SearchQueryWords); queryWords != "" {
		parts = append(parts, quotedForSentence(queryWords))
	}
	if personDisplayName := strings.TrimSpace(searchResults.PersonDisplayNameTheSearchInvolves); personDisplayName != "" {
		parts = append(parts, "involving "+personDisplayName)
	}
	description := strings.Join(parts, " ")
	dateParts := make([]string, 0, 2)
	if startDate := strings.TrimSpace(searchResults.SearchStartDateAsTyped); startDate != "" {
		dateParts = append(dateParts, "on or after "+startDate)
	}
	if endDate := strings.TrimSpace(searchResults.SearchEndDateAsTyped); endDate != "" {
		dateParts = append(dateParts, "on or before "+endDate)
	}
	if len(dateParts) == 0 {
		return description
	}
	if description == "" {
		return strings.Join(dateParts, " and ")
	}
	return description + ", " + strings.Join(dateParts, " and ")
}

type searchResultRow struct {
	when                       string
	globallyRoutableTrawlLink  string
	what                       string
	moneyAmountMustRemainWhole bool
	moneyAmountText            string
	who                        string
	where                      string
	match                      string
}

func searchResultRowFromPresentation(
	presentationForRootTrawlHumanOutput SearchResultPresentationForRootTrawlHumanOutput,
) searchResultRow {
	presentation := presentationForRootTrawlHumanOutput.SearchMatchPresentation
	if presentation == nil {
		return searchResultRow{}
	}
	row := searchResultRow{
		when:                      formatArchiveRecordAssociatedTime(presentation.GetMatchingRecordAssociatedTime(), localTimeWithUTCOffsetForListRow),
		globallyRoutableTrawlLink: globallyRoutableTrawlLinkText(presentationForRootTrawlHumanOutput.GloballyRoutableTrawlLink),
		what:                      strings.TrimSpace(presentation.GetMatchingRecordDisplayName()),
		who:                       formatSendersAndRecipients(presentation.GetPeopleRelatedToMatchingRecord()),
		where: searchResultPhysicalPlacesAndDigitalContainers(
			SearchMatchPhysicalPlaceNamesForHumanOutput(presentation),
			containerNamesThatAreNotPeople(
				presentation.GetDigitalContainerNamesNearestToBroadest(),
				presentation.GetPeopleRelatedToMatchingRecord(),
			),
		),
		match: searchResultMatchingText(
			presentation.GetSearchMatchTextFieldsInDisplayOrder(),
			presentation.GetMatchingRecordKindDisplayName(),
		),
	}
	// A direct message or a post names its conversation or title after the
	// person in the who column; show that name once.
	if strings.EqualFold(row.what, row.who) {
		row.what = ""
	}
	// A note's title is its own first line.
	if presentation.GetMatchingRecordKindDisplayName() == "Note" &&
		strings.HasPrefix(strings.NewReplacer("‹", "", "›", "").Replace(row.match), row.what) {
		row.what = ""
	}
	if amount := presentation.GetMatchingRecordMonetaryAmount(); amount != nil {
		row.moneyAmountText = FormatExactMonetaryAmount(amount)
		row.what = ""
		if row.match != "" {
			row.match = row.moneyAmountText + " · " + row.match
		} else {
			row.match = row.moneyAmountText
		}
		row.moneyAmountMustRemainWhole = true
	}
	for labelIndex := len(presentation.GetMatchingRecordStatusLabels()) - 1; labelIndex >= 0; labelIndex-- {
		if statusLabel := strings.TrimSpace(presentation.GetMatchingRecordStatusLabels()[labelIndex]); statusLabel != "" {
			if row.match != "" {
				row.match = statusLabel + " · " + row.match
			} else {
				row.match = statusLabel
			}
		}
	}
	return row
}

// PrepareSearchMatchMonetaryAmountForApp renders a typed monetary amount and
// status labels into a leading SearchMatchTextField for app clients.
func PrepareSearchMatchMonetaryAmountForApp(match *search.SearchMatchPresentation) {
	if match == nil || match.GetMatchingRecordMonetaryAmount() == nil {
		return
	}
	formatted := FormatExactMonetaryAmount(match.GetMatchingRecordMonetaryAmount())
	for _, statusLabel := range match.GetMatchingRecordStatusLabels() {
		if statusLabel = strings.TrimSpace(statusLabel); statusLabel != "" {
			formatted += " " + strings.ToLower(statusLabel)
		}
	}
	match.SearchMatchTextFieldsInDisplayOrder = append(
		[]*search.SearchMatchTextField{{
			SearchMatchTextFieldName: "Amount",
			SearchMatchTextFragmentsInDisplayOrder: []*search.SearchMatchTextFragment{{
				SearchMatchTextFragmentContent: formatted,
			}},
		}},
		match.GetSearchMatchTextFieldsInDisplayOrder()...,
	)
}

func SearchMatchPhysicalPlaceNamesForHumanOutput(presentation *search.SearchMatchPresentation) []string {
	if facts := presentation.GetAppleLibraryPhotoFacts(); facts != nil {
		names := appleStoredPlaceHierarchyNamesSmallToLarge(facts.GetAppleStoredPlace())
		if len(names) == 0 {
			return []string{photoPlaceForHumanOutput(facts.GetAppleStoredPlace(), facts.GetCameraLocation())}
		}
		if uncertainty := strings.TrimSpace(photoLocationUncertaintyForHumanOutput(facts.GetCameraLocation())); uncertainty != "" {
			names[0] = uncertainty + " · " + names[0]
		}
		return names
	}
	return nonEmptySearchResultNames(presentation.GetPhysicalPlaceNamesSpecificToBroadest())
}

func searchResultPhysicalPlacesAndDigitalContainers(
	physicalPlaceNames []string,
	digitalContainerNames []string,
) string {
	physicalPlaces := strings.Join(nonEmptySearchResultNames(physicalPlaceNames), " › ")
	digitalContainers := strings.Join(nonEmptySearchResultNames(digitalContainerNames), " › ")
	switch {
	case physicalPlaces != "" && digitalContainers != "":
		return physicalPlaces + " · " + digitalContainers
	case physicalPlaces != "":
		return physicalPlaces
	default:
		return digitalContainers
	}
}

func nonEmptySearchResultNames(names []string) []string {
	nonEmptyNames := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		alreadyIncluded := false
		for _, existing := range nonEmptyNames {
			if strings.EqualFold(existing, name) {
				alreadyIncluded = true
				break
			}
		}
		if !alreadyIncluded {
			nonEmptyNames = append(nonEmptyNames, name)
		}
	}
	return nonEmptyNames
}

// searchResultMatchingText writes each matching field's text with its
// matches marked. A field is labelled, as "Title: …" is, unless it is the
// record's own text, such as a message's or a note's.
func searchResultMatchingText(
	matchingTextFields []*search.SearchMatchTextField,
	matchingRecordKindDisplayName string,
) string {
	labelledMatchingTexts := make([]string, 0, len(matchingTextFields))
	for _, matchingTextField := range matchingTextFields {
		if matchingTextField == nil {
			continue
		}
		var displayedText strings.Builder
		for _, fragment := range matchingTextField.GetSearchMatchTextFragmentsInDisplayOrder() {
			if fragment == nil {
				continue
			}
			if fragment.GetSearchMatchTextFragmentMatchesSearchQuery() {
				displayedText.WriteString("‹" + fragment.GetSearchMatchTextFragmentContent() + "›")
				continue
			}
			displayedText.WriteString(fragment.GetSearchMatchTextFragmentContent())
		}
		matchingText := strings.Join(strings.Fields(displayedText.String()), " ")
		if matchingText == "" {
			continue
		}
		matchingText = boundedSearchResultMatchingTextField(matchingText, maximumSearchResultMatchingTextFieldRunes)
		fieldName := strings.TrimSpace(matchingTextField.GetSearchMatchTextFieldName())
		if fieldName != "" && !strings.EqualFold(fieldName, strings.TrimSpace(matchingRecordKindDisplayName)) {
			matchingText = fieldName + ": " + matchingText
		}
		labelledMatchingTexts = append(labelledMatchingTexts, matchingText)
	}
	return strings.Join(labelledMatchingTexts, "; ")
}

func boundedSearchResultMatchingTextField(text string, maximumRunes int) string {
	runes := []rune(text)
	if maximumRunes <= 0 || len(runes) <= maximumRunes {
		return text
	}
	matchStart := -1
	matchEnd := -1
	for index, r := range runes {
		if r == '‹' && matchStart < 0 {
			matchStart = index
		} else if r == '›' && matchStart >= 0 {
			matchEnd = index + 1
			break
		}
	}
	start := 0
	if matchStart >= 0 {
		if matchEnd < matchStart {
			matchEnd = min(len(runes), matchStart+1)
		}
		matchLength := matchEnd - matchStart
		if matchLength >= maximumRunes {
			start = matchStart
		} else {
			start = max(0, matchStart-(maximumRunes-matchLength)/2)
			if start+maximumRunes > len(runes) {
				start = len(runes) - maximumRunes
			}
		}
		if start > 0 && start < matchStart && runes[start-1] != ' ' {
			for index := start; index < matchStart; index++ {
				if runes[index] == ' ' {
					start = index + 1
					break
				}
			}
		}
	}
	end := min(len(runes), start+maximumRunes)
	if end < len(runes) && runes[end] != ' ' {
		minimumEnd := start
		if matchEnd > minimumEnd && matchEnd <= end {
			minimumEnd = matchEnd
		}
		for index := end; index > minimumEnd; index-- {
			if runes[index-1] == ' ' {
				end = index - 1
				break
			}
		}
	}
	snippet := strings.TrimSpace(string(runes[start:end]))
	if start > 0 && !strings.HasPrefix(snippet, "…") {
		snippet = "…" + snippet
	}
	if end < len(runes) && !strings.HasSuffix(snippet, "…") {
		snippet += "…"
	}
	return snippet
}

type searchResultColumnSpecification struct {
	humanOutputColumn       TableColumn
	textFromSearchResultRow func(searchResultRow) string
}

// searchResultColumnSpecifications keeps every column that holds data for
// some row. There is no app column: the link names the app.
func searchResultColumnSpecifications(searchResultRows []searchResultRow) []searchResultColumnSpecification {
	columnSpecifications := []searchResultColumnSpecification{
		{
			humanOutputColumn:       archiveEventTimeColumn(columnHeaderWhen),
			textFromSearchResultRow: func(searchResultRow searchResultRow) string { return searchResultRow.when },
		},
		{
			humanOutputColumn: TableColumn{
				Header:              columnHeaderMatch,
				Wrap:                true,
				MaximumWrappedLines: searchResultMaximumWrappedLines,
			},
			textFromSearchResultRow: searchResultPrimaryMatchedContent,
		},
		{
			humanOutputColumn: TableColumn{
				Header:              columnHeaderWho,
				MinimumWidth:        searchResultWhoMinimumWidth,
				Wrap:                true,
				MaximumWrappedLines: searchResultMaximumWrappedLines,
			},
			textFromSearchResultRow: func(searchResultRow searchResultRow) string { return searchResultRow.who },
		},
		{
			humanOutputColumn: TableColumn{
				Header:              columnHeaderWhere,
				MinimumWidth:        searchResultWhereMinimumWidth,
				Wrap:                true,
				MaximumWrappedLines: searchResultMaximumWrappedLines,
			},
			textFromSearchResultRow: func(searchResultRow searchResultRow) string { return searchResultRow.where },
		},
		{
			humanOutputColumn: TableColumn{
				Header:              columnHeaderWhat,
				MinimumWidth:        searchResultWhatMinimumWidth,
				Wrap:                true,
				MaximumWrappedLines: searchResultMaximumWrappedLines,
			},
			textFromSearchResultRow: searchResultWhatNotDuplicatedInPrimaryMatchedContent,
		},
		{
			humanOutputColumn:       TableColumn{Header: columnHeaderLink, NeverTruncateCellValues: true},
			textFromSearchResultRow: func(searchResultRow searchResultRow) string { return searchResultRow.globallyRoutableTrawlLink },
		},
	}
	for _, row := range searchResultRows {
		if row.moneyAmountMustRemainWhole {
			for i := range columnSpecifications {
				if columnSpecifications[i].humanOutputColumn.Header == columnHeaderMatch {
					columnSpecifications[i].humanOutputColumn.RequiredMinimumWidth = max(columnSpecifications[i].humanOutputColumn.RequiredMinimumWidth, DisplayWidth(row.moneyAmountText))
				}
			}
		}
	}
	keptColumnSpecifications := make([]searchResultColumnSpecification, 0, len(columnSpecifications))
	for _, columnSpecification := range columnSpecifications {
		if columnSpecification.humanOutputColumn.Header == columnHeaderMatch ||
			searchResultRowsContain(searchResultRows, columnSpecification.textFromSearchResultRow) {
			keptColumnSpecifications = append(keptColumnSpecifications, columnSpecification)
		}
	}
	return keptColumnSpecifications
}

func searchResultPrimaryHumanContentColumnIndex(
	columnSpecifications []searchResultColumnSpecification,
) int {
	for columnIndex, columnSpecification := range columnSpecifications {
		if columnSpecification.humanOutputColumn.Header == columnHeaderMatch {
			return columnIndex
		}
	}
	return -1
}

func searchResultTableRow(
	searchResultRow searchResultRow,
	columnSpecifications []searchResultColumnSpecification,
) []string {
	tableRow := make([]string, 0, len(columnSpecifications))
	for _, columnSpecification := range columnSpecifications {
		tableRow = append(tableRow, columnSpecification.textFromSearchResultRow(searchResultRow))
	}
	return tableRow
}

func searchResultPrimaryMatchedContent(searchResultRow searchResultRow) string {
	if matchedContent := strings.TrimSpace(searchResultRow.match); matchedContent != "" {
		return matchedContent
	}
	return strings.TrimSpace(searchResultRow.what)
}

// searchResultWhatNotDuplicatedInPrimaryMatchedContent drops the record's
// name when the matched text is that name, as a matching email subject is. A
// text that only holds the same words, as an email body may, does not name the
// record.
func searchResultWhatNotDuplicatedInPrimaryMatchedContent(searchResultRow searchResultRow) string {
	what := strings.TrimSpace(searchResultRow.what)
	if searchResultRow.moneyAmountMustRemainWhole {
		return what
	}
	matchedTextWithoutHighlights := strings.NewReplacer("‹", "", "›", "").Replace(searchResultPrimaryMatchedContent(searchResultRow))
	lowerWhat := strings.ToLower(what)
	lowerMatched := strings.ToLower(matchedTextWithoutHighlights)
	matchedParts := " · " + lowerMatched + "; "
	if what == "" ||
		strings.Contains(matchedParts, " · "+lowerWhat+"; ") ||
		strings.Contains(matchedParts, ": "+lowerWhat+"; ") {
		return ""
	}
	if summaryExcerpt, isSummaryMatch := strings.CutPrefix(lowerMatched, "summary: "); isSummaryMatch {
		firstField, _, _ := strings.Cut(summaryExcerpt, "; ")
		trimmedExcerpt := strings.Trim(firstField, "… ")
		if trimmedExcerpt != "" && strings.Contains(lowerWhat, trimmedExcerpt) {
			return ""
		}
	}
	return what
}

func searchResultRowsContain(
	searchResultRows []searchResultRow,
	textFromSearchResultRow func(searchResultRow) string,
) bool {
	for _, searchResultRow := range searchResultRows {
		if strings.TrimSpace(textFromSearchResultRow(searchResultRow)) != "" {
			return true
		}
	}
	return false
}
