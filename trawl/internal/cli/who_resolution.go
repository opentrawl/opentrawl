package cli

import (
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawl/internal/federation"
	"github.com/opentrawl/opentrawl/trawlkit"
	federationcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	person "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/person"
	"github.com/opentrawl/opentrawl/trawlkit/render"
	"github.com/opentrawl/opentrawl/trawlkit/whomatch"
)

type whoTrawlerResult struct {
	Trawler    InstalledTrawler
	Candidates []personMatchCandidate
	Err        error
}

type federatedWhoResolution struct {
	Query             string
	Candidates        []personMatchCandidate
	DidYouMean        []personMatchCandidate
	TrawlersConsulted []string
	OperationFailures []*federationcontract.TrawlerOperationFailure
	// ContactsRefused is set when the agent asking may not read Contacts,
	// which holds the people of every source.
	ContactsRefused *render.CommandFailure
}

func resolveWhoThroughContacts(
	r *Runtime,
	installedTrawlers []InstalledTrawler,
	query string,
) federatedWhoResolution {
	resolution := federatedWhoResolution{Query: query}
	contacts, found := findInstalledTrawler(installedTrawlers, "contacts")
	if !found {
		refused := render.AgentAccessSourceNotAllowed("contacts", installedTrawlerCommandNames(installedTrawlers))
		resolution.ContactsRefused = &refused
		return resolution
	}
	contactsResult := r.whoSource(contacts, query)
	if contactsResult.Err != nil {
		resolution.OperationFailures = []*federationcontract.TrawlerOperationFailure{
			federation.FailureForError(contacts.RegisteredTrawlerManifest, contactsResult.Err),
		}
		return resolution
	}
	resolution.TrawlersConsulted = []string{installedTrawlerIdentityText(contacts)}
	serving, isAgentRequest := agentServingContextFrom(r.ctx)
	restrictToScopedSources := isAgentRequest && !serving.agentSourceScope.allSourcesAllowed
	filteredCandidates := make([]personMatchCandidate, 0, len(contactsResult.Candidates))
	for _, candidate := range contactsResult.Candidates {
		candidate.PersonMatchFactsFromTrawlers =
			personMatchFactsFromTrawlersMatchingInstalledTrawlerManifestIdentities(
				candidate.PersonMatchFactsFromTrawlers,
				installedTrawlers,
			)
		candidate.PersonMessageCountsFromTrawlerArchives =
			personMessageCountsMatchingInstalledTrawlerManifestIdentities(
				candidate.PersonMessageCountsFromTrawlerArchives,
				installedTrawlers,
			)
		totalAllowedMessages := 0
		for _, count := range candidate.PersonMessageCountsFromTrawlerArchives {
			totalAllowedMessages += int(count.GetMessageCountInvolvingPersonInTrawlerArchive())
		}
		candidate.MessageCountInvolvingPerson = totalAllowedMessages
		if restrictToScopedSources {
			// Clear cross-source latest-record timestamps so disallowed
			// archive activity times do not leak through a scoped token.
			candidate.LatestMatchingArchiveRecordTime = time.Time{}
			if len(candidate.PersonMatchFactsFromTrawlers) == 0 {
				continue
			}
		}
		filteredCandidates = append(filteredCandidates, candidate)
	}
	resolution.Candidates = filteredCandidates
	sortWhoCandidates(resolution.Candidates)
	return resolution
}

// addHolderOfHandle asks trawlers who holds an account with exactly the handle
// asked for. The author of a bookmarked post is not in Contacts. All accounts
// with the handle are one person: an archive can hold one account twice.
func (r *Runtime) addHolderOfHandle(resolution *federatedWhoResolution, trawlers []InstalledTrawler) {
	handle := strings.TrimPrefix(strings.TrimSpace(resolution.Query), "@")
	for _, trawler := range trawlers {
		if !supportsSharedTrawlerOperation(trawler, federationcontract.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_WHO) {
			continue
		}
		result := r.whoSource(trawler, handle)
		if result.Err != nil {
			resolution.OperationFailures = append(resolution.OperationFailures, federation.FailureForError(
				trawler.RegisteredTrawlerManifest,
				result.Err,
			))
			continue
		}
		resolution.TrawlersConsulted = append(resolution.TrawlersConsulted, installedTrawlerIdentityText(trawler))
		for _, candidate := range result.Candidates {
			for _, identifier := range exactPersonFilterIdentifiersFromWhoCandidate(candidate) {
				if !strings.EqualFold(strings.TrimPrefix(identifier, "@"), handle) {
					continue
				}
				if len(resolution.Candidates) == 0 {
					resolution.Candidates = append(resolution.Candidates, candidate)
				} else {
					holder := &resolution.Candidates[0]
					holder.PersonMatchFactsFromTrawlers = normalizedPersonMatchFactsFromTrawlers(
						append(holder.PersonMatchFactsFromTrawlers, candidate.PersonMatchFactsFromTrawlers...),
					)
				}
				break
			}
		}
	}
}

func personMessageCountsMatchingInstalledTrawlerManifestIdentities(
	counts []*person.PersonMessageCountFromTrawlerArchive,
	installedTrawlers []InstalledTrawler,
) []*person.PersonMessageCountFromTrawlerArchive {
	allowedIdentities := make(map[string]struct{}, len(installedTrawlers))
	for _, installedTrawler := range installedTrawlers {
		if id := strings.ToLower(strings.TrimSpace(installedTrawlerIdentityText(installedTrawler))); id != "" {
			allowedIdentities[id] = struct{}{}
		}
	}
	filtered := make([]*person.PersonMessageCountFromTrawlerArchive, 0, len(counts))
	for _, count := range counts {
		if count == nil {
			continue
		}
		id := strings.ToLower(strings.TrimSpace(trawlkit.RegisteredTrawlerIdentityText(count.GetRegisteredTrawler())))
		if _, allowed := allowedIdentities[id]; !allowed {
			continue
		}
		filtered = append(filtered, count)
	}
	return filtered
}

func closeSpellingOnlyResolution(resolution federatedWhoResolution) (federatedWhoResolution, bool) {
	if len(resolution.Candidates) != 1 {
		return resolution, false
	}
	if resolution.Candidates[0].PersonIdentityMatchRank != whomatch.RankCloseSpelling {
		return resolution, false
	}
	resolution.DidYouMean = didYouMeanWithCandidate(resolution.Candidates[0], resolution.DidYouMean)
	resolution.Candidates = []personMatchCandidate{}
	return resolution, true
}

func didYouMeanWithCandidate(candidate personMatchCandidate, suggestions []personMatchCandidate) []personMatchCandidate {
	suggestions = append([]personMatchCandidate{candidate}, suggestions...)
	sortWhoCandidates(suggestions)
	return suggestions
}

func (r *Runtime) whoSource(trawler InstalledTrawler, query string) whoTrawlerResult {
	result := whoTrawlerResult{Trawler: trawler}
	started := r.logTrawlerStart(trawler, "who")
	defer func() {
		if result.Err != nil {
			r.logTrawlerDone(trawler, "who", started, result.Err)
			return
		}
		r.logTrawlerDone(trawler, "who", started, nil, "candidates="+strconv.Itoa(len(result.Candidates)))
	}()
	if !supportsSharedTrawlerOperation(trawler, federationcontract.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_WHO) {
		result.Err = trawlerDiscoveryFailure(trawler)
		return result
	}
	candidates, err := r.trawlerExecutor().Who(r.ctx, trawler.Trawler, query)
	if err != nil {
		result.Err = err
		return result
	}
	result.Candidates = whoCandidatesFromMatches(
		candidates,
		query,
	)
	return result
}

func whoCandidatesFromMatches(response *person.TrawlerPersonMatchResponse, query string) []personMatchCandidate {
	candidates := response.GetPersonMatchCandidates()
	out := make([]personMatchCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate == nil {
			continue
		}
		matchingValues := []string{candidate.GetPersonDisplayName()}
		matchingValues = append(matchingValues, candidate.GetAlternativePersonDisplayNames()...)
		for _, personMatchFactsFromTrawler := range candidate.GetPersonMatchFactsFromTrawlers() {
			matchingValues = append(
				matchingValues,
				exactPersonFilterIdentifierTexts(
					personMatchFactsFromTrawler.GetExactPersonFilterIdentifiersObservedByTrawlerArchive(),
				)...,
			)
			matchingValues = append(
				matchingValues,
				personMatchFactsFromTrawler.GetPersonDisplayNamesObservedByTrawlerArchive()...,
			)
		}
		personIdentityMatchRank, _ := whomatch.MatchRank(query, matchingValues)
		latestMatchingArchiveRecordTime := time.Time{}
		if timestamp := candidate.GetLatestMatchingArchiveRecordTime(); timestamp != nil && timestamp.IsValid() {
			latestMatchingArchiveRecordTime = timestamp.AsTime()
		}
		normalizedCandidate := personMatchCandidate{
			Who:              candidate.GetPersonDisplayName(),
			AlternativeNames: normalisedStringList(candidate.GetAlternativePersonDisplayNames()),
			PersonNameOrHumanReadableContactValueThatMatchedQuery: candidate.GetPersonNameOrHumanReadableContactValueThatMatchedQuery(),
			PersonMatchFactsFromTrawlers: normalizedPersonMatchFactsFromTrawlers(
				candidate.GetPersonMatchFactsFromTrawlers(),
			),
			PersonMessageCountsFromTrawlerArchives: normalizedPersonMessageCountsFromTrawlerArchives(
				candidate.GetPersonMessageCountsFromTrawlerArchives(),
			),
			PersonIdentityMatchRank:         personIdentityMatchRank,
			LatestMatchingArchiveRecordTime: latestMatchingArchiveRecordTime,
			MessageCountInvolvingPerson:     int(candidate.GetMessageCountInvolvingPerson()),
			PersonTrawlLink:                 candidate.GetPersonTrawlLink(),
		}
		out = append(out, normalizedCandidate)
	}
	return out
}

func personMatchFactsFromTrawlersMatchingInstalledTrawlerManifestIdentities(
	personMatchFacts []*person.PersonMatchFactsFromTrawler,
	installedTrawlers []InstalledTrawler,
) []*person.PersonMatchFactsFromTrawler {
	registeredTrawlerByNormalizedTrawlerIdentity := make(
		map[string]*trawlkit.RegisteredTrawlerIdentity,
		len(installedTrawlers),
	)
	for _, installedTrawler := range installedTrawlers {
		registeredTrawlerIdentityText := installedTrawlerIdentityText(installedTrawler)
		if registeredTrawlerIdentityText != "" {
			registeredTrawlerByNormalizedTrawlerIdentity[strings.ToLower(registeredTrawlerIdentityText)] =
				installedTrawler.RegisteredTrawlerManifest.GetRegisteredTrawler()
		}
	}
	personMatchFactsFromInstalledTrawlers := make(
		[]*person.PersonMatchFactsFromTrawler,
		0,
		len(personMatchFacts),
	)
	for _, personMatchFactsFromTrawler := range personMatchFacts {
		if personMatchFactsFromTrawler == nil {
			continue
		}
		normalizedTrawlerIdentity := strings.ToLower(strings.TrimSpace(
			trawlkit.RegisteredTrawlerIdentityText(personMatchFactsFromTrawler.GetRegisteredTrawler()),
		))
		registeredTrawler, installed :=
			registeredTrawlerByNormalizedTrawlerIdentity[normalizedTrawlerIdentity]
		if !installed {
			continue
		}
		personMatchFactsFromInstalledTrawlers = append(
			personMatchFactsFromInstalledTrawlers,
			&person.PersonMatchFactsFromTrawler{
				RegisteredTrawler: registeredTrawler,
				ExactPersonFilterIdentifiersObservedByTrawlerArchive: append(
					[]*person.ExactPersonFilterIdentifier(nil),
					personMatchFactsFromTrawler.GetExactPersonFilterIdentifiersObservedByTrawlerArchive()...,
				),
				PersonDisplayNamesObservedByTrawlerArchive: append(
					[]string(nil),
					personMatchFactsFromTrawler.GetPersonDisplayNamesObservedByTrawlerArchive()...,
				),
			},
		)
	}
	return normalizedPersonMatchFactsFromTrawlers(
		personMatchFactsFromInstalledTrawlers,
	)
}

func normalizedPersonMatchFactsFromTrawlers(
	personMatchFacts []*person.PersonMatchFactsFromTrawler,
) []*person.PersonMatchFactsFromTrawler {
	personMatchFactsByTrawlerIdentity := map[string]*person.PersonMatchFactsFromTrawler{}
	for _, facts := range personMatchFacts {
		if facts == nil {
			continue
		}
		registeredTrawlerIdentityText := trawlkit.RegisteredTrawlerIdentityText(facts.GetRegisteredTrawler())
		if registeredTrawlerIdentityText == "" {
			continue
		}
		normalizedFacts := personMatchFactsByTrawlerIdentity[registeredTrawlerIdentityText]
		if normalizedFacts == nil {
			normalizedFacts = &person.PersonMatchFactsFromTrawler{
				RegisteredTrawler: facts.GetRegisteredTrawler(),
			}
			personMatchFactsByTrawlerIdentity[registeredTrawlerIdentityText] = normalizedFacts
		}
		normalizedFacts.ExactPersonFilterIdentifiersObservedByTrawlerArchive = append(
			normalizedFacts.ExactPersonFilterIdentifiersObservedByTrawlerArchive,
			facts.GetExactPersonFilterIdentifiersObservedByTrawlerArchive()...,
		)
		normalizedFacts.PersonDisplayNamesObservedByTrawlerArchive = append(
			normalizedFacts.PersonDisplayNamesObservedByTrawlerArchive,
			facts.GetPersonDisplayNamesObservedByTrawlerArchive()...,
		)
	}
	registeredTrawlerManifestIdentities := make(
		[]string,
		0,
		len(personMatchFactsByTrawlerIdentity),
	)
	for registeredTrawlerManifestIdentity := range personMatchFactsByTrawlerIdentity {
		registeredTrawlerManifestIdentities = append(
			registeredTrawlerManifestIdentities,
			registeredTrawlerManifestIdentity,
		)
	}
	sort.Strings(registeredTrawlerManifestIdentities)
	normalizedPersonMatchFacts := make(
		[]*person.PersonMatchFactsFromTrawler,
		0,
		len(registeredTrawlerManifestIdentities),
	)
	for _, registeredTrawlerManifestIdentity := range registeredTrawlerManifestIdentities {
		facts := personMatchFactsByTrawlerIdentity[registeredTrawlerManifestIdentity]
		facts.ExactPersonFilterIdentifiersObservedByTrawlerArchive = normalisedExactPersonFilterIdentifierList(
			facts.ExactPersonFilterIdentifiersObservedByTrawlerArchive,
		)
		facts.PersonDisplayNamesObservedByTrawlerArchive = normalisedStringList(
			facts.PersonDisplayNamesObservedByTrawlerArchive,
		)
		normalizedPersonMatchFacts = append(normalizedPersonMatchFacts, facts)
	}
	return normalizedPersonMatchFacts
}

func exactPersonFilterIdentifiersFromWhoCandidate(candidate personMatchCandidate) []string {
	var exactPersonFilterIdentifiers []string
	for _, facts := range candidate.PersonMatchFactsFromTrawlers {
		exactPersonFilterIdentifiers = append(
			exactPersonFilterIdentifiers,
			exactPersonFilterIdentifierTexts(
				facts.GetExactPersonFilterIdentifiersObservedByTrawlerArchive(),
			)...,
		)
	}
	return normalisedStringList(exactPersonFilterIdentifiers)
}

func normalisedExactPersonFilterIdentifierList(
	exactPersonFilterIdentifiers []*person.ExactPersonFilterIdentifier,
) []*person.ExactPersonFilterIdentifier {
	return trawlkit.NewExactPersonFilterIdentifiers(
		normalisedStringList(exactPersonFilterIdentifierTexts(exactPersonFilterIdentifiers)),
	)
}

func exactPersonFilterIdentifierTexts(
	exactPersonFilterIdentifiers []*person.ExactPersonFilterIdentifier,
) []string {
	exactPersonFilterIdentifierTexts := make([]string, 0, len(exactPersonFilterIdentifiers))
	for _, exactPersonFilterIdentifier := range exactPersonFilterIdentifiers {
		exactPersonFilterIdentifierTexts = append(
			exactPersonFilterIdentifierTexts,
			exactPersonFilterIdentifier.GetExactPersonFilterIdentifier(),
		)
	}
	return exactPersonFilterIdentifierTexts
}

func personMatchFactsForTrawlerFromFacts(
	personMatchFacts []*person.PersonMatchFactsFromTrawler,
	registeredTrawlerManifestIdentity string,
) *person.PersonMatchFactsFromTrawler {
	for _, facts := range personMatchFacts {
		if strings.EqualFold(
			trawlkit.RegisteredTrawlerIdentityText(facts.GetRegisteredTrawler()),
			strings.TrimSpace(registeredTrawlerManifestIdentity),
		) {
			return facts
		}
	}
	return nil
}

func (r *Runtime) reportWhoFailures(resolution federatedWhoResolution) error {
	r.logTrawlerFailures(resolution.OperationFailures)
	return r.output.WriteTrawlerOperationFailures(resolution.OperationFailures, false)
}
