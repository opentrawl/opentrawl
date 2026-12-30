package semantic

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit/store"
	"github.com/opentrawl/opentrawl/trawlkit/unifiedindex"
)

const (
	chatSessionGapSeconds          = int64(2 * 3600)
	chatSessionMaximumMessages     = 24
	chatSessionMaximumSpanSeconds  = int64(chatSessionMaximumMessages-1) * chatSessionGapSeconds
	chatSessionMaximumChars        = 1800
	singleRecordMaximumChars       = 1600
	embedBatchSizeForIndexBuilder  = 32
	commitBatchSizeForIndexBuilder = 256
)

// SemanticBuildOptions controls one semantic index build.
type SemanticBuildOptions struct {
	Trawlers        []string // Optional trawler identity filter.
	ForceFullRehash bool
}

// SemanticBuildReport summarizes one completed semantic index build pass.
type SemanticBuildReport struct {
	ModelIdentifier     string
	TotalChunksInIndex  int64
	ChunksNewlyEmbedded int64
	ChunksUnchanged     int64
	ChunksRemoved       int64
	Elapsed             time.Duration
	DatabaseByteCount   uint64
	Trawlers            []SemanticTrawlerCount
}

type sourceRecordForChunking struct {
	trawler          string
	trawlerDisplay   string
	recordKind       string
	sourceRole       string
	canonicalRef     string
	resolvedRef      string
	conversationKey  string
	displayContext   string
	occurredUnix     int64
	hasTimeOfDay     int
	utcOffsetSeconds int
	title            string
	peopleText       string
	bodyText         string
	metaText         string
}

type semanticChunkCandidate struct {
	chunkKey         string
	trawler          string
	trawlerDisplay   string
	recordKind       string
	conversationKey  string
	displayContext   string
	repCanonicalRef  string
	repResolvedRef   string
	occurredUnix     int64
	hasTimeOfDay     int
	utcOffsetSeconds int
	title            string
	peopleText       string
	bodyPreview      string
	embedText        string
	messageCount     int
	sourceRecordHash string
	memberRefs       []string
}

type semanticTrawlerSyncState struct {
	trawler              string
	indexOrigin          string
	syncedChangeRevision unifiedindex.UnifiedIndexChangeRevision
	syncedWindowSeconds  int64
}

type semanticChunkRecordSelection int

const (
	semanticChunkRecordSelectionAll semanticChunkRecordSelection = iota
	semanticChunkRecordSelectionSessionOnly
	semanticChunkRecordSelectionDocumentOnly
)

type semanticBuildPlan struct {
	toEmbed          []semanticChunkCandidate
	embedKeySet      map[string]struct{}
	staleKeys        []string
	staleKeySet      map[string]struct{}
	removedTrawlers  []string
	removedChunkCnt  int64
	unchanged        int64
	syncStateUpdates []semanticTrawlerSyncState
}

func (p *semanticBuildPlan) addToEmbed(candidate semanticChunkCandidate) {
	if candidate.chunkKey == "" {
		return
	}
	if p.embedKeySet == nil {
		p.embedKeySet = make(map[string]struct{})
	}
	if _, exists := p.embedKeySet[candidate.chunkKey]; exists {
		return
	}
	p.embedKeySet[candidate.chunkKey] = struct{}{}
	p.toEmbed = append(p.toEmbed, candidate)
}

func (p *semanticBuildPlan) addStaleKey(key string) bool {
	if key == "" {
		return false
	}
	if _, plannedEmbed := p.embedKeySet[key]; plannedEmbed {
		return false
	}
	if p.staleKeySet == nil {
		p.staleKeySet = make(map[string]struct{})
	}
	if _, exists := p.staleKeySet[key]; exists {
		return false
	}
	p.staleKeySet[key] = struct{}{}
	p.staleKeys = append(p.staleKeys, key)
	return true
}

// BuildOrUpdateSemanticIndex reads observed source records exclusively from
// <stateRoot>/index.db, forms 2-hour chat sessions and document chunks, embeds
// only new or changed chunks through the native Swift/MLX helper, and commits
// the disposable results into <stateRoot>/semantic.db.
//
// When a trawler has a recorded sync watermark matching index.db's origin,
// window, and snapshot revision, only records and conversations mutated after
// that watermark are scanned instead of the whole archive.
func BuildOrUpdateSemanticIndex(
	ctx context.Context,
	stateRoot string,
	opts SemanticBuildOptions,
) (SemanticBuildReport, error) {
	started := time.Now()
	indexStore, err := unifiedindex.OpenUnifiedIndexReadOnly(ctx, stateRoot, false)
	if err != nil {
		return SemanticBuildReport{}, err
	}
	if indexStore == nil {
		return SemanticBuildReport{}, errors.New("no archive has been indexed yet; run `trawl update` first")
	}
	defer func() { _ = indexStore.Close() }()

	modelDir, err := DownloadedDefaultModelDirectory()
	if err != nil {
		return SemanticBuildReport{}, err
	}

	semanticWriteMutex.Lock()
	defer semanticWriteMutex.Unlock()

	buildLock, err := acquireSemanticIndexBuildLock(ctx, stateRoot)
	if err != nil {
		return SemanticBuildReport{}, err
	}
	defer func() { _ = buildLock.Close() }()

	semStore, err := OpenSemanticIndexReadWrite(ctx, stateRoot)
	if err != nil {
		return SemanticBuildReport{}, err
	}
	defer func() { _ = semStore.Close() }()

	existingMeta, err := readSemanticMetadataMap(ctx, semStore.DB())
	if err != nil {
		return SemanticBuildReport{}, err
	}
	historyWindow, err := parseSemanticHistoryWindowFromMetadata(existingMeta)
	if err != nil {
		return SemanticBuildReport{}, err
	}
	windowSeconds := int64(historyWindow / time.Second)
	cutoffUnix := int64(0)
	if historyWindow > 0 {
		cutoffUnix = time.Now().Add(-historyWindow).Unix()
	}

	explicitTrawlerFilter := len(opts.Trawlers) > 0
	requestedTrawlers := normalizeSemanticTrawlerIdentities(opts.Trawlers)

	existingTrawlers, existingTotalChunks, err := readSemanticTrawlerCounts(ctx, semStore.DB())
	if err != nil {
		return SemanticBuildReport{}, err
	}
	modelChanged := semanticModelOrSchemaChanged(existingMeta)
	var rebuildPreservedTrawlers []string
	switch {
	case modelChanged:
		// If semantic.db already holds indexed trawlers, clearing incompatible
		// vectors must rebuild those trawlers too so a scoped update or mobile
		// ingest after an upgrade never wipes unrelated sources. An empty fresh
		// semantic.db preserves the caller's explicit --trawler scope.
		if existingTotalChunks > 0 {
			rebuildPreservedTrawlers = make([]string, 0, len(existingTrawlers))
			for _, row := range existingTrawlers {
				if row.TrawlerIdentity != "" && row.TrawlerIdentity != "money" {
					rebuildPreservedTrawlers = append(rebuildPreservedTrawlers, row.TrawlerIdentity)
				}
			}
		}
		err = clearSemanticChunks(ctx, semStore, nil)
	case opts.ForceFullRehash && (!explicitTrawlerFilter || len(requestedTrawlers) > 0):
		err = clearSemanticChunks(ctx, semStore, requestedTrawlers)
	}
	if err != nil {
		return SemanticBuildReport{}, err
	}

	if explicitTrawlerFilter && len(requestedTrawlers) == 0 && !modelChanged {
		return buildSemanticReportFromOpenStore(ctx, stateRoot, semStore, existingMeta, 0, 0, 0, started, false)
	}

	plan, err := planSemanticIndexChanges(
		ctx,
		indexStore.DB(),
		semStore.DB(),
		explicitTrawlerFilter,
		requestedTrawlers,
		rebuildPreservedTrawlers,
		windowSeconds,
		cutoffUnix,
		modelChanged,
		opts.ForceFullRehash,
	)
	if err != nil {
		return SemanticBuildReport{}, err
	}
	_ = indexStore.Close()

	chunksMutated := modelChanged || opts.ForceFullRehash ||
		len(plan.toEmbed) > 0 || len(plan.staleKeys) > 0 || len(plan.removedTrawlers) > 0
	metaMissing := existingMeta["model_identifier"] != DefaultSemanticEmbeddingModelIdentifier ||
		existingMeta["chunker_schema"] != DefaultSemanticChunkerSchemaName ||
		existingMeta["embedding_dimensions"] != strconv.Itoa(DefaultSemanticEmbeddingDimensions) ||
		existingMeta["updated_at_utc"] == ""
	dbMutated := chunksMutated || len(plan.syncStateUpdates) > 0 || metaMissing

	if !dbMutated {
		return buildSemanticReportFromOpenStore(
			ctx,
			stateRoot,
			semStore,
			existingMeta,
			0,
			plan.unchanged,
			0,
			started,
			false,
		)
	}

	// Embed newest chunks first and commit in checkpoints so recent history
	// becomes searchable within seconds and an interrupted backfill resumes
	// without losing prior work.
	sort.Slice(plan.toEmbed, func(i, j int) bool {
		if plan.toEmbed[i].occurredUnix != plan.toEmbed[j].occurredUnix {
			return plan.toEmbed[i].occurredUnix > plan.toEmbed[j].occurredUnix
		}
		return plan.toEmbed[i].chunkKey < plan.toEmbed[j].chunkKey
	})

	helper := NewSemanticHelperClient(stateRoot)
	pendingCandidates := make([]semanticChunkCandidate, 0, commitBatchSizeForIndexBuilder)
	pendingVectors := make([][]byte, 0, commitBatchSizeForIndexBuilder)
	for start := 0; start < len(plan.toEmbed); start += embedBatchSizeForIndexBuilder {
		end := min(start+embedBatchSizeForIndexBuilder, len(plan.toEmbed))
		batchTexts := make([]string, 0, end-start)
		for i := start; i < end; i++ {
			batchTexts = append(batchTexts, plan.toEmbed[i].embedText)
		}
		vecs, _, embedErr := helper.EmbedTexts(
			ctx,
			modelDir,
			DefaultSemanticEmbeddingModelIdentifier,
			batchTexts,
			DefaultSemanticEmbeddingDimensions,
			DefaultSemanticMaximumInputTokenCount,
			false,
		)
		if embedErr != nil {
			return SemanticBuildReport{}, embedErr
		}
		for i := range vecs {
			pendingCandidates = append(pendingCandidates, plan.toEmbed[start+i])
			pendingVectors = append(pendingVectors, vecs[i])
		}
		if len(pendingCandidates) >= commitBatchSizeForIndexBuilder {
			if err := commitSemanticChunkChanges(
				ctx,
				semStore.DB(),
				pendingCandidates,
				pendingVectors,
				nil,
				nil,
				nil,
				true,
			); err != nil {
				return SemanticBuildReport{}, err
			}
			pendingCandidates = pendingCandidates[:0]
			pendingVectors = pendingVectors[:0]
		}
	}

	if err := commitSemanticChunkChanges(
		ctx,
		semStore.DB(),
		pendingCandidates,
		pendingVectors,
		plan.staleKeys,
		plan.removedTrawlers,
		plan.syncStateUpdates,
		chunksMutated || existingMeta["updated_at_utc"] == "",
	); err != nil {
		return SemanticBuildReport{}, err
	}

	totalRemoved := int64(len(plan.staleKeys)) + plan.removedChunkCnt
	return buildSemanticReportFromOpenStore(
		ctx,
		stateRoot,
		semStore,
		existingMeta,
		int64(len(plan.toEmbed)),
		plan.unchanged,
		totalRemoved,
		started,
		true,
	)
}

func buildSemanticReportFromOpenStore(
	ctx context.Context,
	stateRoot string,
	semStore *store.Store,
	existingMeta map[string]string,
	newlyEmbedded int64,
	unchanged int64,
	removed int64,
	started time.Time,
	forceRebuildVectorCache bool,
) (SemanticBuildReport, error) {
	trawlers, totalChunks, err := readSemanticTrawlerCounts(ctx, semStore.DB())
	if err != nil {
		return SemanticBuildReport{}, err
	}
	if err := semStore.Close(); err != nil {
		return SemanticBuildReport{}, err
	}
	rebuildVectorCache := forceRebuildVectorCache
	if !rebuildVectorCache && totalChunks > 0 {
		rebuildVectorCache = true
		if stamp, stampErr := readSemanticDatabaseFileStamp(stateRoot); stampErr == nil {
			if cache, ok := openValidatedSemanticVectorCache(
				ResolveSemanticVectorCachePath(stateRoot),
				stamp,
				existingMeta["updated_at_utc"],
				DefaultSemanticEmbeddingDimensions,
			); ok {
				_ = cache.Close()
				rebuildVectorCache = false
			}
		}
	}
	if rebuildVectorCache && totalChunks > 0 {
		_ = RebuildSemanticVectorCache(ctx, stateRoot)
	} else if rebuildVectorCache && totalChunks == 0 {
		_ = removeSemanticVectorCacheFiles(stateRoot)
	}

	var dbByteCount uint64
	if info, statErr := os.Stat(ResolveSemanticDatabasePath(stateRoot)); statErr == nil {
		dbByteCount = uint64(info.Size())
	}
	modelID := DefaultSemanticEmbeddingModelIdentifier
	if v := existingMeta["model_identifier"]; v != "" && !forceRebuildVectorCache {
		modelID = v
	}
	return SemanticBuildReport{
		ModelIdentifier:     modelID,
		TotalChunksInIndex:  totalChunks,
		ChunksNewlyEmbedded: newlyEmbedded,
		ChunksUnchanged:     unchanged,
		ChunksRemoved:       removed,
		Elapsed:             time.Since(started),
		DatabaseByteCount:   dbByteCount,
		Trawlers:            trawlers,
	}, nil
}

func normalizeSemanticTrawlerIdentities(raw []string) []string {
	if len(raw) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, value := range raw {
		normalized := strings.ToLower(strings.TrimSpace(value))
		if normalized == "" || normalized == "money" {
			continue
		}
		if _, exists := seen[normalized]; exists {
			continue
		}
		seen[normalized] = struct{}{}
		out = append(out, normalized)
	}
	sort.Strings(out)
	return out
}

func semanticModelOrSchemaChanged(meta map[string]string) bool {
	return meta["model_identifier"] != DefaultSemanticEmbeddingModelIdentifier ||
		meta["chunker_schema"] != DefaultSemanticChunkerSchemaName ||
		meta["embedding_dimensions"] != strconv.Itoa(DefaultSemanticEmbeddingDimensions)
}

// TrawlersNeedingSemanticSync inspects index.db and semantic.db read-only and
// returns the subset of candidateTrawlers whose semantic sync watermark lags
// behind index.db (for example after a receiver restarts between keyword
// indexing and background semantic embedding).
func TrawlersNeedingSemanticSync(
	ctx context.Context,
	stateRoot string,
	candidateTrawlers []string,
) ([]string, error) {
	candidates := normalizeSemanticTrawlerIdentities(candidateTrawlers)
	if len(candidates) == 0 {
		return nil, nil
	}
	ready, err := IsSemanticSearchEnabledAndReady(ctx, stateRoot)
	if err != nil || !ready {
		return nil, err
	}
	indexStore, err := unifiedindex.OpenUnifiedIndexReadOnly(ctx, stateRoot, false)
	if err != nil || indexStore == nil {
		return nil, err
	}
	defer func() { _ = indexStore.Close() }()

	semStore, err := OpenSemanticIndexReadOnly(ctx, stateRoot)
	if err != nil || semStore == nil {
		return nil, err
	}
	defer func() { _ = semStore.Close() }()

	semMeta, err := readSemanticMetadataMap(ctx, semStore.DB())
	if err != nil {
		return nil, err
	}
	historyWindow, err := parseSemanticHistoryWindowFromMetadata(semMeta)
	if err != nil {
		return nil, err
	}
	windowSeconds := int64(historyWindow / time.Second)
	modelChanged := semanticModelOrSchemaChanged(semMeta)

	indexTx, err := indexStore.DB().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() { _ = indexTx.Rollback() }()

	indexOrigin, err := unifiedindex.ReadUnifiedIndexChangeOrigin(ctx, indexTx)
	if err != nil {
		return nil, err
	}
	changeStates, err := unifiedindex.ReadUnifiedIndexTrawlerChangeStates(ctx, indexTx, candidates)
	if err != nil {
		return nil, err
	}
	syncStates, err := readSemanticTrawlerSyncStates(ctx, semStore.DB())
	if err != nil {
		return nil, err
	}

	var lagging []string
	for _, trawler := range candidates {
		changeState := changeStates[trawler]
		syncState, hasSyncState := syncStates[trawler]
		if modelChanged {
			chunkCount, countErr := countSemanticChunksForTrawler(ctx, semStore.DB(), trawler)
			if countErr != nil {
				return nil, countErr
			}
			if hasSyncState || changeState.LatestChangeRevision > 0 || chunkCount > 0 {
				lagging = append(lagging, trawler)
			}
			continue
		}
		if hasSyncState {
			if indexOrigin == "" ||
				syncState.indexOrigin != string(indexOrigin) ||
				syncState.syncedWindowSeconds != windowSeconds ||
				changeState.LastCompleteSnapshotRevision > syncState.syncedChangeRevision ||
				syncState.syncedChangeRevision != changeState.LatestChangeRevision {
				lagging = append(lagging, trawler)
			}
			continue
		}
		if changeState.LatestChangeRevision > 0 {
			lagging = append(lagging, trawler)
			continue
		}
		chunkCount, countErr := countSemanticChunksForTrawler(ctx, semStore.DB(), trawler)
		if countErr != nil {
			return nil, countErr
		}
		if chunkCount > 0 {
			lagging = append(lagging, trawler)
		}
	}
	return lagging, nil
}

func planSemanticIndexChanges(
	ctx context.Context,
	indexDB *sql.DB,
	semDB *sql.DB,
	explicitTrawlerFilter bool,
	requestedTrawlers []string,
	rebuildPreservedTrawlers []string,
	windowSeconds int64,
	cutoffUnix int64,
	modelChanged bool,
	forceFullRehash bool,
) (*semanticBuildPlan, error) {
	indexTx, err := indexDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin read-only snapshot on index.db: %w", err)
	}
	defer func() { _ = indexTx.Rollback() }()

	indexOrigin, err := unifiedindex.ReadUnifiedIndexChangeOrigin(ctx, indexTx)
	if err != nil {
		return nil, err
	}

	targetTrawlers := requestedTrawlers
	plan := &semanticBuildPlan{}
	if !explicitTrawlerFilter {
		targetTrawlers, err = listEligibleIndexTrawlers(ctx, indexTx)
		if err != nil {
			return nil, err
		}
		targetSet := make(map[string]struct{}, len(targetTrawlers))
		for _, trawler := range targetTrawlers {
			targetSet[trawler] = struct{}{}
		}
		removedTrawlers, removedCount, err := findSemanticTrawlersAbsentFromIndex(ctx, semDB, targetSet)
		if err != nil {
			return nil, err
		}
		plan.removedTrawlers = removedTrawlers
		plan.removedChunkCnt = removedCount
	} else if len(rebuildPreservedTrawlers) > 0 {
		eligibleTrawlers, err := listEligibleIndexTrawlers(ctx, indexTx)
		if err != nil {
			return nil, err
		}
		eligibleSet := make(map[string]struct{}, len(eligibleTrawlers))
		for _, trawler := range eligibleTrawlers {
			eligibleSet[trawler] = struct{}{}
		}
		merged := make(map[string]struct{}, len(requestedTrawlers)+len(rebuildPreservedTrawlers))
		for _, trawler := range requestedTrawlers {
			merged[trawler] = struct{}{}
		}
		for _, trawler := range rebuildPreservedTrawlers {
			if _, exists := eligibleSet[trawler]; exists {
				merged[trawler] = struct{}{}
			}
		}
		targetTrawlers = make([]string, 0, len(merged))
		for trawler := range merged {
			targetTrawlers = append(targetTrawlers, trawler)
		}
		sort.Strings(targetTrawlers)
	}

	changeStates, err := unifiedindex.ReadUnifiedIndexTrawlerChangeStates(ctx, indexTx, targetTrawlers)
	if err != nil {
		return nil, err
	}
	syncStates, err := readSemanticTrawlerSyncStates(ctx, semDB)
	if err != nil {
		return nil, err
	}

	for _, trawler := range targetTrawlers {
		changeState := changeStates[trawler]
		syncState, hasSyncState := syncStates[trawler]
		canUseIncremental := !modelChanged && !forceFullRehash &&
			indexOrigin != "" &&
			hasSyncState &&
			syncState.indexOrigin == string(indexOrigin) &&
			syncState.syncedWindowSeconds == windowSeconds &&
			changeState.LastCompleteSnapshotRevision <= syncState.syncedChangeRevision &&
			syncState.syncedChangeRevision <= changeState.LatestChangeRevision

		switch {
		case canUseIncremental && syncState.syncedChangeRevision == changeState.LatestChangeRevision:
			if err := planUnchangedTrawler(ctx, indexTx, semDB, trawler, cutoffUnix, plan); err != nil {
				return nil, err
			}
		case canUseIncremental:
			if err := planIncrementalTrawlerDelta(
				ctx,
				indexTx,
				semDB,
				trawler,
				indexOrigin,
				syncState.syncedChangeRevision,
				changeState.LatestChangeRevision,
				windowSeconds,
				cutoffUnix,
				plan,
			); err != nil {
				return nil, err
			}
		default:
			if err := planFullTrawlerReconciliation(
				ctx,
				indexTx,
				semDB,
				trawler,
				indexOrigin,
				changeState.LatestChangeRevision,
				windowSeconds,
				cutoffUnix,
				plan,
			); err != nil {
				return nil, err
			}
		}
	}

	return plan, nil
}

func listEligibleIndexTrawlers(ctx context.Context, indexTx *sql.Tx) ([]string, error) {
	rows, err := indexTx.QueryContext(
		ctx,
		`select trawler from indexed_trawler_state where trawler <> 'money' order by trawler asc`,
	)
	if err != nil {
		return nil, fmt.Errorf("list indexed trawlers: %w", err)
	}
	var trawlers []string
	for rows.Next() {
		var trawler string
		if scanErr := rows.Scan(&trawler); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		if normalized := strings.ToLower(strings.TrimSpace(trawler)); normalized != "" && normalized != "money" {
			trawlers = append(trawlers, normalized)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(trawlers) > 0 {
		return trawlers, nil
	}
	fallbackRows, err := indexTx.QueryContext(
		ctx,
		`select distinct trawler from indexed_archive_records where trawler <> 'money' order by trawler asc`,
	)
	if err != nil {
		return nil, fmt.Errorf("list indexed archive record trawlers: %w", err)
	}
	defer func() { _ = fallbackRows.Close() }()
	for fallbackRows.Next() {
		var trawler string
		if scanErr := fallbackRows.Scan(&trawler); scanErr != nil {
			return nil, scanErr
		}
		if normalized := strings.ToLower(strings.TrimSpace(trawler)); normalized != "" && normalized != "money" {
			trawlers = append(trawlers, normalized)
		}
	}
	return trawlers, fallbackRows.Err()
}

func findSemanticTrawlersAbsentFromIndex(
	ctx context.Context,
	semDB *sql.DB,
	activeTrawlers map[string]struct{},
) ([]string, int64, error) {
	trawlers, _, err := readSemanticTrawlerCounts(ctx, semDB)
	if err != nil {
		return nil, 0, err
	}
	var (
		removed      []string
		removedCount int64
		seen         = make(map[string]struct{})
	)
	for _, row := range trawlers {
		if _, active := activeTrawlers[row.TrawlerIdentity]; !active {
			removed = append(removed, row.TrawlerIdentity)
			removedCount += row.ChunkCount
			seen[row.TrawlerIdentity] = struct{}{}
		}
	}
	rows, err := semDB.QueryContext(ctx, `select trawler from semantic_trawler_sync_state`)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var trawler string
		if scanErr := rows.Scan(&trawler); scanErr != nil {
			return nil, 0, scanErr
		}
		if _, active := activeTrawlers[trawler]; !active {
			if _, dup := seen[trawler]; !dup {
				removed = append(removed, trawler)
				seen[trawler] = struct{}{}
			}
		}
	}
	return removed, removedCount, rows.Err()
}

func planUnchangedTrawler(
	ctx context.Context,
	indexTx *sql.Tx,
	semDB *sql.DB,
	trawler string,
	cutoffUnix int64,
	plan *semanticBuildPlan,
) error {
	existingCount, err := countSemanticChunksForTrawler(ctx, semDB, trawler)
	if err != nil {
		return err
	}
	if cutoffUnix <= 0 || trawler == "notes" {
		plan.unchanged += existingCount
		return nil
	}

	dirtyConversationSet := make(map[string]struct{})
	spanningConversations, err := findCutoffSpanningSessionConversations(
		ctx,
		indexTx,
		semDB,
		trawler,
		cutoffUnix,
		dirtyConversationSet,
	)
	if err != nil {
		return err
	}
	for _, convKey := range spanningConversations {
		dirtyConversationSet[convKey] = struct{}{}
	}

	checkedExisting, deltaMatched, err := diffDirtyConversations(
		ctx,
		indexTx,
		semDB,
		trawler,
		dirtyConversationSet,
		cutoffUnix,
		plan,
	)
	if err != nil {
		return err
	}
	expiredCount, err := markExpiredChunksStaleForTrawler(ctx, semDB, trawler, cutoffUnix, plan)
	if err != nil {
		return err
	}
	checkedExisting += expiredCount

	if existingCount > checkedExisting {
		plan.unchanged += existingCount - checkedExisting
	}
	plan.unchanged += deltaMatched
	return nil
}

func planIncrementalTrawlerDelta(
	ctx context.Context,
	indexTx *sql.Tx,
	semDB *sql.DB,
	trawler string,
	indexOrigin unifiedindex.UnifiedIndexChangeOrigin,
	afterRevision unifiedindex.UnifiedIndexChangeRevision,
	throughRevision unifiedindex.UnifiedIndexChangeRevision,
	windowSeconds int64,
	cutoffUnix int64,
	plan *semanticBuildPlan,
) error {
	existingCount, err := countSemanticChunksForTrawler(ctx, semDB, trawler)
	if err != nil {
		return err
	}
	changes, err := unifiedindex.ReadUnifiedIndexRecordChangesAfterRevision(
		ctx,
		indexTx,
		trawler,
		afterRevision,
		throughRevision,
	)
	if err != nil {
		return err
	}

	dirtyConversationSet := make(map[string]struct{})
	dirtyDocRefSet := make(map[string]struct{})
	dirtyDocRefs := make([]string, 0, len(changes))
	for _, change := range changes {
		if isSessionChunkedTrawlerRecord(trawler, change.RecordKind) {
			dirtyConversationSet[change.ConversationKey] = struct{}{}
			continue
		}
		if _, seen := dirtyDocRefSet[change.CanonicalRecordReference]; !seen {
			dirtyDocRefSet[change.CanonicalRecordReference] = struct{}{}
			dirtyDocRefs = append(dirtyDocRefs, change.CanonicalRecordReference)
		}
	}

	if cutoffUnix > 0 && trawler != "notes" {
		spanningConversations, err := findCutoffSpanningSessionConversations(
			ctx,
			indexTx,
			semDB,
			trawler,
			cutoffUnix,
			dirtyConversationSet,
		)
		if err != nil {
			return err
		}
		for _, convKey := range spanningConversations {
			dirtyConversationSet[convKey] = struct{}{}
		}
	}

	checkedExisting, deltaMatched, err := diffDirtyConversations(
		ctx,
		indexTx,
		semDB,
		trawler,
		dirtyConversationSet,
		cutoffUnix,
		plan,
	)
	if err != nil {
		return err
	}

	if len(dirtyDocRefs) > 0 {
		docChecked, docMatched, err := diffChangedDocumentRecords(ctx, indexTx, semDB, trawler, dirtyDocRefs, cutoffUnix, plan)
		if err != nil {
			return err
		}
		checkedExisting += docChecked
		deltaMatched += docMatched
	}

	if cutoffUnix > 0 && trawler != "notes" {
		expiredCount, err := markExpiredChunksStaleForTrawler(ctx, semDB, trawler, cutoffUnix, plan)
		if err != nil {
			return err
		}
		checkedExisting += expiredCount
	}

	if existingCount > checkedExisting {
		plan.unchanged += existingCount - checkedExisting
	}
	plan.unchanged += deltaMatched
	plan.syncStateUpdates = append(plan.syncStateUpdates, semanticTrawlerSyncState{
		trawler:              trawler,
		indexOrigin:          string(indexOrigin),
		syncedChangeRevision: throughRevision,
		syncedWindowSeconds:  windowSeconds,
	})
	return nil
}

func diffDirtyConversations(
	ctx context.Context,
	indexTx *sql.Tx,
	semDB *sql.DB,
	trawler string,
	dirtyConversationSet map[string]struct{},
	cutoffUnix int64,
	plan *semanticBuildPlan,
) (checkedExisting int64, matched int64, err error) {
	if len(dirtyConversationSet) == 0 {
		return 0, 0, nil
	}
	dirtyConversations := make([]string, 0, len(dirtyConversationSet))
	for convKey := range dirtyConversationSet {
		dirtyConversations = append(dirtyConversations, convKey)
	}
	sort.Strings(dirtyConversations)
	for _, convKey := range dirtyConversations {
		convHashes, loadErr := loadExistingSessionChunkHashesForConversation(ctx, semDB, trawler, convKey)
		if loadErr != nil {
			return checkedExisting, matched, loadErr
		}
		checkedExisting += int64(len(convHashes))
		convMatched, diffErr := streamAndDiffConversationChunks(ctx, indexTx, trawler, convKey, cutoffUnix, convHashes, plan)
		if diffErr != nil {
			return checkedExisting, matched, diffErr
		}
		matched += convMatched
		for staleKey := range convHashes {
			plan.addStaleKey(staleKey)
		}
	}
	return checkedExisting, matched, nil
}

func markExpiredChunksStaleForTrawler(
	ctx context.Context,
	semDB *sql.DB,
	trawler string,
	cutoffUnix int64,
	plan *semanticBuildPlan,
) (int64, error) {
	expiredKeys, err := listExpiredChunkKeysForTrawler(ctx, semDB, trawler, cutoffUnix)
	if err != nil {
		return 0, err
	}
	var marked int64
	for _, key := range expiredKeys {
		if plan.addStaleKey(key) {
			marked++
		}
	}
	return marked, nil
}

type cutoffBoundarySessionChunk struct {
	chunkID         int64
	conversationKey string
}

// findCutoffSpanningSessionConversations returns conversations with a
// multi-message session chunk whose final message is still inside the rolling
// window (occurred_unix >= cutoffUnix) while at least one earlier member record
// has aged past cutoffUnix.
func findCutoffSpanningSessionConversations(
	ctx context.Context,
	indexTx *sql.Tx,
	semDB *sql.DB,
	trawler string,
	cutoffUnix int64,
	alreadyDirty map[string]struct{},
) ([]string, error) {
	rows, err := semDB.QueryContext(
		ctx,
		`select chunk_id, conversation_key
		 from semantic_chunks
		 where trawler = ?
		   and occurred_unix >= ?
		   and occurred_unix <= ?
		   and message_count > 1
		   and chunk_key like 'session:%'`,
		trawler,
		cutoffUnix,
		cutoffUnix+chatSessionMaximumSpanSeconds,
	)
	if err != nil {
		return nil, err
	}
	var candidates []cutoffBoundarySessionChunk
	for rows.Next() {
		var candidate cutoffBoundarySessionChunk
		if scanErr := rows.Scan(&candidate.chunkID, &candidate.conversationKey); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		if _, dirty := alreadyDirty[candidate.conversationKey]; dirty {
			continue
		}
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	spanningSet := make(map[string]struct{})
	var spanningConversations []string
	for _, candidate := range candidates {
		if _, found := spanningSet[candidate.conversationKey]; found {
			continue
		}
		memberRefs, err := readSemanticChunkMemberReferences(ctx, semDB, candidate.chunkID)
		if err != nil {
			return nil, err
		}
		if len(memberRefs) == 0 {
			continue
		}
		hasExpiredMember, err := sessionChunkHasMemberOutsideCutoff(ctx, indexTx, trawler, memberRefs, cutoffUnix)
		if err != nil {
			return nil, err
		}
		if hasExpiredMember {
			spanningSet[candidate.conversationKey] = struct{}{}
			spanningConversations = append(spanningConversations, candidate.conversationKey)
		}
	}
	return spanningConversations, nil
}

func readSemanticChunkMemberReferences(ctx context.Context, semDB *sql.DB, chunkID int64) ([]string, error) {
	rows, err := semDB.QueryContext(
		ctx,
		`select distinct canonical_ref from semantic_chunk_members where chunk_id = ?`,
		chunkID,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var refs []string
	for rows.Next() {
		var ref string
		if err := rows.Scan(&ref); err != nil {
			return nil, err
		}
		refs = append(refs, ref)
	}
	return refs, rows.Err()
}

func sessionChunkHasMemberOutsideCutoff(
	ctx context.Context,
	indexTx *sql.Tx,
	trawler string,
	memberRefs []string,
	cutoffUnix int64,
) (bool, error) {
	const batchSize = 450
	for start := 0; start < len(memberRefs); start += batchSize {
		end := min(start+batchSize, len(memberRefs))
		batch := memberRefs[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(batch)), ",")
		args := make([]any, 0, len(batch)+2)
		args = append(args, trawler)
		for _, ref := range batch {
			args = append(args, ref)
		}
		args = append(args, cutoffUnix)
		var eligibleCount int
		if err := indexTx.QueryRowContext(
			ctx,
			`select count(*)
			 from indexed_archive_records
			 where trawler = ?
			   and canonical_ref in (`+placeholders+`)
			   and coalesce(occurred_unix, 0) >= ?`,
			args...,
		).Scan(&eligibleCount); err != nil {
			return false, err
		}
		if eligibleCount < len(batch) {
			return true, nil
		}
	}
	return false, nil
}

func planFullTrawlerReconciliation(
	ctx context.Context,
	indexTx *sql.Tx,
	semDB *sql.DB,
	trawler string,
	indexOrigin unifiedindex.UnifiedIndexChangeOrigin,
	latestRevision unifiedindex.UnifiedIndexChangeRevision,
	windowSeconds int64,
	cutoffUnix int64,
	plan *semanticBuildPlan,
) error {
	existingHashes, err := loadExistingChunkHashesForTrawler(ctx, semDB, trawler)
	if err != nil {
		return err
	}

	needsConversationOrder, err := trawlerHasSessionChunkedRecords(ctx, indexTx, trawler, cutoffUnix)
	if err != nil {
		return err
	}

	whereParts := []string{
		`trawler = ?`,
		`source_role not in ('like', 'other')`,
	}
	args := []any{trawler}
	if cutoffUnix > 0 && trawler != "notes" {
		// cutoffUnix > 0 implies occurred_unix >= cutoffUnix is identical to
		// coalesce(occurred_unix, 0) >= cutoffUnix and lets SQLite seek idx_records_trawler_time.
		whereParts = append(whereParts, `occurred_unix >= ?`)
		args = append(args, cutoffUnix)
	}
	orderClause := ""
	if needsConversationOrder {
		orderClause = ` order by conversation_key, coalesce(occurred_unix, 0) asc, canonical_ref asc`
	}

	matched, err := streamAndDiffIndexQuery(
		ctx,
		indexTx,
		`select trawler, trawler_display_name, record_kind, source_role,
		        canonical_ref, resolved_ref, conversation_key, display_context,
		        coalesce(occurred_unix, 0), has_time_of_day, utc_offset_seconds,
		        title, people_text, body_text, meta_text
		 from indexed_archive_records
		 where `+strings.Join(whereParts, " AND ")+orderClause,
		args,
		semanticChunkRecordSelectionAll,
		existingHashes,
		plan,
	)
	if err != nil {
		return err
	}
	plan.unchanged += matched
	for staleKey := range existingHashes {
		plan.addStaleKey(staleKey)
	}
	if indexOrigin != "" {
		plan.syncStateUpdates = append(plan.syncStateUpdates, semanticTrawlerSyncState{
			trawler:              trawler,
			indexOrigin:          string(indexOrigin),
			syncedChangeRevision: latestRevision,
			syncedWindowSeconds:  windowSeconds,
		})
	}
	return nil
}

func trawlerHasSessionChunkedRecords(ctx context.Context, indexTx *sql.Tx, trawler string, cutoffUnix int64) (bool, error) {
	if isSessionChunkedTrawlerRecord(trawler, "") {
		return true, nil
	}
	query := `select exists (select 1 from indexed_archive_records where trawler = ? and record_kind = 'message')`
	args := []any{trawler}
	if cutoffUnix > 0 && trawler != "notes" {
		query = `select exists (select 1 from indexed_archive_records where trawler = ? and occurred_unix >= ? and record_kind = 'message')`
		args = append(args, cutoffUnix)
	}
	var hasMessages bool
	err := indexTx.QueryRowContext(ctx, query, args...).Scan(&hasMessages)
	return hasMessages, err
}

func streamAndDiffConversationChunks(
	ctx context.Context,
	indexTx *sql.Tx,
	trawler string,
	conversationKey string,
	cutoffUnix int64,
	existingHashes map[string]string,
	plan *semanticBuildPlan,
) (int64, error) {
	whereParts := []string{
		`trawler = ?`,
		`conversation_key = ?`,
		`source_role not in ('like', 'other')`,
	}
	args := []any{trawler, conversationKey}
	if cutoffUnix > 0 && trawler != "notes" {
		whereParts = append(whereParts, `coalesce(occurred_unix, 0) >= ?`)
		args = append(args, cutoffUnix)
	}
	return streamAndDiffIndexQuery(
		ctx,
		indexTx,
		`select trawler, trawler_display_name, record_kind, source_role,
		        canonical_ref, resolved_ref, conversation_key, display_context,
		        coalesce(occurred_unix, 0), has_time_of_day, utc_offset_seconds,
		        title, people_text, body_text, meta_text
		 from indexed_archive_records
		 where `+strings.Join(whereParts, " AND ")+`
		 order by coalesce(occurred_unix, 0) asc, canonical_ref asc`,
		args,
		semanticChunkRecordSelectionSessionOnly,
		existingHashes,
		plan,
	)
}

func diffChangedDocumentRecords(
	ctx context.Context,
	indexTx *sql.Tx,
	semDB *sql.DB,
	trawler string,
	canonicalRefs []string,
	cutoffUnix int64,
	plan *semanticBuildPlan,
) (checkedExisting int64, matched int64, err error) {
	const batchSize = 450
	for start := 0; start < len(canonicalRefs); start += batchSize {
		end := min(start+batchSize, len(canonicalRefs))
		refBatch := canonicalRefs[start:end]

		chunkKeys := make([]string, len(refBatch))
		for i, ref := range refBatch {
			chunkKeys[i] = "doc:" + trawler + ":" + ref
		}
		existingHashes, loadErr := loadExistingChunkHashesByKeys(ctx, semDB, chunkKeys)
		if loadErr != nil {
			return checkedExisting, matched, loadErr
		}
		checkedExisting += int64(len(existingHashes))

		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(refBatch)), ",")
		whereParts := []string{
			`trawler = ?`,
			`canonical_ref in (` + placeholders + `)`,
			`source_role not in ('like', 'other')`,
		}
		args := make([]any, 0, len(refBatch)+2)
		args = append(args, trawler)
		for _, ref := range refBatch {
			args = append(args, ref)
		}
		if cutoffUnix > 0 && trawler != "notes" {
			whereParts = append(whereParts, `coalesce(occurred_unix, 0) >= ?`)
			args = append(args, cutoffUnix)
		}

		batchMatched, diffErr := streamAndDiffIndexQuery(
			ctx,
			indexTx,
			`select trawler, trawler_display_name, record_kind, source_role,
			        canonical_ref, resolved_ref, conversation_key, display_context,
			        coalesce(occurred_unix, 0), has_time_of_day, utc_offset_seconds,
			        title, people_text, body_text, meta_text
			 from indexed_archive_records
			 where `+strings.Join(whereParts, " AND "),
			args,
			semanticChunkRecordSelectionDocumentOnly,
			existingHashes,
			plan,
		)
		if diffErr != nil {
			return checkedExisting, matched, diffErr
		}
		matched += batchMatched
		for staleKey := range existingHashes {
			plan.addStaleKey(staleKey)
		}
	}
	return checkedExisting, matched, nil
}

func streamAndDiffIndexQuery(
	ctx context.Context,
	indexTx *sql.Tx,
	query string,
	args []any,
	selection semanticChunkRecordSelection,
	existingHashes map[string]string,
	plan *semanticBuildPlan,
) (int64, error) {
	rows, err := indexTx.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("read records from index.db for semantic chunking: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var (
		matched       int64
		activeSession []sourceRecordForChunking
	)
	recordCandidate := func(chunk semanticChunkCandidate) {
		prevHash, existed := existingHashes[chunk.chunkKey]
		delete(existingHashes, chunk.chunkKey)
		if existed && prevHash == chunk.sourceRecordHash {
			matched++
			return
		}
		plan.addToEmbed(chunk)
	}
	flushSession := func() {
		if len(activeSession) == 0 {
			return
		}
		if chunk, ok := buildChatSessionChunk(activeSession); ok {
			recordCandidate(chunk)
		}
		activeSession = activeSession[:0]
	}

	for rows.Next() {
		var r sourceRecordForChunking
		if err := rows.Scan(
			&r.trawler, &r.trawlerDisplay, &r.recordKind, &r.sourceRole,
			&r.canonicalRef, &r.resolvedRef, &r.conversationKey, &r.displayContext,
			&r.occurredUnix, &r.hasTimeOfDay, &r.utcOffsetSeconds,
			&r.title, &r.peopleText, &r.bodyText, &r.metaText,
		); err != nil {
			return matched, fmt.Errorf("scan record for semantic chunking: %w", err)
		}
		if isSessionChunkedRecord(r) {
			if selection == semanticChunkRecordSelectionDocumentOnly {
				continue
			}
			if shouldBreakChatSession(activeSession, r) {
				flushSession()
			}
			activeSession = append(activeSession, r)
			continue
		}
		if selection == semanticChunkRecordSelectionSessionOnly {
			continue
		}
		if chunk, ok := buildDocumentChunk(r); ok {
			recordCandidate(chunk)
		}
	}
	flushSession()
	return matched, rows.Err()
}

func isSessionChunkedRecord(r sourceRecordForChunking) bool {
	return isSessionChunkedTrawlerRecord(r.trawler, r.recordKind)
}

func isSessionChunkedTrawlerRecord(trawler, recordKind string) bool {
	if recordKind == "message" {
		return true
	}
	return trawler == "imessage" || trawler == "whatsapp" || trawler == "telegram"
}

func shouldBreakChatSession(session []sourceRecordForChunking, next sourceRecordForChunking) bool {
	if len(session) == 0 {
		return false
	}
	last := session[len(session)-1]
	if last.trawler != next.trawler || last.conversationKey != next.conversationKey {
		return true
	}
	if len(session) >= chatSessionMaximumMessages {
		return true
	}
	if next.occurredUnix-last.occurredUnix > chatSessionGapSeconds {
		return true
	}
	totalChars := 0
	for _, m := range session {
		totalChars += len(m.bodyText)
	}
	return totalChars+len(next.bodyText) > chatSessionMaximumChars
}

func buildChatSessionChunk(messages []sourceRecordForChunking) (semanticChunkCandidate, bool) {
	first := messages[0]
	last := messages[len(messages)-1]
	var lines []string
	memberRefs := make([]string, 0, len(messages))
	peopleSeen := make(map[string]struct{}, 4)
	var peopleList []string
	for _, m := range messages {
		memberRefs = append(memberRefs, m.canonicalRef)
		text := strings.TrimSpace(m.bodyText)
		if text == "" {
			continue
		}
		speaker := strings.TrimSpace(m.peopleText)
		if speaker != "" {
			if _, ok := peopleSeen[speaker]; !ok {
				peopleSeen[speaker] = struct{}{}
				peopleList = append(peopleList, speaker)
			}
			lines = append(lines, speaker+": "+text)
		} else {
			lines = append(lines, text)
		}
	}
	if len(lines) == 0 {
		return semanticChunkCandidate{}, false
	}
	header := firstNonEmptySemantic(last.displayContext, last.trawlerDisplay)
	joined := unifiedindex.TruncateRunes(strings.Join(lines, "\n"), chatSessionMaximumChars)
	embedText := header + "\n" + joined
	preview := unifiedindex.TruncateRunes(strings.Join(lines, " · "), 240)
	chunkKey := fmt.Sprintf("session:%s:%s:%s", first.trawler, first.conversationKey, first.canonicalRef)
	return semanticChunkCandidate{
		chunkKey:         chunkKey,
		trawler:          last.trawler,
		trawlerDisplay:   last.trawlerDisplay,
		recordKind:       last.recordKind,
		conversationKey:  last.conversationKey,
		displayContext:   header,
		repCanonicalRef:  last.canonicalRef,
		repResolvedRef:   last.resolvedRef,
		occurredUnix:     last.occurredUnix,
		hasTimeOfDay:     last.hasTimeOfDay,
		utcOffsetSeconds: last.utcOffsetSeconds,
		title:            header,
		peopleText:       strings.Join(peopleList, ", "),
		bodyPreview:      preview,
		embedText:        embedText,
		messageCount:     len(messages),
		sourceRecordHash: hashChunkInput(chunkKey, embedText, last.occurredUnix),
		memberRefs:       memberRefs,
	}, true
}

func buildDocumentChunk(r sourceRecordForChunking) (semanticChunkCandidate, bool) {
	title := strings.TrimSpace(r.title)
	body := strings.TrimSpace(r.bodyText)
	if title == "" && body == "" {
		return semanticChunkCandidate{}, false
	}
	var parts []string
	if title != "" {
		parts = append(parts, title)
	}
	if p := strings.TrimSpace(r.peopleText); p != "" {
		parts = append(parts, unifiedindex.TruncateRunes(p, 160))
	}
	if body != "" {
		parts = append(parts, unifiedindex.TruncateRunes(body, singleRecordMaximumChars))
	}
	embedText := strings.Join(parts, "\n")
	preview := body
	if preview == "" {
		preview = title
	}
	chunkKey := "doc:" + r.trawler + ":" + r.canonicalRef
	return semanticChunkCandidate{
		chunkKey:         chunkKey,
		trawler:          r.trawler,
		trawlerDisplay:   r.trawlerDisplay,
		recordKind:       r.recordKind,
		conversationKey:  r.conversationKey,
		displayContext:   r.displayContext,
		repCanonicalRef:  r.canonicalRef,
		repResolvedRef:   r.resolvedRef,
		occurredUnix:     r.occurredUnix,
		hasTimeOfDay:     r.hasTimeOfDay,
		utcOffsetSeconds: r.utcOffsetSeconds,
		title:            title,
		peopleText:       r.peopleText,
		bodyPreview:      unifiedindex.TruncateRunes(preview, 240),
		embedText:        embedText,
		messageCount:     1,
		sourceRecordHash: hashChunkInput(chunkKey, embedText, r.occurredUnix),
		memberRefs:       []string{r.canonicalRef},
	}, true
}

func hashChunkInput(chunkKey, embedText string, occurredUnix int64) string {
	h := sha256.New()
	_, _ = h.Write([]byte(chunkKey))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strconv.FormatInt(occurredUnix, 10)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(embedText))
	return hex.EncodeToString(h.Sum(nil))
}

func firstNonEmptySemantic(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

// clearSemanticChunks deletes the chunks and sync watermarks of the given
// trawlers, or of every trawler when none is given.
func clearSemanticChunks(ctx context.Context, semanticStore *store.Store, trawlerIdentities []string) error {
	return semanticStore.WithTx(ctx, func(tx *sql.Tx) error {
		return clearSemanticChunksTx(ctx, tx, trawlerIdentities)
	})
}

func clearSemanticChunksTx(ctx context.Context, tx *sql.Tx, trawlerIdentities []string) error {
	clearedChunksSQL := `select chunk_id from semantic_chunks`
	var syncDeleteSQL string
	args := make([]any, 0, len(trawlerIdentities))
	if len(trawlerIdentities) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(trawlerIdentities)), ",")
		clearedChunksSQL += ` where trawler in (` + placeholders + `)`
		syncDeleteSQL = `delete from semantic_trawler_sync_state where trawler in (` + placeholders + `)`
		for _, trawlerIdentity := range trawlerIdentities {
			args = append(args, strings.ToLower(strings.TrimSpace(trawlerIdentity)))
		}
	} else {
		syncDeleteSQL = `delete from semantic_trawler_sync_state`
	}
	if _, err := tx.ExecContext(ctx, `delete from semantic_chunk_members where chunk_id in (`+clearedChunksSQL+`)`, args...); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `delete from semantic_chunks where chunk_id in (`+clearedChunksSQL+`)`, args...); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, syncDeleteSQL, args...)
	return err
}

func readSemanticTrawlerSyncStates(ctx context.Context, db *sql.DB) (map[string]semanticTrawlerSyncState, error) {
	var exists bool
	if err := db.QueryRowContext(
		ctx,
		`select exists (select 1 from sqlite_schema where name = 'semantic_trawler_sync_state')`,
	).Scan(&exists); err != nil {
		return nil, err
	}
	out := make(map[string]semanticTrawlerSyncState, 16)
	if !exists {
		return out, nil
	}
	rows, err := db.QueryContext(
		ctx,
		`select trawler, index_origin, synced_change_revision, synced_window_seconds from semantic_trawler_sync_state`,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var row semanticTrawlerSyncState
		if err := rows.Scan(&row.trawler, &row.indexOrigin, &row.syncedChangeRevision, &row.syncedWindowSeconds); err != nil {
			return nil, err
		}
		out[row.trawler] = row
	}
	return out, rows.Err()
}

func countSemanticChunksForTrawler(ctx context.Context, db *sql.DB, trawler string) (int64, error) {
	var count int64
	err := db.QueryRowContext(ctx, `select count(*) from semantic_chunks where trawler = ?`, trawler).Scan(&count)
	return count, err
}

func listExpiredChunkKeysForTrawler(ctx context.Context, db *sql.DB, trawler string, cutoffUnix int64) ([]string, error) {
	rows, err := db.QueryContext(
		ctx,
		`select chunk_key from semantic_chunks where trawler = ? and occurred_unix < ?`,
		trawler,
		cutoffUnix,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

func loadExistingChunkHashesForTrawler(ctx context.Context, db *sql.DB, trawler string) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, `select chunk_key, source_record_hash from semantic_chunks where trawler = ?`, trawler)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanChunkHashMap(rows)
}

func loadExistingSessionChunkHashesForConversation(ctx context.Context, db *sql.DB, trawler, conversationKey string) (map[string]string, error) {
	rows, err := db.QueryContext(
		ctx,
		`select chunk_key, source_record_hash from semantic_chunks where trawler = ? and conversation_key = ?`,
		trawler,
		conversationKey,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]string)
	for rows.Next() {
		var key, hash string
		if err := rows.Scan(&key, &hash); err != nil {
			return nil, err
		}
		if strings.HasPrefix(key, "session:") {
			out[key] = hash
		}
	}
	return out, rows.Err()
}

func loadExistingChunkHashesByKeys(ctx context.Context, db *sql.DB, chunkKeys []string) (map[string]string, error) {
	if len(chunkKeys) == 0 {
		return make(map[string]string), nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunkKeys)), ",")
	args := make([]any, 0, len(chunkKeys))
	for _, key := range chunkKeys {
		args = append(args, key)
	}
	rows, err := db.QueryContext(
		ctx,
		`select chunk_key, source_record_hash from semantic_chunks where chunk_key in (`+placeholders+`)`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanChunkHashMap(rows)
}

func scanChunkHashMap(rows *sql.Rows) (map[string]string, error) {
	out := make(map[string]string)
	for rows.Next() {
		var key, hash string
		if err := rows.Scan(&key, &hash); err != nil {
			return nil, err
		}
		out[key] = hash
	}
	return out, rows.Err()
}

func commitSemanticChunkChanges(
	ctx context.Context,
	db *sql.DB,
	upserts []semanticChunkCandidate,
	vectors [][]byte,
	staleKeys []string,
	removedTrawlers []string,
	syncStateUpdates []semanticTrawlerSyncState,
	updateTimestamp bool,
) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if len(removedTrawlers) > 0 {
		if err := clearSemanticChunksTx(ctx, tx, removedTrawlers); err != nil {
			return err
		}
	}
	if len(staleKeys) > 0 {
		if err := deleteStaleChunksTx(ctx, tx, staleKeys); err != nil {
			return err
		}
	}
	if len(upserts) > 0 {
		if err := upsertChunksTx(ctx, tx, upserts, vectors); err != nil {
			return err
		}
	}
	for _, syncState := range syncStateUpdates {
		if _, err := tx.ExecContext(ctx, `
			insert into semantic_trawler_sync_state(trawler, index_origin, synced_change_revision, synced_window_seconds)
			values (?, ?, ?, ?)
			on conflict(trawler) do update set
				index_origin = excluded.index_origin,
				synced_change_revision = excluded.synced_change_revision,
				synced_window_seconds = excluded.synced_window_seconds
		`, syncState.trawler, syncState.indexOrigin, syncState.syncedChangeRevision, syncState.syncedWindowSeconds); err != nil {
			return err
		}
	}

	metaPairs := [][2]string{
		{"model_identifier", DefaultSemanticEmbeddingModelIdentifier},
		{"chunker_schema", DefaultSemanticChunkerSchemaName},
		{"embedding_dimensions", strconv.Itoa(DefaultSemanticEmbeddingDimensions)},
	}
	if updateTimestamp {
		metaPairs = append(metaPairs, [2]string{"updated_at_utc", time.Now().UTC().Format(time.RFC3339)})
	}
	for _, pair := range metaPairs {
		if _, err := tx.ExecContext(ctx, `
			insert into semantic_metadata(key, value) values (?, ?)
			on conflict(key) do update set value = excluded.value
		`, pair[0], pair[1]); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func deleteStaleChunksTx(ctx context.Context, tx *sql.Tx, staleKeys []string) error {
	for start := 0; start < len(staleKeys); start += 450 {
		end := min(start+450, len(staleKeys))
		chunk := staleKeys[start:end]
		ph := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, 0, len(chunk))
		for _, k := range chunk {
			args = append(args, k)
		}
		if _, err := tx.ExecContext(ctx, `
			delete from semantic_chunk_members
			where chunk_id in (select chunk_id from semantic_chunks where chunk_key in (`+ph+`))
		`, args...); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `delete from semantic_chunks where chunk_key in (`+ph+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

func upsertChunksTx(
	ctx context.Context,
	tx *sql.Tx,
	upserts []semanticChunkCandidate,
	vectors [][]byte,
) error {
	upsertStmt, err := tx.PrepareContext(ctx, `
		insert into semantic_chunks(
			chunk_key, trawler, trawler_display_name, record_kind,
			conversation_key, display_context, representative_canonical_ref, representative_resolved_ref,
			occurred_unix, has_time_of_day, utc_offset_seconds,
			title, people_text, body_preview, message_count, source_record_hash, embedding_int8
		) values (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		on conflict(chunk_key) do update set
			trawler_display_name = excluded.trawler_display_name,
			record_kind = excluded.record_kind,
			conversation_key = excluded.conversation_key,
			display_context = excluded.display_context,
			representative_canonical_ref = excluded.representative_canonical_ref,
			representative_resolved_ref = excluded.representative_resolved_ref,
			occurred_unix = excluded.occurred_unix,
			has_time_of_day = excluded.has_time_of_day,
			utc_offset_seconds = excluded.utc_offset_seconds,
			title = excluded.title,
			people_text = excluded.people_text,
			body_preview = excluded.body_preview,
			message_count = excluded.message_count,
			source_record_hash = excluded.source_record_hash,
			embedding_int8 = excluded.embedding_int8
		returning chunk_id
	`)
	if err != nil {
		return err
	}
	defer func() { _ = upsertStmt.Close() }()

	delMembersStmt, err := tx.PrepareContext(ctx, `delete from semantic_chunk_members where chunk_id = ?`)
	if err != nil {
		return err
	}
	defer func() { _ = delMembersStmt.Close() }()

	insMemberStmt, err := tx.PrepareContext(ctx, `insert into semantic_chunk_members(chunk_id, trawler, canonical_ref) values (?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = insMemberStmt.Close() }()

	for i, c := range upserts {
		var chunkID int64
		if err := upsertStmt.QueryRowContext(
			ctx,
			c.chunkKey, c.trawler, c.trawlerDisplay, c.recordKind,
			c.conversationKey, c.displayContext, c.repCanonicalRef, c.repResolvedRef,
			c.occurredUnix, c.hasTimeOfDay, c.utcOffsetSeconds,
			c.title, c.peopleText, c.bodyPreview, c.messageCount, c.sourceRecordHash, vectors[i],
		).Scan(&chunkID); err != nil {
			return err
		}
		if _, err := delMembersStmt.ExecContext(ctx, chunkID); err != nil {
			return err
		}
		for _, ref := range c.memberRefs {
			if _, err := insMemberStmt.ExecContext(ctx, chunkID, c.trawler, ref); err != nil {
				return err
			}
		}
	}
	return nil
}
