package archive

import (
	"context"
	"strings"

	"github.com/opentrawl/opentrawl/trawlers/imessage/internal/addressbook"
	"github.com/opentrawl/opentrawl/trawlkit"
	person "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/person"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (s *Store) ExportContacts(ctx context.Context) ([]*person.TrawlerPersonIdentity, error) {
	peopleWithMessageActivity, err := s.whoCandidates(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.populateWhoStats(ctx, peopleWithMessageActivity); err != nil {
		return nil, err
	}
	sortWhoCandidates(peopleWithMessageActivity)
	personIdentities := make([]*person.TrawlerPersonIdentity, 0, len(peopleWithMessageActivity))
	for _, personWithMessageActivity := range peopleWithMessageActivity {
		if personWithMessageActivity.includeFromMe {
			continue
		}
		personDisplayName := humanIMessagePersonDisplayName(
			personWithMessageActivity.Who,
			personWithMessageActivity.Identifiers,
		)
		if personDisplayName == "" || personWithMessageActivity.trawlerOwnedPersonIdentifier == "" {
			continue
		}
		personIdentity := &person.TrawlerPersonIdentity{
			PersonIdentifierWithinTrawlerArchive:        trawlkit.NewPersonIdentifierWithinTrawlerArchive(personWithMessageActivity.trawlerOwnedPersonIdentifier),
			PersonDisplayName:                           personDisplayName,
			MessageCountInvolvingPersonInTrawlerArchive: uint64(personWithMessageActivity.Messages),
		}
		var iMessagePersonAccountIdentifiers []string
		for _, identifier := range personWithMessageActivity.Identifiers {
			identifier = strings.TrimSpace(identifier)
			switch {
			case identifier == "":
			case addressbook.LooksPhoneLike(identifier):
				personIdentity.PersonPhoneNumbers = append(personIdentity.PersonPhoneNumbers, identifier)
			case strings.Contains(identifier, "@"):
				personIdentity.PersonEmailAddresses = append(
					personIdentity.PersonEmailAddresses,
					strings.ToLower(identifier),
				)
			default:
				iMessagePersonAccountIdentifiers = append(iMessagePersonAccountIdentifiers, identifier)
			}
		}
		if len(iMessagePersonAccountIdentifiers) > 0 {
			personIdentity.PersonAccountIdentifiersForServices =
				[]*person.TrawlerPersonAccountIdentifiersForService{{
					PersonAccountServiceName:              "imessage",
					PersonAccountIdentifiersWithinService: trawlkit.NewPersonAccountIdentifiersWithinService(iMessagePersonAccountIdentifiers),
				}}
		}
		if !personWithMessageActivity.LastSeen.IsZero() {
			personIdentity.LatestArchiveRecordTimeInvolvingPersonInTrawlerArchive =
				timestamppb.New(personWithMessageActivity.LastSeen)
		}
		personIdentities = append(personIdentities, personIdentity)
	}
	return personIdentities, nil
}

func humanIMessagePersonDisplayName(personDisplayName string, personIdentifiers []string) string {
	personDisplayName = strings.Join(strings.Fields(personDisplayName), " ")
	if personDisplayName == "" {
		return ""
	}
	for _, personIdentifier := range personIdentifiers {
		if strings.EqualFold(personDisplayName, strings.TrimSpace(personIdentifier)) {
			return ""
		}
	}
	nameIsAddress := strings.Contains(personDisplayName, "@") && !strings.Contains(personDisplayName, " ")
	if addressbook.LooksPhoneLike(personDisplayName) || nameIsAddress {
		return ""
	}
	return personDisplayName
}
