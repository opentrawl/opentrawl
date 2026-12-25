package telegram

import (
	"context"

	"github.com/opentrawl/opentrawl/trawlers/telegram/internal/store"
	"github.com/opentrawl/opentrawl/trawlkit"
	federation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	person "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/person"
	"github.com/opentrawl/opentrawl/trawlkit/render"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (c *Crawler) Who(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest, personQuery string) (*person.TrawlerPersonMatchResponse, error) {
	query := normalizeWords(personQuery)
	if query == "" {
		return nil, usageErr(render.WhoNeedsName())
	}
	st := store.Use(req.OpenedTrawlerArchiveStore)
	candidates, err := st.ResolveWho(ctx, query)
	if err != nil {
		return nil, err
	}
	return &person.TrawlerPersonMatchResponse{PersonMatchCandidates: whoMatchCandidates(candidates)}, nil
}

func (c *Crawler) CountPersonMessages(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest, request *person.ExactPersonMessageCountRequest) (*person.ExactPersonMessageCountResponse, error) {
	archiveStore := store.Use(req.OpenedTrawlerArchiveStore)
	messageCount, err := archiveStore.CountMessages(ctx, store.MessageFilter{
		PersonFilter: &trawlkit.ResolvedPersonFilter{ExactPersonFilterIdentifiers: request.GetExactPersonFilterIdentifiers()},
	})
	if err != nil {
		return nil, err
	}
	return &person.ExactPersonMessageCountResponse{MessageCountInvolvingPerson: uint64(messageCount)}, nil
}

func whoMatchCandidates(candidates []store.WhoCandidate) []*person.TrawlerPersonMatchCandidate {
	out := make([]*person.TrawlerPersonMatchCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		personMatchCandidate := &person.TrawlerPersonMatchCandidate{
			PersonDisplayName: candidate.Who,
			PersonMatchFactsFromTrawlers: []*person.PersonMatchFactsFromTrawler{{
				RegisteredTrawler: trawlkit.NewRegisteredTrawlerIdentity(appID),
				ExactPersonFilterIdentifiersObservedByTrawlerArchive: trawlkit.NewExactPersonFilterIdentifiers(candidate.Identifiers),
				PersonDisplayNamesObservedByTrawlerArchive:           []string{candidate.Who},
			}},
		}
		if !candidate.LastSeen.IsZero() {
			personMatchCandidate.LatestMatchingArchiveRecordTime = timestamppb.New(candidate.LastSeen)
		}
		if candidate.Messages > 0 {
			personMatchCandidate.MessageCountInvolvingPerson = uint64(candidate.Messages)
		}
		out = append(out, personMatchCandidate)
	}
	return out
}

// restrictMessagesToPersonNamed fails unless the name means exactly one person,
// so that a name with no or several owners does not look like someone without
// messages.
func restrictMessagesToPersonNamed(ctx context.Context, archiveStore *store.Store, name string, filter *store.MessageFilter) error {
	candidates, err := archiveStore.ResolveWho(ctx, name)
	if err != nil {
		return err
	}
	if len(candidates) == 0 || candidates[0].MatchedOnlyByCloseSpelling() {
		return render.NoPersonMatched(name, possiblyMeantPeople(candidates), nil)
	}
	peopleMeant := store.PeopleMeantByName(name, candidates)
	if len(peopleMeant) > 1 {
		return render.SeveralPeopleMatched(name, possiblyMeantPeople(peopleMeant), nil)
	}
	filter.ResolvedPersonFilterParticipants = peopleMeant[0].Participants
	filter.PersonFilterWasResolvedToParticipants = true
	return nil
}

func possiblyMeantPeople(candidates []store.WhoCandidate) []*federation.FederatedPersonMatchCandidate {
	people := make([]*federation.FederatedPersonMatchCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		people = append(people, &federation.FederatedPersonMatchCandidate{
			PersonDisplayName:                         candidate.Who,
			MessageCountInvolvingPersonAcrossTrawlers: uint64(max(candidate.Messages, 0)),
			PersonMatchFactsFromTrawlers: []*person.PersonMatchFactsFromTrawler{{
				RegisteredTrawler:            trawlkit.NewRegisteredTrawlerIdentity(appID),
				RegisteredTrawlerDisplayName: "Telegram",
			}},
		})
	}
	return people
}
