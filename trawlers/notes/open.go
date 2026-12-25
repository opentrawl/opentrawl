package notes

import (
	"context"
	"errors"
	"strings"

	"github.com/opentrawl/opentrawl/trawlers/notes/internal/archive"
	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/render"
)

func (c *Crawler) loadOpenNote(
	ctx context.Context,
	req *trawlkit.TrawlerCommandExecutionRequest,
	canonicalRecordReference *trawlkit.CanonicalArchiveRecordReference,
) (openedNoteValuesLoadedFromNotesArchive, error) {
	st := archive.UseExisting(req.OpenedTrawlerArchiveStore)
	resolvedRef := trawlkit.CanonicalArchiveRecordReferenceText(canonicalRecordReference)
	note, body, err := resolveOpen(ctx, st, resolvedRef)
	if err != nil {
		return openedNoteValuesLoadedFromNotesArchive{}, noteLookupError(err)
	}
	if body.Title == "" {
		body.Title = note.Title
	}
	return openedNoteValuesLoadedFromNotesArchive{
		canonicalOpenedNoteRecordReference: resolvedRef,
		archivedNote:                       note,
		openedNoteVersionBody:              body,
	}, nil
}

// resolveInputRef turns a displayed globally routable Notes link or local short ref
// into its canonical record reference.
// Apple note IDs are uppercase UUIDs and never look like short refs, so they
// pass through unchanged. A local short-ref-shaped input that matches nothing
// in the index also passes through so ResolveNote can try it as a title prefix.
// A match resolves as a short ref, so short refs take precedence over title
// prefixes that happen to share their shape.
func resolveInputRef(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest, ref string) (string, error) {
	ref, inputWasGloballyRoutableTrawlLinkForNotes, err := trawlkit.ReplaceGloballyRoutableTrawlLinkWithLocalShortReferenceForSelectedTrawlerOrKeepFreeFormArgument(
		ref,
		archive.AppID,
	)
	if err != nil {
		return "", err
	}
	if !trawlkit.ValidShortRef(ref) {
		return ref, nil
	}
	matches, err := req.ResolveShortReference(ctx, trawlkit.NewLocalTrawlerShortReference(ref))
	if errors.Is(err, trawlkit.ErrUnknownShortRef) {
		if inputWasGloballyRoutableTrawlLinkForNotes {
			return "", noteLookupError(archive.ErrNoteNotFound)
		}
		return ref, nil
	}
	if err != nil {
		return "", err
	}
	return trawlkit.CanonicalArchiveRecordReferenceText(matches[0]), nil
}

func resolveOpen(ctx context.Context, st *archive.Store, ref string) (archive.Note, archive.VersionBody, error) {
	ref = strings.TrimSpace(ref)
	if noteID, sha, ok := archive.VersionFromRef(ref); ok {
		note, err := st.ResolveNote(ctx, noteID)
		if err != nil {
			return archive.Note{}, archive.VersionBody{}, err
		}
		body, err := st.VersionBody(ctx, note.ID, sha)
		return note, body, err
	}
	note, err := st.ResolveNote(ctx, ref)
	if err != nil {
		return archive.Note{}, archive.VersionBody{}, err
	}
	body, err := st.VersionBody(ctx, note.ID, "")
	return note, body, err
}

func noteLookupError(err error) error {
	switch {
	case errors.Is(err, archive.ErrNoteNotFound):
		return render.NoArchiveRecordMatched(render.ArchiveRecordKindNounNote)
	case errors.Is(err, archive.ErrNoteAmbiguous):
		return render.SeveralArchiveRecordsMatched(render.ArchiveRecordKindNounNote)
	default:
		return err
	}
}
