package trawlkit

import (
	"context"
	"errors"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit/shortref"
)

var (
	ErrUnknownShortRef                                            = errors.New("unknown short ref")
	ErrAmbiguousShortRef                                          = errors.New("ambiguous short ref")
	ErrLocalConversationShortReferenceDoesNotIdentifyConversation = errors.New("local conversation short reference does not identify a conversation")
)

func (r *TrawlerCommandExecutionRequest) ResolveLocalConversationShortReferenceToProviderNativeConversationIdentifier(
	ctx context.Context,
	localConversationShortReferenceAcceptedBySelectedTrawler *LocalTrawlerShortReference,
	providerNativeConversationRecordReferencePrefix string,
) (string, error) {
	localConversationShortReferenceText :=
		LocalTrawlerShortReferenceText(localConversationShortReferenceAcceptedBySelectedTrawler)
	if localConversationShortReferenceText == "" {
		return "", nil
	}
	if !ValidShortRef(localConversationShortReferenceText) {
		return "", ErrUnknownShortRef
	}
	canonicalRecordReferences, err := r.ResolveShortReference(ctx, localConversationShortReferenceAcceptedBySelectedTrawler)
	if err != nil {
		return "", err
	}
	canonicalConversationRecordReference :=
		CanonicalArchiveRecordReferenceText(canonicalRecordReferences[0])
	if !strings.HasPrefix(canonicalConversationRecordReference, providerNativeConversationRecordReferencePrefix) {
		return "", ErrLocalConversationShortReferenceDoesNotIdentifyConversation
	}
	return strings.TrimPrefix(canonicalConversationRecordReference, providerNativeConversationRecordReferencePrefix), nil
}

func ValidShortRef(alias string) bool {
	return shortref.ValidAlias(strings.TrimSpace(alias))
}

func (r *TrawlerCommandExecutionRequest) shortReferenceDB() shortref.SQLiteDB {
	if r == nil {
		return nil
	}
	if r.coreShortReferenceStore != nil {
		return r.coreShortReferenceStore.DB()
	}
	if r.OpenedTrawlerArchiveStore != nil {
		return r.OpenedTrawlerArchiveStore.DB()
	}
	return nil
}

func (r *TrawlerCommandExecutionRequest) ResolveShortReference(
	ctx context.Context,
	localTrawlerShortReference *LocalTrawlerShortReference,
) ([]*CanonicalArchiveRecordReference, error) {
	alias := LocalTrawlerShortReferenceText(localTrawlerShortReference)
	if !ValidShortRef(alias) {
		return nil, ErrUnknownShortRef
	}
	matches, err := r.lookupShortRef(ctx, alias)
	if err != nil {
		return nil, err
	}
	if len(matches) == 0 && r.replayShortReferences != nil {
		if replayErr := r.replayShortReferences(ctx); replayErr == nil {
			matches, err = r.lookupShortRef(ctx, alias)
			if err != nil {
				return nil, err
			}
		}
	}
	switch len(matches) {
	case 0:
		return nil, ErrUnknownShortRef
	case 1:
		return []*CanonicalArchiveRecordReference{
			NewCanonicalArchiveRecordReference(matches[0]),
		}, nil
	default:
		canonicalArchiveRecordReferences := make(
			[]*CanonicalArchiveRecordReference,
			0,
			len(matches),
		)
		for _, match := range matches {
			canonicalArchiveRecordReferences = append(
				canonicalArchiveRecordReferences,
				NewCanonicalArchiveRecordReference(match),
			)
		}
		return canonicalArchiveRecordReferences, ErrAmbiguousShortRef
	}
}

func (r *TrawlerCommandExecutionRequest) LocalShortReferencesForCanonicalArchiveRecordReferences(
	ctx context.Context,
	refs []*CanonicalArchiveRecordReference,
) ([]CanonicalArchiveRecordReferenceWithLocalTrawlerShortReference, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	if r == nil {
		return nil, errors.New("trawler command request is missing")
	}
	if r.readOnlyShortReferenceCatalog != nil {
		wanted := make(map[string]bool, len(refs))
		for _, ref := range refs {
			wanted[CanonicalArchiveRecordReferenceText(ref)] = true
		}
		var matches []CanonicalArchiveRecordReferenceWithLocalTrawlerShortReference
		for _, entry := range r.readOnlyShortReferenceCatalog {
			if wanted[CanonicalArchiveRecordReferenceText(entry.CanonicalArchiveRecordReference)] {
				matches = append(matches, entry)
			}
		}
		return matches, nil
	}
	db := r.shortReferenceDB()
	if db == nil {
		return nil, errors.New("short reference store is not open")
	}
	canonical := make([]string, 0, len(refs))
	for _, ref := range refs {
		canonicalArchiveRecordReference := CanonicalArchiveRecordReferenceText(ref)
		if canonicalArchiveRecordReference == "" {
			continue
		}
		canonical = append(canonical, canonicalArchiveRecordReference)
	}
	aliases, err := r.readShortRefAliases(ctx, db, canonical)
	if err != nil {
		return nil, err
	}
	if len(aliases) < len(uniqueStrings(canonical)) && r.replayShortReferences != nil {
		if replayErr := r.replayShortReferences(ctx); replayErr == nil {
			aliases, err = r.readShortRefAliases(ctx, db, canonical)
			if err != nil {
				return nil, err
			}
		}
	}
	references := make(
		[]CanonicalArchiveRecordReferenceWithLocalTrawlerShortReference,
		0,
		len(canonical),
	)
	for _, canonicalArchiveRecordReference := range canonical {
		localTrawlerShortReference := strings.TrimSpace(aliases[canonicalArchiveRecordReference])
		if localTrawlerShortReference == "" {
			continue
		}
		references = append(references, CanonicalArchiveRecordReferenceWithLocalTrawlerShortReference{
			CanonicalArchiveRecordReference: NewCanonicalArchiveRecordReference(canonicalArchiveRecordReference),
			LocalTrawlerShortReference:      NewLocalTrawlerShortReference(localTrawlerShortReference),
		})
	}
	return references, nil
}

type CanonicalArchiveRecordReferenceWithLocalTrawlerShortReference struct {
	CanonicalArchiveRecordReference *CanonicalArchiveRecordReference
	LocalTrawlerShortReference      *LocalTrawlerShortReference
}

func readAssignedLocalShortReferencesByCanonicalRecordReference(
	ctx context.Context,
	request *TrawlerCommandExecutionRequest,
	canonicalRecordReferences []*CanonicalArchiveRecordReference,
) ([]CanonicalArchiveRecordReferenceWithLocalTrawlerShortReference, error) {
	if len(canonicalRecordReferences) == 0 {
		return nil, nil
	}
	if request == nil {
		return nil, errors.New("trawler command request is missing")
	}
	return request.LocalShortReferencesForCanonicalArchiveRecordReferences(ctx, canonicalRecordReferences)
}

func LocalTrawlerShortReferenceForCanonicalArchiveRecordReference(
	references []CanonicalArchiveRecordReferenceWithLocalTrawlerShortReference,
	canonicalArchiveRecordReference *CanonicalArchiveRecordReference,
) *LocalTrawlerShortReference {
	wantedCanonicalArchiveRecordReference :=
		CanonicalArchiveRecordReferenceText(canonicalArchiveRecordReference)
	for _, reference := range references {
		if CanonicalArchiveRecordReferenceText(reference.CanonicalArchiveRecordReference) ==
			wantedCanonicalArchiveRecordReference {
			return reference.LocalTrawlerShortReference
		}
	}
	return nil
}

func (r *TrawlerCommandExecutionRequest) SetPreResolvedLocalShortReferences(canonicalReferenceByLocalShortRef map[string]string) {
	if r == nil {
		return
	}
	if len(canonicalReferenceByLocalShortRef) == 0 {
		r.preResolvedLocalShortReferences = nil
		return
	}
	copied := make(map[string]string, len(canonicalReferenceByLocalShortRef))
	for alias, canonical := range canonicalReferenceByLocalShortRef {
		trimmedAlias := strings.TrimSpace(alias)
		trimmedCanonical := strings.TrimSpace(canonical)
		if trimmedAlias != "" && trimmedCanonical != "" {
			copied[trimmedAlias] = trimmedCanonical
		}
	}
	r.preResolvedLocalShortReferences = copied
}

func (r *TrawlerCommandExecutionRequest) lookupShortRef(ctx context.Context, alias string) ([]string, error) {
	if r == nil {
		return nil, errors.New("trawler command request is missing")
	}
	if len(r.preResolvedLocalShortReferences) > 0 {
		if canonical, exact := r.preResolvedLocalShortReferences[alias]; exact {
			return []string{canonical}, nil
		}
		var matches []string
		for preAlias, canonical := range r.preResolvedLocalShortReferences {
			if strings.HasPrefix(preAlias, alias) {
				matches = append(matches, canonical)
			}
		}
		if len(matches) > 0 {
			return matches, nil
		}
		if r.shortReferenceDB() == nil && r.readOnlyShortReferenceCatalog == nil {
			return nil, nil
		}
	}
	if r.readOnlyShortReferenceCatalog != nil {
		var matches []string
		for _, entry := range r.readOnlyShortReferenceCatalog {
			if strings.HasPrefix(LocalTrawlerShortReferenceText(entry.LocalTrawlerShortReference), alias) {
				matches = append(matches, CanonicalArchiveRecordReferenceText(entry.CanonicalArchiveRecordReference))
			}
		}
		return matches, nil
	}
	db := r.shortReferenceDB()
	if db == nil {
		return nil, errors.New("short reference store is not open")
	}
	if r.coreShortReferenceStore != nil && strings.TrimSpace(r.registeredTrawlerIdentityText) != "" {
		return shortref.NewScopedSQLiteIndex(db, r.registeredTrawlerIdentityText).Lookup(ctx, alias)
	}
	return shortref.NewSQLiteIndex(db).Lookup(ctx, alias)
}

func (r *TrawlerCommandExecutionRequest) readShortRefAliases(
	ctx context.Context,
	db shortref.SQLiteDB,
	refs []string,
) (map[string]string, error) {
	refs = uniqueStrings(refs)
	if len(refs) == 0 {
		return nil, nil
	}
	if r.coreShortReferenceStore != nil && strings.TrimSpace(r.registeredTrawlerIdentityText) != "" {
		return shortref.NewScopedSQLiteIndex(db, r.registeredTrawlerIdentityText).Aliases(ctx, refs)
	}
	return shortref.NewSQLiteIndex(db).Aliases(ctx, refs)
}

// BuildReadOnlyShortReferenceCatalog compiles the shared links for a
// source-native archive whose records are read without storing a derived link
// index. Callers may cache the returned immutable slice across requests while
// the archive snapshot is unchanged.
func BuildReadOnlyShortReferenceCatalog(
	canonicalRecordReferences []*CanonicalArchiveRecordReference,
) ([]CanonicalArchiveRecordReferenceWithLocalTrawlerShortReference, error) {
	references := make([]string, 0, len(canonicalRecordReferences))
	for _, reference := range canonicalRecordReferences {
		references = append(references, CanonicalArchiveRecordReferenceText(reference))
	}
	entries, err := shortref.BuildSlice(references)
	if err != nil {
		return nil, err
	}
	catalog := make([]CanonicalArchiveRecordReferenceWithLocalTrawlerShortReference, 0, len(entries))
	for _, entry := range entries {
		catalog = append(catalog, CanonicalArchiveRecordReferenceWithLocalTrawlerShortReference{
			CanonicalArchiveRecordReference: NewCanonicalArchiveRecordReference(entry.FullRef),
			LocalTrawlerShortReference:      NewLocalTrawlerShortReference(entry.Alias),
		})
	}
	return catalog, nil
}

// HasReadOnlyShortReferenceCatalog reports whether a read-only short-reference
// catalog has already been attached to this command request.
func (r *TrawlerCommandExecutionRequest) HasReadOnlyShortReferenceCatalog() bool {
	return r != nil && r.readOnlyShortReferenceCatalog != nil
}

// SetPrecomputedReadOnlyShortReferenceCatalog attaches an immutable catalog
// produced by BuildReadOnlyShortReferenceCatalog without rebuilding it.
func (r *TrawlerCommandExecutionRequest) SetPrecomputedReadOnlyShortReferenceCatalog(
	catalog []CanonicalArchiveRecordReferenceWithLocalTrawlerShortReference,
) {
	if r == nil {
		return
	}
	if catalog == nil {
		r.readOnlyShortReferenceCatalog = []CanonicalArchiveRecordReferenceWithLocalTrawlerShortReference{}
		return
	}
	r.readOnlyShortReferenceCatalog = catalog
}

// SetReadOnlyShortReferenceCatalog builds the shared links for a source-native
// archive whose records are read without storing a derived link index.
func (r *TrawlerCommandExecutionRequest) SetReadOnlyShortReferenceCatalog(canonicalRecordReferences []*CanonicalArchiveRecordReference) error {
	catalog, err := BuildReadOnlyShortReferenceCatalog(canonicalRecordReferences)
	if err != nil {
		return err
	}
	r.SetPrecomputedReadOnlyShortReferenceCatalog(catalog)
	return nil
}
