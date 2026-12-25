package unifiedindex

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	searchcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/search"
	"github.com/opentrawl/opentrawl/trawlkit/store"
)

const (
	maximumSearchMatchExcerptRuneCount    = 220
	matchingTextRecordCountReadInOneQuery = 400
)

// matchingTextOfIndexedRecord is the text that shows why one record matched.
type matchingTextOfIndexedRecord struct {
	bodyExcerpt              string
	textFieldsInDisplayOrder []*searchcontract.SearchMatchTextField
}

// loadMatchingTextOfIndexedRecords reads the text of the records a search
// shows, with the words that matched marked. SQLite marks them, because only
// its tokenizer knows that a search for "running" matched "run".
func loadMatchingTextOfIndexedRecords(
	ctx context.Context,
	db *sql.DB,
	records []indexedRecordCandidate,
	queryText string,
) (map[int64]matchingTextOfIndexedRecord, error) {
	matchingTextByDocID := make(map[int64]matchingTextOfIndexedRecord, len(records))
	for start := 0; start < len(records); start += matchingTextRecordCountReadInOneQuery {
		batch := records[start:min(start+matchingTextRecordCountReadInOneQuery, len(records))]
		if err := loadMatchingTextOfIndexedRecordBatch(ctx, db, batch, queryText, matchingTextByDocID); err != nil {
			return nil, err
		}
	}
	return matchingTextByDocID, nil
}

func loadMatchingTextOfIndexedRecordBatch(
	ctx context.Context,
	db *sql.DB,
	records []indexedRecordCandidate,
	queryText string,
	matchingTextByDocID map[int64]matchingTextOfIndexedRecord,
) error {
	docIDPlaceholders := strings.TrimSuffix(strings.Repeat("?,", len(records)), ",")
	ftsExpression := store.FTS5QueryFromSearchWords(queryText)
	args := make([]any, 0, len(records)+1)
	var textSQL string
	if ftsExpression == "" {
		textSQL = `
			SELECT doc_id, body_text, '', '', '', '', ''
			FROM indexed_archive_records
			WHERE doc_id IN (` + docIDPlaceholders + `)`
	} else {
		textSQL = `
			SELECT r.doc_id, r.body_text, ` + markedIndexedRecordColumnsSQL() + `
			FROM indexed_archive_records_fts
			CROSS JOIN indexed_archive_records r ON r.doc_id = indexed_archive_records_fts.rowid
			WHERE indexed_archive_records_fts MATCH ?
			  AND indexed_archive_records_fts.rowid IN (` + docIDPlaceholders + `)`
		args = append(args, ftsExpression)
	}
	recordByDocID := make(map[int64]indexedRecordCandidate, len(records))
	for _, record := range records {
		args = append(args, record.docID)
		recordByDocID[record.docID] = record
	}
	rows, err := db.QueryContext(ctx, textSQL, args...)
	if err != nil {
		return fmt.Errorf("read matching text of search results: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			docID                                                               int64
			body, markedTitle, markedPeople, markedBody, markedMeta, markedTags string
		)
		if err := rows.Scan(&docID, &body, &markedTitle, &markedPeople, &markedBody, &markedMeta, &markedTags); err != nil {
			return fmt.Errorf("scan matching text of search result: %w", err)
		}
		body = store.WithoutAppendedEastAsianCharacterPairs(body)
		if store.ContainsEastAsianScript(queryText) {
			// SQLite matched pairs of characters appended after the text, so
			// it cannot mark the text itself.
			markedBody = markEastAsianSearchWords(body, queryText)
			markedTitle = markEastAsianSearchWords(recordByDocID[docID].title, queryText)
		} else {
			markedBody = store.WithoutAppendedEastAsianCharacterPairs(markedBody)
			markedTitle = store.WithoutAppendedEastAsianCharacterPairs(markedTitle)
		}
		record := recordByDocID[docID]
		if record.title == record.peopleText && strings.TrimSpace(body) != "" {
			// The person column already shows a payment's counterparty.
			markedTitle = ""
		}
		markedMeta = markedMetadataWithoutRepeats(markedMeta, record.displayContext)
		matchingTextByDocID[docID] = matchingTextOfRecord(body, markedTitle, markedPeople, markedBody, markedMeta, markedTags)
	}
	return rows.Err()
}

// markedIndexedRecordColumnsSQL lists a marked excerpt of every column of
// indexed_archive_records_fts, in the order the table declares them.
func markedIndexedRecordColumnsSQL() string {
	const indexedColumnCount = 5
	expressions := make([]string, 0, indexedColumnCount)
	for columnIndex := range indexedColumnCount {
		expressions = append(expressions, store.FTS5MarkedSearchResultSnippetSQLExpression("indexed_archive_records_fts", columnIndex))
	}
	return strings.Join(expressions, ", ")
}

// matchingTextOfRecord shows the record's own text where it holds a match,
// then its title. A match that neither shows, such as an address or a
// calendar's location, is named after the start of the text. A matching person
// already shows as the person of the record.
func matchingTextOfRecord(
	body, markedTitle, markedPeople, markedBody, markedMetadata, markedLabels string,
) matchingTextOfIndexedRecord {
	matchingText := matchingTextOfIndexedRecord{bodyExcerpt: startOfTextExcerpt(body)}
	for _, markedText := range []string{markedBody, markedTitle} {
		if textField := searchMatchTextFieldFromMarkedText("", markedText); textField != nil {
			matchingText.textFieldsInDisplayOrder = append(matchingText.textFieldsInDisplayOrder, textField)
			return matchingText
		}
	}
	if matchingText.bodyExcerpt != "" {
		matchingText.textFieldsInDisplayOrder = append(matchingText.textFieldsInDisplayOrder, &searchcontract.SearchMatchTextField{
			SearchMatchTextFragmentsInDisplayOrder: []*searchcontract.SearchMatchTextFragment{{
				SearchMatchTextFragmentContent: matchingText.bodyExcerpt,
			}},
		})
	}
	if store.ParseFTS5MarkedText(markedPeople) != nil {
		return matchingText
	}
	for _, markedText := range []string{markedMetadata, markedLabels} {
		if textField := searchMatchTextFieldFromMarkedText("Details", markedText); textField != nil {
			matchingText.textFieldsInDisplayOrder = append(matchingText.textFieldsInDisplayOrder, textField)
			return matchingText
		}
	}
	return matchingText
}

// markedMetadataWithoutRepeats leaves out what the row already shows: the
// place or conversation that metadata starts with, and any address again.
func markedMetadataWithoutRepeats(markedMetadata string, displayContext string) string {
	var metadataMarkedWordByWord strings.Builder
	for _, textRun := range store.ParseFTS5MarkedText(markedMetadata) {
		if !textRun.Matched {
			metadataMarkedWordByWord.WriteString(textRun.Text)
			continue
		}
		for wordIndex, word := range strings.Fields(textRun.Text) {
			if wordIndex > 0 {
				metadataMarkedWordByWord.WriteString(" ")
			}
			metadataMarkedWordByWord.WriteString(store.FTS5MarkedMatch(word))
		}
	}
	contextWords := strings.Fields(displayContext)
	seenAddresses := make(map[string]struct{})
	var keptWords []string
	for wordIndex, markedWord := range strings.Fields(metadataMarkedWordByWord.String()) {
		word := strings.ToLower(store.FTS5TextWithoutMarks(markedWord))
		_, addressWasSeen := seenAddresses[word]
		if strings.Contains(word, "@") {
			seenAddresses[word] = struct{}{}
		}
		if wordIndex < len(contextWords) && word == strings.ToLower(contextWords[wordIndex]) && len(keptWords) == 0 {
			continue
		}
		if !addressWasSeen {
			keptWords = append(keptWords, markedWord)
		}
	}
	return strings.Join(keptWords, " ")
}

func searchMatchTextFieldFromMarkedText(fieldName string, markedText string) *searchcontract.SearchMatchTextField {
	textRuns := store.ParseFTS5MarkedText(markedText)
	if len(textRuns) == 0 {
		return nil
	}
	textField := &searchcontract.SearchMatchTextField{SearchMatchTextFieldName: fieldName}
	for _, textRun := range textRuns {
		textField.SearchMatchTextFragmentsInDisplayOrder = append(
			textField.SearchMatchTextFragmentsInDisplayOrder,
			&searchcontract.SearchMatchTextFragment{
				SearchMatchTextFragmentContent:            textRun.Text,
				SearchMatchTextFragmentMatchesSearchQuery: textRun.Matched,
			},
		)
	}
	return textField
}

func startOfTextExcerpt(text string) string {
	text = strings.TrimSpace(text)
	excerpt := TruncateRunes(text, maximumSearchMatchExcerptRuneCount)
	if len(excerpt) < len(text) {
		return excerpt + "…"
	}
	return excerpt
}

// markEastAsianSearchWords cuts an excerpt of text around the first search
// word and marks every search word in it. It returns text without marks when
// no search word occurs in it.
func markEastAsianSearchWords(text string, queryText string) string {
	searchWords := store.SearchWordsAndPhrases(queryText)
	firstMatch := -1
	for _, searchWord := range searchWords {
		if position := strings.Index(text, searchWord); position >= 0 && (firstMatch < 0 || position < firstMatch) {
			firstMatch = position
		}
	}
	if firstMatch < 0 {
		return text
	}
	leadingRunes := []rune(text[:firstMatch])
	leadingText := string(leadingRunes)
	if maximumLeadingRuneCount := maximumSearchMatchExcerptRuneCount / 3; len(leadingRunes) > maximumLeadingRuneCount {
		leadingText = "…" + string(leadingRunes[len(leadingRunes)-maximumLeadingRuneCount:])
	}
	excerpt := leadingText + startOfTextExcerpt(text[firstMatch:])
	for _, searchWord := range searchWords {
		excerpt = strings.ReplaceAll(excerpt, searchWord, store.FTS5MarkedMatch(searchWord))
	}
	return excerpt
}
