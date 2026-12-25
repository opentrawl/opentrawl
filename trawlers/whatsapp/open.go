package whatsapp

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/opentrawl/opentrawl/trawlers/whatsapp/internal/store"
	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/render"
)

func (c *Crawler) loadOpenMessage(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
	canonicalRecordReference *trawlkit.CanonicalArchiveRecordReference,
) (openValue, error) {
	st := store.Use(req.OpenedTrawlerArchiveStore)
	messageID := strings.TrimPrefix(trawlkit.CanonicalArchiveRecordReferenceText(canonicalRecordReference), store.MessageRefPrefix)
	target, err := st.MessageByID(ctx, messageID)
	if errors.Is(err, sql.ErrNoRows) {
		return openValue{}, render.NoArchiveRecordHasLink(render.ArchiveRecordKindNounMessage)
	}
	if err != nil {
		return openValue{}, err
	}
	window, err := st.MessageWindow(ctx, target, openWindowEachSide)
	if err != nil {
		return openValue{}, err
	}
	participantIdentities, err := st.ConversationParticipantIdentitiesObservedByTrawlerArchive(
		ctx,
		target.ChatJID,
	)
	if err != nil {
		return openValue{}, err
	}
	return openValue{
		target:  target,
		context: window.Messages,
		participants: conversationParticipantDisplayNamesFromIdentitiesObservedByTrawlerArchive(
			participantIdentities,
		),
		beforeTruncated: window.BeforeTruncated,
		afterTruncated:  window.AfterTruncated,
	}, nil
}
