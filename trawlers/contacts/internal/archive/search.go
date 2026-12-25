package archive

import (
	"context"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/opentrawl/opentrawl/trawlers/contacts/internal/model"
	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/openrecord"
	"golang.org/x/text/unicode/norm"
)

func (s *Store) Search(ctx context.Context, query string, options SearchOptions) ([]SearchResult, int, error) {
	query = strings.ToLower(strings.Join(strings.Fields(query), " "))
	exactPersonFilterIdentifierSet := map[string]struct{}{}
	for _, exactPersonFilterIdentifier := range options.ExactPersonFilterIdentifiers {
		exactPersonFilterIdentifierText := strings.ToLower(strings.TrimSpace(
			exactPersonFilterIdentifier.GetExactPersonFilterIdentifier(),
		))
		if exactPersonFilterIdentifierText != "" {
			exactPersonFilterIdentifierSet[exactPersonFilterIdentifierText] = struct{}{}
		}
	}
	if query == "" && len(exactPersonFilterIdentifierSet) == 0 && options.After.IsZero() && options.Before.IsZero() {
		return []SearchResult{}, 0, nil
	}
	people, err := s.People(ctx)
	if err != nil {
		return nil, 0, err
	}
	allowedSources, scoped := trawlkit.AllowedSourceIdentitiesFromContext(ctx)
	if scoped {
		projectedPeople := make([]model.Person, 0, len(people))
		for _, person := range people {
			projected, allowed := projectPersonForAllowedSources(person, allowedSources)
			if allowed {
				projectedPeople = append(projectedPeople, projected)
			}
		}
		people = projectedPeople
	}
	byID := map[string]model.Person{}
	for _, person := range people {
		byID[person.ID] = person
	}
	hits := []personSearchHit{}
	for _, person := range people {
		if len(exactPersonFilterIdentifierSet) > 0 {
			personIdentifierValues := append(
				[]string{person.ID},
				exactPersonFilterIdentifiersFromTrawlerArchives(personMatchFactsFromTrawlers(person))...,
			)
			personMatchesExactFilterIdentifier := false
			for _, personIdentifierValue := range personIdentifierValues {
				if _, included := exactPersonFilterIdentifierSet[strings.ToLower(strings.TrimSpace(personIdentifierValue))]; included {
					personMatchesExactFilterIdentifier = true
					break
				}
			}
			if !personMatchesExactFilterIdentifier {
				continue
			}
		}
		matches := personSearchMatches(person, query)
		if query == "" || len(matches) > 0 {
			hits = append(hits, personSearchHit{AnchorID: personSearchAnchor(matches), PersonID: person.ID, Who: person.Name, AccountProviderName: personSearchMatchedAccountProviderName(matches), Time: personSearchRecordTime(person), Matches: matches})
		}
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if !hits[i].Time.Equal(hits[j].Time) {
			return hits[i].Time.After(hits[j].Time)
		}
		return hits[i].PersonID < hits[j].PersonID
	})
	resultCapacity := len(hits)
	if options.Limit > 0 && options.Limit < resultCapacity {
		resultCapacity = options.Limit
	}
	results := make([]SearchResult, 0, resultCapacity)
	total := 0
	for _, hit := range hits {
		if !withinRange(hit.Time, options.After, options.Before) {
			continue
		}
		total++
		if options.Limit > 0 && len(results) >= options.Limit {
			continue
		}
		person := byID[hit.PersonID]
		accountProviderName := strings.TrimSpace(hit.AccountProviderName)
		if accountProviderName == "" {
			accountProviderName = personSearchAccountProviderName(person)
		}
		ref := PersonRef(hit.PersonID)
		results = append(results, SearchResult{
			AnchorID:               hit.AnchorID,
			Ref:                    ref,
			Time:                   hit.Time,
			Who:                    hit.Who,
			AlternativePersonNames: resolverIdentityAliases(person),
			IdentifierValuesNotSuitableAsPersonDisplayNames: model.PersonIdentifierValuesNotSuitableAsPersonDisplayNames(person),
			PhysicalPlaceName:   personSearchPhysicalPlaceName(person),
			AccountProviderName: accountProviderName,
			Matches:             hit.Matches,
		})
	}
	return results, total, nil
}

type personSearchHit struct {
	AnchorID            string
	PersonID            string
	Who                 string
	AccountProviderName string
	Time                time.Time
	Matches             []SearchMatch
}

func personSearchAnchor(matches []SearchMatch) string {
	if len(matches) == 0 {
		return openrecord.PersonDisplayNameAnchorID
	}
	return matches[0].Field
}

func personSearchMatchedAccountProviderName(matches []SearchMatch) string {
	for _, match := range matches {
		if match.AccountProviderName != "" {
			return match.AccountProviderName
		}
	}
	return ""
}

func personSearchMatches(person model.Person, query string) []SearchMatch {
	queryTokens := uniqueNormalizedHumanSearchTokens(query)
	if len(queryTokens) == 0 {
		return nil
	}

	queryTokenWasMatched := make([]bool, len(queryTokens))
	type personHumanSearchFieldMatch struct {
		humanSearchFieldValue humanSearchFieldValue
		matchingTextSpans     []humanSearchMatchingTextSpan
	}
	fieldMatches := make([]personHumanSearchFieldMatch, 0)
	for _, fieldValue := range personHumanSearchFieldValues(person) {
		fieldTokens := normalizedHumanSearchTokens(fieldValue.humanSearchFieldText)
		matchingTextSpans := make([]humanSearchMatchingTextSpan, 0)
		for queryTokenIndex, queryToken := range queryTokens {
			for _, fieldToken := range fieldTokens {
				if strings.HasPrefix(fieldToken.normalizedText, queryToken.normalizedText) {
					queryTokenWasMatched[queryTokenIndex] = true
					matchingTextSpans = append(matchingTextSpans, humanSearchMatchingTextSpan{
						startByte: fieldToken.originalTextStartByte,
						endByte:   fieldToken.originalTextEndByte,
					})
					break
				}
			}
		}
		if len(matchingTextSpans) > 0 {
			fieldMatches = append(fieldMatches, personHumanSearchFieldMatch{
				humanSearchFieldValue: fieldValue,
				matchingTextSpans:     matchingTextSpans,
			})
		}
	}
	for _, wasMatched := range queryTokenWasMatched {
		if !wasMatched {
			return nil
		}
	}

	matches := make([]SearchMatch, 0, len(fieldMatches))
	for _, fieldMatch := range fieldMatches {
		matches = append(matches, SearchMatch{
			Field:               string(fieldMatch.humanSearchFieldValue.humanSearchFieldKind),
			AccountProviderName: fieldMatch.humanSearchFieldValue.accountProviderName,
			Runs: humanSearchTextRuns(
				fieldMatch.humanSearchFieldValue.humanSearchFieldText,
				fieldMatch.matchingTextSpans,
			),
		})
	}
	return matches
}

type normalizedHumanSearchToken struct {
	normalizedText        string
	originalTextStartByte int
	originalTextEndByte   int
}

type humanSearchMatchingTextSpan struct {
	startByte int
	endByte   int
}

func uniqueNormalizedHumanSearchTokens(text string) []normalizedHumanSearchToken {
	tokens := normalizedHumanSearchTokens(text)
	uniqueTokens := make([]normalizedHumanSearchToken, 0, len(tokens))
	seenNormalizedText := make(map[string]struct{}, len(tokens))
	for _, token := range tokens {
		if _, exists := seenNormalizedText[token.normalizedText]; exists {
			continue
		}
		seenNormalizedText[token.normalizedText] = struct{}{}
		uniqueTokens = append(uniqueTokens, token)
	}
	return uniqueTokens
}

func normalizedHumanSearchTokens(text string) []normalizedHumanSearchToken {
	tokens := make([]normalizedHumanSearchToken, 0)
	var normalizedText strings.Builder
	currentTokenStartByte := -1
	currentTokenEndByte := -1
	appendCurrentToken := func() {
		if normalizedText.Len() == 0 {
			return
		}
		tokens = append(tokens, normalizedHumanSearchToken{
			normalizedText:        normalizedText.String(),
			originalTextStartByte: currentTokenStartByte,
			originalTextEndByte:   currentTokenEndByte,
		})
		normalizedText.Reset()
		currentTokenStartByte = -1
		currentTokenEndByte = -1
	}

	for originalTextByte, originalRune := range text {
		originalRuneEndByte := originalTextByte + utf8.RuneLen(originalRune)
		if unicode.IsMark(originalRune) {
			if currentTokenStartByte >= 0 {
				currentTokenEndByte = originalRuneEndByte
			}
			continue
		}
		normalizedRuneContainsLetterOrDigit := false
		for _, decomposedRune := range norm.NFD.String(string(originalRune)) {
			if unicode.IsMark(decomposedRune) {
				continue
			}
			if unicode.IsLetter(decomposedRune) || unicode.IsDigit(decomposedRune) {
				normalizedRuneContainsLetterOrDigit = true
				normalizedText.WriteRune(unicode.ToLower(decomposedRune))
			}
		}
		if normalizedRuneContainsLetterOrDigit {
			if currentTokenStartByte < 0 {
				currentTokenStartByte = originalTextByte
			}
			currentTokenEndByte = originalRuneEndByte
			continue
		}
		appendCurrentToken()
	}
	appendCurrentToken()
	return tokens
}

func humanSearchTextRuns(text string, matchingTextSpans []humanSearchMatchingTextSpan) []SearchTextRun {
	if len(matchingTextSpans) == 0 {
		return nil
	}
	sort.Slice(matchingTextSpans, func(i, j int) bool {
		return matchingTextSpans[i].startByte < matchingTextSpans[j].startByte
	})
	mergedSpans := matchingTextSpans[:1]
	for _, currentSpan := range matchingTextSpans[1:] {
		lastSpan := &mergedSpans[len(mergedSpans)-1]
		if currentSpan.startByte <= lastSpan.endByte {
			if currentSpan.endByte > lastSpan.endByte {
				lastSpan.endByte = currentSpan.endByte
			}
			continue
		}
		mergedSpans = append(mergedSpans, currentSpan)
	}

	runs := make([]SearchTextRun, 0, len(mergedSpans)*2+1)
	currentByte := 0
	for _, matchingSpan := range mergedSpans {
		if currentByte < matchingSpan.startByte {
			runs = append(runs, SearchTextRun{Text: text[currentByte:matchingSpan.startByte]})
		}
		runs = append(runs, SearchTextRun{Text: text[matchingSpan.startByte:matchingSpan.endByte], Matched: true})
		currentByte = matchingSpan.endByte
	}
	if currentByte < len(text) {
		runs = append(runs, SearchTextRun{Text: text[currentByte:]})
	}
	return runs
}

type humanSearchFieldValue struct {
	humanSearchFieldKind humanSearchFieldKind
	humanSearchFieldText string
	accountProviderName  string
}

type humanSearchFieldKind string

const (
	personDisplayNameHumanSearchFieldKind                      = humanSearchFieldKind(openrecord.PersonDisplayNameAnchorID)
	personSortNameHumanSearchFieldKind                         = humanSearchFieldKind("sort_name")
	personAlternativeNameHumanSearchFieldKind                  = humanSearchFieldKind(openrecord.PersonAlternativeDisplayNameAnchorID)
	personTagHumanSearchFieldKind                              = humanSearchFieldKind("tag")
	personEmailAddressHumanSearchFieldKind                     = humanSearchFieldKind(openrecord.PersonEmailAddressAnchorID)
	personPhoneNumberHumanSearchFieldKind                      = humanSearchFieldKind(openrecord.PersonPhoneNumberAnchorID)
	personPostalAddressHumanSearchFieldKind                    = humanSearchFieldKind(openrecord.PersonPostalAddressAnchorID)
	personAccountIdentifierHumanSearchFieldKind                = humanSearchFieldKind(openrecord.PersonAccountIdentifierAnchorID)
	personRelationshipOrContextDescriptionHumanSearchFieldKind = humanSearchFieldKind(openrecord.PersonRelationshipOrContextDescriptionAnchorID)
	personBodyHumanSearchFieldKind                             = humanSearchFieldKind("body")
)

func personHumanSearchFieldValues(person model.Person) []humanSearchFieldValue {
	values := []humanSearchFieldValue{}
	identifierValuesNotSuitableAsPersonDisplayNames := model.PersonIdentifierValuesNotSuitableAsPersonDisplayNames(person)
	appendPersonNameIfSuitableForHumanPresentation := func(fieldKind humanSearchFieldKind, name string) {
		if model.PersonDisplayNameIsSuitableForHumanPresentation(name, identifierValuesNotSuitableAsPersonDisplayNames) {
			values = append(values, humanSearchFieldValue{humanSearchFieldKind: fieldKind, humanSearchFieldText: name})
		}
	}
	appendPersonNameIfSuitableForHumanPresentation(personDisplayNameHumanSearchFieldKind, person.Name)
	appendPersonNameIfSuitableForHumanPresentation(personSortNameHumanSearchFieldKind, person.SortName)
	values = append(values,
		humanSearchFieldValue{
			humanSearchFieldKind: personRelationshipOrContextDescriptionHumanSearchFieldKind,
			humanSearchFieldText: string(person.PersonRelationshipOrContextDescription),
		},
		humanSearchFieldValue{humanSearchFieldKind: personBodyHumanSearchFieldKind, humanSearchFieldText: person.Body},
	)
	for _, value := range person.AKA {
		appendPersonNameIfSuitableForHumanPresentation(personAlternativeNameHumanSearchFieldKind, value)
	}
	for _, value := range person.Tags {
		values = append(values, humanSearchFieldValue{humanSearchFieldKind: personTagHumanSearchFieldKind, humanSearchFieldText: value})
	}
	for _, value := range person.Emails {
		values = append(values, humanSearchFieldValue{humanSearchFieldKind: personEmailAddressHumanSearchFieldKind, humanSearchFieldText: value.Value})
	}
	for _, value := range person.Phones {
		values = append(values, humanSearchFieldValue{humanSearchFieldKind: personPhoneNumberHumanSearchFieldKind, humanSearchFieldText: value.Value})
	}
	for _, value := range person.Addresses {
		values = append(values, humanSearchFieldValue{humanSearchFieldKind: personPostalAddressHumanSearchFieldKind, humanSearchFieldText: value.Value})
	}
	accountProviderNames := make([]string, 0, len(person.Accounts))
	for service := range person.Accounts {
		accountProviderNames = append(accountProviderNames, service)
	}
	sort.Strings(accountProviderNames)
	for _, service := range accountProviderNames {
		identifiers := person.Accounts[service]
		for _, identifier := range identifiers {
			humanAccountIdentifier := model.AccountIdentifierForHumanPresentation(
				service,
				identifier,
			)
			if humanAccountIdentifier == "" {
				continue
			}
			values = append(values, humanSearchFieldValue{
				humanSearchFieldKind: personAccountIdentifierHumanSearchFieldKind,
				humanSearchFieldText: humanAccountIdentifier,
				accountProviderName:  service,
			})
		}
	}
	sourceNames := make([]string, 0, len(person.Sources))
	for sourceName := range person.Sources {
		sourceNames = append(sourceNames, sourceName)
	}
	sort.Strings(sourceNames)
	for _, sourceName := range sourceNames {
		source := person.Sources[sourceName]
		for _, name := range source.Names {
			appendPersonNameIfSuitableForHumanPresentation(personAlternativeNameHumanSearchFieldKind, name)
		}
	}
	return values
}

func personSearchRecordTime(person model.Person) time.Time {
	if latest := latestArchiveRecordTimeInvolvingPerson(person); !latest.IsZero() {
		return latest
	}
	return person.UpdatedAt
}

func withinRange(t, after, before time.Time) bool {
	if t.IsZero() {
		return after.IsZero() && before.IsZero()
	}
	if !after.IsZero() && t.Before(after) {
		return false
	}
	return before.IsZero() || t.Before(before)
}

func personSearchPhysicalPlaceName(person model.Person) string {
	for _, address := range person.Addresses {
		physicalPlaceName := strings.Join(strings.Fields(strings.ReplaceAll(address.Value, "\n", ", ")), " ")
		if physicalPlaceName != "" {
			return physicalPlaceName
		}
	}
	return ""
}

func personSearchAccountProviderName(person model.Person) string {
	accountProviderNames := make(map[string]struct{}, len(person.Accounts)+len(person.Sources))
	for accountProviderName := range person.Accounts {
		accountProviderNames[strings.TrimSpace(accountProviderName)] = struct{}{}
	}
	for accountProviderName := range person.Sources {
		accountProviderNames[strings.TrimSpace(accountProviderName)] = struct{}{}
	}
	delete(accountProviderNames, "")
	namesInAlphabeticalOrder := make([]string, 0, len(accountProviderNames))
	for accountProviderName := range accountProviderNames {
		namesInAlphabeticalOrder = append(namesInAlphabeticalOrder, accountProviderName)
	}
	sort.Strings(namesInAlphabeticalOrder)
	if len(namesInAlphabeticalOrder) == 0 {
		return ""
	}
	return namesInAlphabeticalOrder[0]
}
