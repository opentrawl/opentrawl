package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"unicode"
)

const (
	fts5MatchStart                                                                 = "\ue000"
	fts5MatchEnd                                                                   = "\ue001"
	maximumFTS5SnippetTokenCount                                                   = 64
	maximumPlainTextFTS5SnippetRuneCountForTwoLinesAtMaximumSupportedTerminalWidth = 1000
)

// FTS5TextRun is a section of text returned by SQLite's FTS5 snippet function.
type FTS5TextRun struct {
	Text    string
	Matched bool
}

// FTS5MarkedSearchResultSnippetSQLExpression returns the SQLite expression
// that extracts the largest supported marked FTS5 snippet for one column.
func FTS5MarkedSearchResultSnippetSQLExpression(fts5TableName string, fts5ColumnIndex int) string {
	return fmt.Sprintf(
		"snippet(%s, %d, char(57344), char(57345), '…', %d)",
		QuoteIdent(fts5TableName),
		fts5ColumnIndex,
		maximumFTS5SnippetTokenCount,
	)
}

// ParseFTS5MarkedText splits text marked with U+E000 and U+E001 by SQLite's
// FTS5 snippet function. It returns nil when the text contains no complete
// marked match.
func ParseFTS5MarkedText(value string) []FTS5TextRun {
	if !strings.Contains(value, fts5MatchStart) {
		return nil
	}
	var runs []FTS5TextRun
	for value != "" {
		startIndex := strings.Index(value, fts5MatchStart)
		if startIndex < 0 {
			runs = appendFTS5TextRun(runs, value, false)
			break
		}
		runs = appendFTS5TextRun(runs, value[:startIndex], false)
		value = value[startIndex+len(fts5MatchStart):]
		endIndex := strings.Index(value, fts5MatchEnd)
		if endIndex < 0 {
			return nil
		}
		runs = appendFTS5TextRun(runs, value[:endIndex], true)
		value = value[endIndex+len(fts5MatchEnd):]
	}
	return runs
}

// FTS5MarkedMatch marks a match as SQLite's FTS5 snippet function does.
func FTS5MarkedMatch(value string) string {
	return fts5MatchStart + value + fts5MatchEnd
}

// FTS5TextWithoutMarks removes the marks of SQLite's FTS5 snippet function.
func FTS5TextWithoutMarks(value string) string {
	return strings.NewReplacer(fts5MatchStart, "", fts5MatchEnd, "").Replace(value)
}

func appendFTS5TextRun(runs []FTS5TextRun, text string, matched bool) []FTS5TextRun {
	if text == "" {
		return runs
	}
	if len(runs) > 0 && runs[len(runs)-1].Matched == matched {
		runs[len(runs)-1].Text += text
		return runs
	}
	return append(runs, FTS5TextRun{Text: text, Matched: matched})
}

func FTS5Phrase(value string) string {
	return `"` + strings.ReplaceAll(strings.TrimSpace(value), `"`, `""`) + `"`
}

// FTS5Terms converts whitespace-delimited user input into quoted FTS5 terms.
// Operator may be empty (implicit AND), AND, or OR.
func FTS5Terms(value, operator string) (string, error) {
	operator = strings.ToUpper(strings.TrimSpace(operator))
	if operator != "" && operator != "AND" && operator != "OR" {
		return "", fmt.Errorf("unsupported FTS5 operator %q", operator)
	}
	terms := strings.Fields(value)
	if len(terms) == 0 {
		return FTS5Phrase(""), nil
	}
	quoted := make([]string, 0, len(terms))
	for _, term := range terms {
		quoted = append(quoted, FTS5Phrase(term))
	}
	separator := " "
	if operator != "" {
		separator = " " + operator + " "
	}
	return strings.Join(quoted, separator), nil
}

func FTS5TermsInTextAndMediaColumns(value string) (string, error) {
	searchTerms, err := FTS5Terms(value, "")
	if err != nil {
		return "", err
	}
	return "{text media} : (" + searchTerms + ")", nil
}

// FTS5TokenQuery converts arbitrary user input into quoted FTS5 tokens joined
// by implicit AND, discarding punctuation that could be parsed as operators.
// Dot-joined compounds such as domain names ("Booking.com") are emitted as an
// adjacent FTS5 phrase ("Booking com") so they do not match unrelated tokens.
// It returns an empty string when no searchable tokens remain.
func FTS5TokenQuery(value string) string {
	terms := make([]string, 0)
	var phraseSegments []string
	var segment strings.Builder
	flushSegment := func() {
		if segment.Len() == 0 {
			return
		}
		phraseSegments = append(phraseSegments, segment.String())
		segment.Reset()
	}
	flushPhrase := func() {
		flushSegment()
		if len(phraseSegments) == 0 {
			return
		}
		terms = append(terms, FTS5Phrase(strings.Join(phraseSegments, " ")))
		phraseSegments = phraseSegments[:0]
	}
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) || r == '_' {
			segment.WriteRune(r)
			continue
		}
		if r == '.' {
			flushSegment()
			continue
		}
		flushPhrase()
	}
	flushPhrase()
	return strings.Join(terms, " ")
}

// FTS5TokenQueryOrPhrase returns FTS5TokenQuery(value), falling back to a
// single quoted phrase when non-empty user input contains no word tokens.
func FTS5TokenQueryOrPhrase(value string) string {
	if q := FTS5TokenQuery(value); q != "" {
		return q
	}
	if strings.TrimSpace(value) == "" {
		return ""
	}
	return FTS5Phrase(value)
}

// IsEastAsianScriptRune reports whether r belongs to Han, Hiragana, Katakana,
// or Hangul scripts that do not separate words with spaces.
func IsEastAsianScriptRune(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

// IsFTS5WordRune reports whether r is kept inside a tokenized FTS5 word.
func IsFTS5WordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) || r == '_'
}

// AppendEastAsianCharacterPairsForFTS5 appends overlapping two-character
// bigrams for any Han, Kana, or Hangul runs after the original text so SQLite
// unicode61 matches East Asian substrings without altering the original text.
func AppendEastAsianCharacterPairsForFTS5(text string) string {
	var run []rune
	var bigrams []string
	flush := func() {
		if len(run) >= 2 {
			for i := 0; i < len(run)-1; i++ {
				bigrams = append(bigrams, string(run[i:i+2]))
			}
		}
		run = run[:0]
	}
	for _, r := range text {
		if IsEastAsianScriptRune(r) {
			run = append(run, r)
			continue
		}
		flush()
	}
	flush()
	if len(bigrams) == 0 {
		return text
	}
	return text + " " + strings.Join(bigrams, " ")
}

// WithoutAppendedEastAsianCharacterPairs returns the text that
// AppendEastAsianCharacterPairsForFTS5 was given.
func WithoutAppendedEastAsianCharacterPairs(text string) string {
	if !ContainsEastAsianScript(text) {
		return text
	}
	words := strings.Split(text, " ")
	firstPossiblePair := len(words)
	for firstPossiblePair > 0 && isEastAsianCharacterPair(words[firstPossiblePair-1]) {
		firstPossiblePair--
	}
	for pairIndex := max(firstPossiblePair, 1); pairIndex < len(words); pairIndex++ {
		original := strings.Join(words[:pairIndex], " ")
		if AppendEastAsianCharacterPairsForFTS5(original) == text {
			return original
		}
	}
	return text
}

func isEastAsianCharacterPair(word string) bool {
	characters := []rune(word)
	return len(characters) == 2 && IsEastAsianScriptRune(characters[0]) && IsEastAsianScriptRune(characters[1])
}

func ContainsEastAsianScript(text string) bool {
	return strings.ContainsFunc(text, IsEastAsianScriptRune)
}

// ReplaceEastAsianRunsWithCharacterPairsForFTS5 replaces each run of Han,
// Kana, or Hangul characters with space-separated overlapping two-character
// pieces so SQLite's word tokenizer indexes East Asian substrings.
func ReplaceEastAsianRunsWithCharacterPairsForFTS5(text string) string {
	var preparedText strings.Builder
	var eastAsianRun []rune
	finishEastAsianRun := func() {
		if len(eastAsianRun) == 0 {
			return
		}
		preparedText.WriteByte(' ')
		if len(eastAsianRun) == 1 {
			preparedText.WriteString(string(eastAsianRun))
		}
		for index := 0; index+1 < len(eastAsianRun); index++ {
			if index > 0 {
				preparedText.WriteByte(' ')
			}
			preparedText.WriteString(string(eastAsianRun[index : index+2]))
		}
		preparedText.WriteByte(' ')
		eastAsianRun = eastAsianRun[:0]
	}
	for _, character := range text {
		if IsEastAsianScriptRune(character) {
			eastAsianRun = append(eastAsianRun, character)
			continue
		}
		finishEastAsianRun()
		preparedText.WriteRune(character)
	}
	finishEastAsianRun()
	return strings.TrimSpace(preparedText.String())
}

// FTS5QueryFromWordTokens extracts word tokens from queryText, optionally
// transforms each token (for example East Asian character-pair expansion), and
// quotes every token for safe implicit-AND FTS5 matching.
func FTS5QueryFromWordTokens(queryText string, transformToken func(string) string) string {
	var tokens []string
	var token strings.Builder
	finishToken := func() {
		if token.Len() == 0 {
			return
		}
		word := token.String()
		token.Reset()
		if transformToken != nil {
			word = transformToken(word)
		}
		word = strings.TrimSpace(word)
		if word == "" {
			return
		}
		tokens = append(tokens, FTS5Phrase(word))
	}
	for _, character := range queryText {
		if IsFTS5WordRune(character) {
			token.WriteRune(character)
		} else {
			finishToken()
		}
	}
	finishToken()
	return strings.Join(tokens, " ")
}

// FTS5QueryFromSearchWords reads what a person typed as a search over text
// indexed by AppendEastAsianCharacterPairsForFTS5. Every word must match.
// Words in double quotes must match next to each other. OR in capitals accepts
// what stands on either side of it, and brackets group.
func FTS5QueryFromSearchWords(queryText string) string {
	reader := searchQueryGroupReader{remainingParts: splitSearchQuery(queryText)}
	return reader.readAsFTS5Expression(false)
}

// SearchMixesOrWithUngroupedWords is true for a search such as
// invoice hotel OR flight, which can mean invoice (hotel OR flight) or
// (invoice hotel) OR flight.
func SearchMixesOrWithUngroupedWords(queryText string) bool {
	reader := searchQueryGroupReader{remainingParts: splitSearchQuery(queryText)}
	reader.readAsFTS5Expression(false)
	return reader.mixesOrWithUngroupedWords
}

type searchQueryGroupReader struct {
	remainingParts            []searchQueryPart
	mixesOrWithUngroupedWords bool
}

// readAsFTS5Expression reads up to the bracket that closes the group. A
// bracket without its partner groups nothing.
func (reader *searchQueryGroupReader) readAsFTS5Expression(insideBrackets bool) string {
	var alternatives []string
	var requiredTerms []string
	requiredPartCount := 0
	anAlternativeHasSeveralParts := false
	finishAlternative := func() {
		if len(requiredTerms) > 0 {
			alternatives = append(alternatives, joinedFTS5Terms(requiredTerms, " AND "))
		}
		anAlternativeHasSeveralParts = anAlternativeHasSeveralParts || requiredPartCount > 1
		requiredTerms, requiredPartCount = nil, 0
	}
	groupIsClosed := false
	for len(reader.remainingParts) > 0 && !groupIsClosed {
		part := reader.remainingParts[0]
		reader.remainingParts = reader.remainingParts[1:]
		switch {
		case part.kind == searchQueryPartOpeningBracket:
			if group := reader.readAsFTS5Expression(true); group != "" {
				requiredTerms = append(requiredTerms, group)
				requiredPartCount++
			}
		case part.kind == searchQueryPartClosingBracket:
			groupIsClosed = insideBrackets
		case part.kind == searchQueryPartOr && len(requiredTerms) > 0 && reader.nextPartStartsAnAlternative():
			finishAlternative()
		default:
			requiredTerms = append(requiredTerms, fts5PhrasesForSearchWordOrPhrase(part.text)...)
			requiredPartCount++
		}
	}
	finishAlternative()
	if len(alternatives) > 1 && anAlternativeHasSeveralParts {
		reader.mixesOrWithUngroupedWords = true
	}
	return joinedFTS5Terms(alternatives, " OR ")
}

func (reader *searchQueryGroupReader) nextPartStartsAnAlternative() bool {
	return len(reader.remainingParts) > 0 &&
		(reader.remainingParts[0].kind == searchQueryPartWordOrPhrase ||
			reader.remainingParts[0].kind == searchQueryPartOpeningBracket)
}

func joinedFTS5Terms(terms []string, operator string) string {
	if len(terms) < 2 {
		return strings.Join(terms, "")
	}
	return "(" + strings.Join(terms, operator) + ")"
}

// fts5PhrasesForSearchWordOrPhrase matches East Asian text by the character
// pairs that follow it in the index: in order, they spell the text itself.
func fts5PhrasesForSearchWordOrPhrase(wordOrPhrase string) []string {
	if !ContainsEastAsianScript(wordOrPhrase) {
		return []string{FTS5Phrase(wordOrPhrase)}
	}
	var phrases []string
	for _, word := range strings.Fields(wordOrPhrase) {
		characterPairs := strings.TrimPrefix(AppendEastAsianCharacterPairsForFTS5(word), word)
		if strings.TrimSpace(characterPairs) == "" {
			phrases = append(phrases, FTS5Phrase(word))
			continue
		}
		phrases = append(phrases, FTS5Phrase(characterPairs))
	}
	return phrases
}

// SearchWordsAndPhrases lists the words and quoted phrases of a search.
func SearchWordsAndPhrases(queryText string) []string {
	var wordsAndPhrases []string
	for _, queryPart := range splitSearchQuery(queryText) {
		if queryPart.kind == searchQueryPartWordOrPhrase {
			wordsAndPhrases = append(wordsAndPhrases, queryPart.text)
		}
	}
	return wordsAndPhrases
}

type searchQueryPartKind int

const (
	searchQueryPartWordOrPhrase searchQueryPartKind = iota
	searchQueryPartOr
	searchQueryPartOpeningBracket
	searchQueryPartClosingBracket
)

type searchQueryPart struct {
	kind searchQueryPartKind
	text string
}

func splitSearchQuery(queryText string) []searchQueryPart {
	var queryParts []searchQueryPart
	// Punctuation alone, as in "M & S", is not indexed.
	appendWordOrPhrase := func(kind searchQueryPartKind, text string) {
		if strings.ContainsFunc(text, IsFTS5WordRune) {
			queryParts = append(queryParts, searchQueryPart{kind: kind, text: text})
		}
	}
	for segmentIndex, segment := range strings.Split(queryText, `"`) {
		segmentIsQuotedPhrase := segmentIndex%2 == 1
		if segmentIsQuotedPhrase {
			appendWordOrPhrase(searchQueryPartWordOrPhrase, strings.TrimSpace(segment))
			continue
		}
		for _, word := range strings.Fields(segment) {
			// A word that closes its own brackets, such as (06), is a word.
			unclosedBracketCount := strings.Count(word, "(") - strings.Count(word, ")")
			for ; unclosedBracketCount > 0 && strings.HasPrefix(word, "("); unclosedBracketCount-- {
				queryParts = append(queryParts, searchQueryPart{kind: searchQueryPartOpeningBracket})
				word = word[1:]
			}
			closingBracketCount := 0
			for ; unclosedBracketCount < 0 && strings.HasSuffix(word, ")"); unclosedBracketCount++ {
				closingBracketCount++
				word = word[:len(word)-1]
			}
			if word == "OR" {
				appendWordOrPhrase(searchQueryPartOr, word)
			} else {
				appendWordOrPhrase(searchQueryPartWordOrPhrase, word)
			}
			for range closingBracketCount {
				queryParts = append(queryParts, searchQueryPart{kind: searchQueryPartClosingBracket})
			}
		}
	}
	return queryParts
}

// FTS5Snippet returns a plain text search fragment centred near a query match.
// It uses no markers: the value is already a fragment, and callers can open
// the result ref when they need the full item.
func FTS5Snippet(text, query string) string {
	text = collapseFTS5SnippetWhitespace(text)
	if text == "" {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= maximumPlainTextFTS5SnippetRuneCountForTwoLinesAtMaximumSupportedTerminalWidth {
		return text
	}
	matchStart, matchEnd, ok := fts5SnippetMatch(runes, query)
	if !ok {
		matchStart, matchEnd = 0, 0
	}
	start, end := fts5SnippetWindow(runes, matchStart, matchEnd, ok)
	return strings.TrimSpace(string(runes[start:end]))
}

func collapseFTS5SnippetWhitespace(value string) string {
	return strings.Join(strings.Fields(value), " ")
}

func fts5SnippetMatch(text []rune, query string) (int, int, bool) {
	terms := fts5SnippetTerms(query)
	if len(terms) == 0 {
		return 0, 0, false
	}
	lowerText := make([]rune, len(text))
	for i, r := range text {
		lowerText[i] = unicode.ToLower(r)
	}
	bestStart := len(text)
	bestEnd := 0
	for _, term := range terms {
		if len(term) == 0 || len(term) > len(lowerText) {
			continue
		}
		for start := 0; start <= len(lowerText)-len(term); start++ {
			end := start + len(term)
			if !fts5SnippetTermMatch(lowerText[start:end], term) {
				continue
			}
			if !fts5SnippetTokenBoundary(lowerText, start, end) {
				continue
			}
			if start < bestStart {
				bestStart = start
				bestEnd = end
			}
			break
		}
	}
	if bestStart == len(text) {
		return 0, 0, false
	}
	return bestStart, bestEnd, true
}

func fts5SnippetTerms(query string) [][]rune {
	terms := make([][]rune, 0)
	seen := map[string]struct{}{}
	var token []rune
	flush := func() {
		if len(token) == 0 {
			return
		}
		term := make([]rune, len(token))
		for i, r := range token {
			term[i] = unicode.ToLower(r)
		}
		key := string(term)
		if _, ok := seen[key]; !ok {
			terms = append(terms, term)
			seen[key] = struct{}{}
		}
		token = token[:0]
	}
	for _, r := range query {
		if isFTS5SnippetTokenRune(r) {
			token = append(token, r)
			continue
		}
		flush()
	}
	flush()
	return terms
}

func fts5SnippetTermMatch(text, term []rune) bool {
	for i := range term {
		if text[i] != term[i] {
			return false
		}
	}
	return true
}

func fts5SnippetTokenBoundary(text []rune, start, end int) bool {
	if start > 0 && isFTS5SnippetTokenRune(text[start-1]) {
		return false
	}
	return end >= len(text) || !isFTS5SnippetTokenRune(text[end])
}

func isFTS5SnippetTokenRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r) || r == '_'
}

func fts5SnippetWindow(text []rune, matchStart, matchEnd int, matched bool) (int, int) {
	if len(text) <= maximumPlainTextFTS5SnippetRuneCountForTwoLinesAtMaximumSupportedTerminalWidth {
		return 0, len(text)
	}
	start := 0
	if matched {
		matchLen := matchEnd - matchStart
		if matchLen < 0 {
			matchLen = 0
		}
		start = matchStart - (maximumPlainTextFTS5SnippetRuneCountForTwoLinesAtMaximumSupportedTerminalWidth-matchLen)/2
		if start < 0 {
			start = 0
		}
		if start+maximumPlainTextFTS5SnippetRuneCountForTwoLinesAtMaximumSupportedTerminalWidth > len(text) {
			start = len(text) - maximumPlainTextFTS5SnippetRuneCountForTwoLinesAtMaximumSupportedTerminalWidth
		}
		start = fts5SnippetStartBoundary(text, start, matchStart)
	}
	end := start + maximumPlainTextFTS5SnippetRuneCountForTwoLinesAtMaximumSupportedTerminalWidth
	if end > len(text) {
		end = len(text)
	}
	if matched {
		end = fts5SnippetEndBoundary(text, end, matchEnd)
	} else {
		end = fts5SnippetEndBoundary(text, end, 0)
	}
	if end <= start {
		end = start + maximumPlainTextFTS5SnippetRuneCountForTwoLinesAtMaximumSupportedTerminalWidth
		if end > len(text) {
			end = len(text)
		}
	}
	return start, end
}

func fts5SnippetStartBoundary(text []rune, start, matchStart int) int {
	if start <= 0 || start >= len(text) || text[start-1] == ' ' {
		return start
	}
	for i := start; i < matchStart && i < len(text); i++ {
		if text[i] == ' ' {
			return i + 1
		}
	}
	for i := start - 1; i >= 0; i-- {
		if text[i] == ' ' {
			return i + 1
		}
	}
	return start
}

func fts5SnippetEndBoundary(text []rune, end, matchEnd int) int {
	if end >= len(text) || end <= 0 || text[end-1] == ' ' {
		return end
	}
	for i := end; i > matchEnd; i-- {
		if text[i-1] == ' ' {
			return i - 1
		}
	}
	return end
}

type contextExecer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func OptimizeFTS5(ctx context.Context, db contextExecer, table string) error {
	table = strings.TrimSpace(table)
	if table == "" || strings.ContainsAny(table, "\"\x00") {
		return fmt.Errorf("invalid FTS5 table %q", table)
	}
	quoted := QuoteIdent(table)
	if _, err := db.ExecContext(ctx, "insert into "+quoted+"("+quoted+") values('optimize')"); err != nil {
		return fmt.Errorf("optimize FTS5 table %s: %w", table, err)
	}
	return nil
}
