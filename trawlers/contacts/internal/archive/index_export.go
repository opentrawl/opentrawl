package archive

import (
	"context"
	"fmt"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit"
	indexcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/index"
)

// ExportArchiveIndexChanges streams all Contacts person records into core index.db.
func (s *Store) ExportArchiveIndexChanges(
	ctx context.Context,
	sinceOpaqueCursor string,
	emit func(*indexcontract.ArchiveIndexChangeBatch) error,
) error {
	var count int64
	var maxUpdated string
	if err := s.database().QueryRowContext(
		ctx,
		`select count(*), coalesce(max(updated_at), '') from people`,
	).Scan(&count, &maxUpdated); err != nil {
		return fmt.Errorf("read contacts index cursor state: %w", err)
	}
	nextCursor := fmt.Sprintf("contacts:%d:%s", count, maxUpdated)
	if sinceOpaqueCursor != "" && sinceOpaqueCursor == nextCursor {
		return nil
	}

	people, err := s.People(ctx)
	if err != nil {
		return fmt.Errorf("read contacts people for unified index: %w", err)
	}
	upserts := make([]*indexcontract.IndexedArchiveRecordUpsert, 0, len(people))
	for _, person := range people {
		ref := trawlkit.NewCanonicalArchiveRecordReference(PersonRef(person.ID))
		participants := []*indexcontract.ArchiveRecordParticipant{{DisplayName: person.Name, ParticipantRole: "person"}}
		var bodyTexts, metadataTexts []string
		for _, field := range personHumanSearchFieldValues(person) {
			switch field.humanSearchFieldKind {
			case personDisplayNameHumanSearchFieldKind:
			case personSortNameHumanSearchFieldKind, personAlternativeNameHumanSearchFieldKind:
				participants = append(participants, &indexcontract.ArchiveRecordParticipant{
					DisplayName:     field.humanSearchFieldText,
					ParticipantRole: "alias",
				})
			case personRelationshipOrContextDescriptionHumanSearchFieldKind, personBodyHumanSearchFieldKind:
				bodyTexts = append(bodyTexts, field.humanSearchFieldText)
			default:
				metadataTexts = append(metadataTexts, field.humanSearchFieldText)
			}
		}
		upserts = append(upserts, &indexcontract.IndexedArchiveRecordUpsert{
			StableRecordReference:          ref,
			ResolvedRecordReference:        ref,
			RecordKind:                     indexcontract.ArchiveRecordKind_ARCHIVE_RECORD_KIND_PERSON,
			ConversationOrThreadIdentifier: PersonRef(person.ID),
			Title:                          person.Name,
			BodyText:                       strings.TrimSpace(strings.Join(bodyTexts, "\n")),
			MetadataText:                   strings.Join(metadataTexts, " "),
			Participants:                   participants,
		})
	}
	return emit(&indexcontract.ArchiveIndexChangeBatch{
		Upserts:                     upserts,
		CompleteSnapshotReplacement: true,
		NextOpaqueCursor:            nextCursor,
	})
}
