package gmail

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/mailparse"
	"github.com/opentrawl/opentrawl/trawlkit/output"
	command "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/command"
	presentation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/presentation"
	"github.com/opentrawl/opentrawl/trawlkit/render"
)

// saveAttachments writes one message's attachments from its archived raw
// original into the temporary folder of this user and lists the files.
func (c *Crawler) saveAttachments(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*command.TrawlerCommandResponse, error) {
	link := strings.TrimSpace(req.TrawlerCommandPositionalArguments[0])
	canonicalRecordReference, err := messageReferenceFromLink(ctx, req, link)
	if err != nil {
		return nil, err
	}
	message, err := c.loadOpenMessage(ctx, req, canonicalRecordReference)
	if err != nil {
		return nil, err
	}
	rawEmailMessage, err := mailparse.NewRawEmailOriginalStore(filepath.Dir(req.TrawlerArchivePaths.TrawlerArchivePath)).
		ReadRawEmailOriginal(message.RawEmailOriginalSHA256)
	if err != nil {
		return nil, err
	}
	list := &presentation.TrawlerSpecificCommandListPresentation{ConciseTextShownWhenListIsEmpty: "This message has no attachments."}
	if attachmentFiles := mailparse.ReadEmailAttachmentFiles(rawEmailMessage); len(attachmentFiles) > 0 {
		directoryPath := filepath.Join(os.TempDir(), "opentrawl-"+strings.ReplaceAll(link, ":", "-"))
		fileNames, err := writeAttachmentFiles(directoryPath, attachmentFiles)
		if err != nil {
			return nil, err
		}
		rows := make([]*presentation.TrawlerSpecificCommandListPresentationRow, 0, len(fileNames))
		for _, fileName := range fileNames {
			rows = append(rows, &presentation.TrawlerSpecificCommandListPresentationRow{
				ColumnValuesInDisplayOrder: []*presentation.TrawlerSpecificCommandPresentationValue{
					{TypedValue: &presentation.TrawlerSpecificCommandPresentationValue_Text{Text: fileName}},
				},
			})
		}
		list.ListSummaryHeading = "Saved in:\n" + directoryPath
		list.SectionsInDisplayOrder = []*presentation.TrawlerSpecificCommandListSection{{
			ColumnDisplayNamesInOrder: []string{"file"},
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
	}, nil
}

func writeAttachmentFiles(directoryPath string, attachmentFiles []mailparse.EmailAttachmentFile) ([]string, error) {
	if err := os.MkdirAll(directoryPath, 0o700); err != nil {
		return nil, fmt.Errorf("create attachments directory: %w", err)
	}
	var fileNames []string
	for index, attachmentFile := range attachmentFiles {
		// The sender chose the file name, so only its last path element counts,
		// and two attachments can have the same one.
		senderFileName := filepath.Base("/" + attachmentFile.AttachmentFilename)
		if senderFileName == "/" {
			senderFileName = "attachment"
		}
		fileName := fmt.Sprintf("%d-%s", index+1, senderFileName)
		if err := os.WriteFile(filepath.Join(directoryPath, fileName), attachmentFile.AttachmentBytes, 0o600); err != nil {
			return nil, fmt.Errorf("save attachment: %w", err)
		}
		fileNames = append(fileNames, fileName)
	}
	return fileNames, nil
}

func messageReferenceFromLink(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest, link string) (*trawlkit.CanonicalArchiveRecordReference, error) {
	localShortReference, argumentIsLink, err := trawlkit.ReplaceGloballyRoutableTrawlLinkWithLocalShortReferenceForSelectedTrawlerOrKeepFreeFormArgument(link, appID)
	if err != nil {
		return nil, err
	}
	if !argumentIsLink {
		return nil, output.UsageError{Err: render.LinkIsNotForArchiveRecordKind(render.ArchiveRecordKindNounMessage)}
	}
	references, err := req.ResolveShortReference(ctx, trawlkit.NewLocalTrawlerShortReference(localShortReference))
	switch {
	case errors.Is(err, trawlkit.ErrUnknownShortRef):
		return nil, commandErr("not_found", render.NoArchiveRecordHasLink(render.ArchiveRecordKindNounMessage).Error(), err)
	case errors.Is(err, trawlkit.ErrAmbiguousShortRef):
		return nil, commandErr("ambiguous", render.SeveralArchiveRecordsHaveLink(render.ArchiveRecordKindNounMessage).Error(), err)
	case err != nil:
		return nil, err
	}
	return references[0], nil
}
