package trawlkit

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit/mobilelog"
	"github.com/opentrawl/opentrawl/trawlkit/proto/trawl/app"
	"github.com/opentrawl/opentrawl/trawlkit/proto/trawl/identity"
	"github.com/opentrawl/opentrawl/trawlkit/store"
	"github.com/opentrawl/opentrawl/trawlkit/unifiedindex"
)

func indexedPosition(ctx context.Context, index *store.Store, source string, p *identity.MobileLogPosition) (uint64, error) {
	if index == nil {
		return 0, nil
	}
	return unifiedindex.IndexedMobileLogSequence(ctx, index.DB(), source, p)
}

func readMobileLogHeads(ctx context.Context, paths resolvedTrawlerArchivePaths) ([]*identity.MobileLogPosition, error) {
	st, err := store.OpenReadOnly(ctx, paths.TrawlerArchivePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()
	return mobilelog.AppliedPositions(ctx, st.DB())
}

// MobileLogProgress reads the three durable checkpoints independently. Read
// downstream first so concurrent imports cannot make the results go backwards.
func MobileLogProgress(ctx context.Context, root string, source *RegisteredTrawlerIdentity, stream mobilelog.Stream) (*app.MobileLogProgress, error) {
	paths, err := resolveTrawlerArchivePaths(root, source)
	if err != nil {
		return nil, err
	}
	if !stream.Valid() {
		return nil, mobilelog.ErrInvalidPosition
	}
	index, err := unifiedindex.OpenUnifiedIndexReadOnly(ctx, paths.StateRoot, false)
	if err != nil {
		return nil, err
	}
	if index != nil {
		defer func() { _ = index.Close() }()
	}
	p := &identity.MobileLogPosition{WriterId: stream.WriterID, Historical: stream.Historical}
	progress := &app.MobileLogProgress{WriterId: stream.WriterID, Historical: stream.Historical}
	progress.Indexed, err = indexedPosition(ctx, index, RegisteredTrawlerIdentityText(source), p)
	if err != nil {
		return nil, err
	}
	heads, err := readMobileLogHeads(ctx, paths)
	if err != nil {
		return nil, err
	}
	for _, head := range heads {
		if head.WriterId == p.WriterId && head.Historical == p.Historical {
			progress.Applied = head.SequenceNumber
			break
		}
	}
	progress.Received, err = stream.ReceivedThrough(filepath.Join(paths.Base, "imports"), progress.Applied)
	return progress, err
}

// MobileLogNeedsReplay covers both crash windows: receipt before source commit,
// and source commit before index commit. Applied directories are never scanned.
func MobileLogNeedsReplay(ctx context.Context, root string, source *RegisteredTrawlerIdentity) (bool, error) {
	paths, err := resolveTrawlerArchivePaths(root, source)
	if err != nil {
		return false, err
	}
	entries, err := os.ReadDir(filepath.Join(paths.Base, "imports"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	for _, entry := range entries {
		if entry.Name() != "applied" && !strings.HasPrefix(entry.Name(), ".") {
			return true, nil
		}
	}
	heads, err := readMobileLogHeads(ctx, paths)
	if err != nil || len(heads) == 0 {
		return false, err
	}
	index, err := unifiedindex.OpenUnifiedIndexReadOnly(ctx, paths.StateRoot, false)
	if err != nil {
		return false, err
	}
	if index != nil {
		defer func() { _ = index.Close() }()
	}
	for _, p := range heads {
		indexed, err := indexedPosition(ctx, index, RegisteredTrawlerIdentityText(source), p)
		if err != nil {
			return false, err
		}
		if indexed < p.SequenceNumber {
			return true, nil
		}
	}
	return false, nil
}
