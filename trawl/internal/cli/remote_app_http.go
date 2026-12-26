package cli

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	health "github.com/opentrawl/opentrawl/trawlers/health"
	healthcontract "github.com/opentrawl/opentrawl/trawlers/health/proto/trawl/health"
	inbox "github.com/opentrawl/opentrawl/trawlers/inbox"
	inboxcontract "github.com/opentrawl/opentrawl/trawlers/inbox/proto/trawl/inbox"
	location "github.com/opentrawl/opentrawl/trawlers/location"
	locationcontract "github.com/opentrawl/opentrawl/trawlers/location/proto/trawl/location"
	reminders "github.com/opentrawl/opentrawl/trawlers/reminders"
	reminderscontract "github.com/opentrawl/opentrawl/trawlers/reminders/proto/trawl/reminders"
	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/mobilelog"
	app "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/app"
	federation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	open "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/open"
	photo "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/photo"
	presentation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/presentation"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	remoteAppStatusPath           = "/app/status"
	remoteAppSearchPath           = "/app/search"
	remoteAppOpenPath             = "/app/open"
	remoteAppPhotoPath            = "/app/photo"
	remoteAppIssueIngestTokenPath = "/app/ingest-token"
	remoteAppIngestHealthPath     = "/app/ingest/health"
	remoteAppIngestRemindersPath  = "/app/ingest/reminders"
	remoteAppIngestInboxPath      = "/app/ingest/inbox"
	remoteAppIngestLocationPath   = "/app/ingest/location"
	remoteAppProtobufMimeType     = "application/x-protobuf"
	remoteAppMaxIngestBytes       = 16 * 1024 * 1024
)

func (handler *agentMCPHTTPHandler) handleRemoteAppRequest(
	response http.ResponseWriter,
	request *http.Request,
	scope agentSourceScope,
) {
	if request.Method != http.MethodGet {
		response.Header().Set("Allow", http.MethodGet)
		writeMCPHTTPError(response, http.StatusMethodNotAllowed, "remote archive endpoints take GET")
		return
	}
	switch request.URL.Path {
	case remoteAppStatusPath:
		handler.handleRemoteAppStatus(response, request, scope)
	case remoteAppSearchPath:
		handler.handleRemoteAppSearch(response, request, scope)
	case remoteAppOpenPath:
		handler.handleRemoteAppOpen(response, request, scope)
	case remoteAppPhotoPath:
		handler.handleRemoteAppPhoto(response, request, scope)
	default:
		writeMCPHTTPError(response, http.StatusNotFound, "no such endpoint; use POST /mcp or GET /app/status, /app/search, /app/open, /app/photo")
	}
}

func (handler *agentMCPHTTPHandler) handleRemoteAppStatus(
	response http.ResponseWriter,
	request *http.Request,
	scope agentSourceScope,
) {
	agentRuntime := handler.service.newAgentRequestRuntime(request.Context(), scope)
	scopedSnapshot := scope.registeredTrawlerManifestSnapshotAllowed(
		handler.service.registeredTrawlerManifestSnapshotAtServerStart,
	)
	statusResponse := agentRuntime.appStatusResponse(agentRuntime.ctx, scopedSnapshot)
	writeAppProtobufHTTPResponse(response, statusResponse)
}

func (handler *agentMCPHTTPHandler) handleRemoteAppSearch(
	response http.ResponseWriter,
	request *http.Request,
	scope agentSourceScope,
) {
	queryValues := request.URL.Query()
	queryText := strings.TrimSpace(queryValues.Get("q"))
	requestedTrawlerID := strings.TrimSpace(queryValues.Get("trawler"))
	afterText := strings.TrimSpace(queryValues.Get("after"))
	beforeText := strings.TrimSpace(queryValues.Get("before"))

	requestedLimit := defaultMaximumAppSearchMatchCount
	if rawLimit := strings.TrimSpace(queryValues.Get("limit")); rawLimit != "" {
		parsedLimit, err := strconv.Atoi(rawLimit)
		if err != nil {
			writeMCPHTTPError(response, http.StatusBadRequest, "limit must be a positive whole number")
			return
		}
		requestedLimit = parsedLimit
	}
	normalizedLimit, err := normalizeSearchLimit(requestedLimit)
	if err != nil {
		writeMCPHTTPError(response, http.StatusBadRequest, err.Error())
		return
	}
	if normalizedLimit > mcpMaximumRemoteQueryLimit {
		normalizedLimit = mcpMaximumRemoteQueryLimit
	}
	canonicalSearchQuery, err := trawlkitSearchQuery(queryText, searchOptions{
		limit:  normalizedLimit,
		after:  afterText,
		before: beforeText,
	}, "")
	if err != nil {
		writeMCPHTTPError(response, http.StatusBadRequest, err.Error())
		return
	}
	if canonicalSearchQuery.Text == "" && canonicalSearchQuery.After.IsZero() && canonicalSearchQuery.Before.IsZero() {
		writeMCPHTTPError(response, http.StatusBadRequest, "provide q, after, or before")
		return
	}

	agentRuntime := handler.service.newAgentRequestRuntime(request.Context(), scope)
	_ = agentRuntime.startLogRun("remote-search")
	defer func() { _ = agentRuntime.finishLogRun(nil) }()
	trawlers := discoverInstalledTrawlers(agentRuntime.ctx)
	if requestedTrawlerID != "" {
		if !scope.allowsSource(requestedTrawlerID) {
			agentRuntime.failRemoteAppRequest(response, http.StatusForbidden, "source is not allowed by this access token")
			return
		}
		selected, found := findInstalledTrawler(trawlers, requestedTrawlerID)
		if !found {
			agentRuntime.failRemoteAppRequest(response, http.StatusNotFound, "requested source was not found")
			return
		}
		trawlers = []InstalledTrawler{selected}
	}
	trawlers, err = trawlersForSharedOperation(
		trawlers,
		federation.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_SEARCH,
		requestedTrawlerID != "",
	)
	if err != nil {
		agentRuntime.failRemoteAppRequest(response, http.StatusBadRequest, err.Error())
		return
	}
	canonicalSearchQuery.SearchTotalIsLowerBoundWhenResultLimitIsReached = true
	searchResponse := agentRuntime.appSearchResponse(
		agentRuntime.ctx,
		trawlers,
		canonicalSearchQuery,
		normalizedLimit,
	)
	_ = agentRuntime.finishLogRun(outcomeExit(searchResponse.GetOutcome()))
	writeAppProtobufHTTPResponse(response, searchResponse)
}

func (handler *agentMCPHTTPHandler) handleRemoteAppOpen(
	response http.ResponseWriter,
	request *http.Request,
	scope agentSourceScope,
) {
	queryValues := request.URL.Query()
	rawLink := strings.TrimSpace(queryValues.Get("link"))
	anchor := queryValues.Get("anchor")
	if rawLink == "" {
		writeMCPHTTPError(response, http.StatusBadRequest, "link is required")
		return
	}
	requestedTrawlLink := trawlkit.NewGloballyRoutableTrawlLink(rawLink)
	route, err := trawlkit.ParseGloballyRoutableTrawlLink(requestedTrawlLink)
	if err != nil {
		writeMCPHTTPError(response, http.StatusBadRequest, "open link is not valid")
		return
	}
	targetTrawlerIdentity := trawlkit.RegisteredTrawlerIdentityText(route.RegisteredTrawler)
	if !scope.allowsSource(targetTrawlerIdentity) {
		writeMCPHTTPError(response, http.StatusForbidden, "source is not allowed by this access token")
		return
	}

	agentRuntime := handler.service.newAgentRequestRuntime(request.Context(), scope)
	_ = agentRuntime.startLogRun("remote-open")
	defer func() { _ = agentRuntime.finishLogRun(nil) }()
	installedTrawlers := discoverInstalledTrawlers(agentRuntime.ctx)
	if selectedTrawler, found := findInstalledTrawler(installedTrawlers, targetTrawlerIdentity); found {
		if _, err := trawlersForSharedOperation(
			[]InstalledTrawler{selectedTrawler},
			federation.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_OPEN,
			true,
		); err != nil {
			agentRuntime.failRemoteAppRequest(response, http.StatusBadRequest, err.Error())
			return
		}
	}
	openCtx := trawlkit.WithSkipOnDemandPhotoPictureHydration(agentRuntime.ctx)
	openResponse := agentRuntime.appOpenResponse(
		openCtx,
		route.RegisteredTrawler,
		route.LocalShortReference,
		trawlkit.NewRecordAnchorIdentifier(anchor),
		requestedTrawlLink,
	)
	if err := filterOpenedPersonRecordForAgentScope(
		scope,
		openResponse.GetRecord().GetPersonRecord(),
		installedTrawlerCommandNames(installedTrawlers),
	); err != nil {
		agentRuntime.failRemoteAppRequest(response, http.StatusForbidden, "source is not allowed by this access token")
		return
	}
	stripServerLocalPathsFromRemoteAppOpenResponse(openResponse)
	openResponse.RequestedTrawlLink = requestedTrawlLink
	_ = agentRuntime.finishLogRun(outcomeExit(openResponse.GetOutcome()))
	writeAppProtobufHTTPResponse(response, openResponse)
}

// failRemoteAppRequest ends the request's log run with the reason it sends.
func (r *Runtime) failRemoteAppRequest(response http.ResponseWriter, statusCode int, message string) {
	_ = r.finishLogRun(errors.New(message))
	writeMCPHTTPError(response, statusCode, message)
}

func stripServerLocalPathsFromRemoteAppOpenResponse(openResponse *open.OpenResponse) {
	record := openResponse.GetRecord()
	if record == nil {
		return
	}
	if photoRecord := record.GetOpenedPhotoRecord(); photoRecord != nil {
		photoRecord.CachedPictureFilePath = ""
	}
	detail := record.GetTrawlerSpecificOpenedRecordPresentation().GetDetailPresentation()
	if detail == nil {
		return
	}
	source := trawlkit.RegisteredTrawlerIdentityText(record.GetRecordTrawler())
	if source == "inbox" {
		detail.FieldsInDisplayOrder = slices.DeleteFunc(detail.FieldsInDisplayOrder, func(field *presentation.TrawlerSpecificCommandDetailPresentationField) bool {
			return field.GetFieldDisplayName() == "Original file" || field.GetFieldDisplayName() == "Item ID"
		})
		detail.NextCommandsInDisplayOrder = nil
		return
	}
	if source != "photos" {
		return
	}
	for _, field := range detail.GetFieldsInDisplayOrder() {
		if field == nil || field.GetFieldDisplayName() != "Picture" {
			continue
		}
		textValue, isText := field.GetFieldValue().GetTypedValue().(*presentation.TrawlerSpecificCommandPresentationValue_Text)
		if isText {
			textValue.Text = "Available via remote photo endpoint."
		}
	}
}

func (handler *agentMCPHTTPHandler) handleRemoteAppPhoto(
	response http.ResponseWriter,
	request *http.Request,
	scope agentSourceScope,
) {
	rawLink := strings.TrimSpace(request.URL.Query().Get("link"))
	if rawLink == "" {
		writeMCPHTTPError(response, http.StatusBadRequest, "link is required")
		return
	}
	requestedTrawlLink := trawlkit.NewGloballyRoutableTrawlLink(rawLink)
	route, err := trawlkit.ParseGloballyRoutableTrawlLink(requestedTrawlLink)
	if err != nil {
		applePhotoUUIDArgument := strings.TrimPrefix(rawLink, "photos:")
		if !applePhotoUUIDAcceptedByOpenCommandPattern.MatchString(applePhotoUUIDArgument) {
			writeMCPHTTPError(response, http.StatusBadRequest, "photo link is not valid")
			return
		}
		requestedTrawlLink = nil
		route = trawlkit.GloballyRoutableTrawlLinkRoute{
			RegisteredTrawler:   trawlkit.NewRegisteredTrawlerIdentity("photos"),
			LocalShortReference: trawlkit.NewLocalTrawlerShortReference(strings.ToUpper(applePhotoUUIDArgument)),
		}
	}
	targetTrawlerIdentity := trawlkit.RegisteredTrawlerIdentityText(route.RegisteredTrawler)
	if targetTrawlerIdentity != "photos" {
		writeMCPHTTPError(response, http.StatusNotFound, "link is not a photo record")
		return
	}
	if !scope.allowsSource("photos") {
		writeMCPHTTPError(response, http.StatusForbidden, "source is not allowed by this access token")
		return
	}

	agentRuntime := handler.service.newAgentRequestRuntime(request.Context(), scope)
	_ = agentRuntime.startLogRun("remote-photo")
	defer func() { _ = agentRuntime.finishLogRun(nil) }()
	installedTrawlers := discoverInstalledTrawlers(agentRuntime.ctx)
	selectedTrawler, found := findInstalledTrawler(installedTrawlers, "photos")
	if !found {
		agentRuntime.failRemoteAppRequest(response, http.StatusNotFound, "photos source is not available")
		return
	}
	if _, err := trawlersForSharedOperation(
		[]InstalledTrawler{selectedTrawler},
		federation.SharedTrawlerOperation_SHARED_TRAWLER_OPERATION_OPEN,
		true,
	); err != nil {
		agentRuntime.failRemoteAppRequest(response, http.StatusNotFound, "photos source cannot open records")
		return
	}

	openResponse := agentRuntime.canonicalOpen(
		agentRuntime.federationOpenTrawlers(installedTrawlers),
		route.RegisteredTrawler,
		route.LocalShortReference,
		requestedTrawlLink,
	)
	if failure := openResponse.GetFailure(); failure != nil {
		statusCode, errorMessage := remoteAppPhotoOpenFailureError(failure)
		agentRuntime.failRemoteAppRequest(response, statusCode, errorMessage)
		return
	}
	openedPhoto := openResponse.GetRecord().GetOpenedPhotoRecord()
	cachedPath := openedPhoto.GetCachedPictureFilePath()
	photoFile, info, err := openVerifiedCachedPhoto(handler.service.stateRoot, cachedPath)
	if err != nil {
		statusCode, errorMessage := remoteAppPhotoUnavailableError(openedPhoto)
		agentRuntime.failRemoteAppRequest(response, statusCode, errorMessage)
		return
	}
	defer func() { _ = photoFile.Close() }()

	response.Header().Set("Content-Type", remotePhotoMIMETypeJPEG)
	response.Header().Set("Cache-Control", "private, max-age=3600")
	response.Header().Set("X-Content-Type-Options", "nosniff")
	response.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	response.WriteHeader(http.StatusOK)
	_, _ = io.Copy(response, io.LimitReader(photoFile, info.Size()))
}

func remoteAppPhotoOpenFailureError(failure *federation.TrawlerOperationFailure) (int, string) {
	if failure == nil {
		return http.StatusServiceUnavailable, "The archive Mac could not open this photo."
	}
	sanitizedMessage := sanitizeRemotePhotoFailureMessage(failure.GetFailureMessage())
	lowerMessage := strings.ToLower(sanitizedMessage)
	switch failure.GetFailureCode() {
	case federation.FailureCode_FAILURE_CODE_TIMEOUT:
		return http.StatusGatewayTimeout, "Fetching the photo timed out on the archive Mac."
	case federation.FailureCode_FAILURE_CODE_CANCELLED:
		return http.StatusServiceUnavailable, "Fetching the photo was cancelled on the archive Mac."
	case federation.FailureCode_FAILURE_CODE_NOT_FOUND:
		return http.StatusNotFound, "Photo record was not found."
	case federation.FailureCode_FAILURE_CODE_INVALID_INPUT:
		if sanitizedMessage != "" {
			return http.StatusBadRequest, sanitizedMessage
		}
		return http.StatusBadRequest, "Photo link is not valid."
	case federation.FailureCode_FAILURE_CODE_PERMISSION,
		federation.FailureCode_FAILURE_CODE_AUTHENTICATION:
		if sanitizedMessage != "" {
			return http.StatusServiceUnavailable, sanitizedMessage
		}
		return http.StatusServiceUnavailable, "The archive Mac does not have permission to read this photo."
	case federation.FailureCode_FAILURE_CODE_UNAVAILABLE,
		federation.FailureCode_FAILURE_CODE_ALREADY_UPDATING:
		if sanitizedMessage != "" {
			return http.StatusServiceUnavailable, sanitizedMessage
		}
		return http.StatusServiceUnavailable, "The photos archive is temporarily unavailable on the archive Mac."
	case federation.FailureCode_FAILURE_CODE_LIBRARY_WORDED_OPERATION_FAILURE:
		if strings.Contains(lowerMessage, "no photo has") || strings.Contains(lowerMessage, "not found") {
			if sanitizedMessage != "" {
				return http.StatusNotFound, sanitizedMessage
			}
			return http.StatusNotFound, "Photo record was not found."
		}
		if strings.Contains(lowerMessage, "timed out") || strings.Contains(lowerMessage, "deadline exceeded") {
			return http.StatusGatewayTimeout, "Fetching the photo timed out on the archive Mac."
		}
		if sanitizedMessage != "" {
			return http.StatusServiceUnavailable, sanitizedMessage
		}
		return http.StatusServiceUnavailable, "The archive Mac could not open this photo."
	default:
		if strings.Contains(lowerMessage, "timed out") || strings.Contains(lowerMessage, "deadline exceeded") {
			return http.StatusGatewayTimeout, "Fetching the photo timed out on the archive Mac."
		}
		return http.StatusServiceUnavailable, "The archive Mac could not open this photo."
	}
}

func remoteAppPhotoUnavailableError(openedPhoto *photo.OpenedPhotoRecord) (int, string) {
	if openedPhoto == nil {
		return http.StatusNotFound, "Photo record was not found."
	}
	fetchResult := openedPhoto.GetPictureFetchResult()
	if fetchResult.GetPictureFetchOutcome() == photo.PictureFetchOutcome_PICTURE_FETCH_OUTCOME_FAILED {
		message := sanitizeRemotePhotoFailureMessage(fetchResult.GetPictureFetchFailureMessage())
		if message == "" {
			message = "The archive Mac could not fetch this photo."
		}
		if strings.Contains(strings.ToLower(message), "no photo with this uuid") {
			return http.StatusNotFound, message
		}
		return http.StatusServiceUnavailable, message
	}
	if strings.TrimSpace(openedPhoto.GetCachedPictureFilePath()) == "" {
		if fetchResult.GetPictureFetchOutcome() == photo.PictureFetchOutcome_PICTURE_FETCH_OUTCOME_FETCHED {
			return http.StatusServiceUnavailable, "The photo is no longer in the archive Mac's picture cache."
		}
		return http.StatusNotFound, "The photo has not been fetched on the archive Mac yet."
	}
	return http.StatusServiceUnavailable, "The cached photo could not be read on the archive Mac."
}

func sanitizeRemotePhotoFailureMessage(rawMessage string) string {
	trimmed := strings.TrimSpace(rawMessage)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	for _, pathMarker := range []string{"/users/", "/volumes/", "/private/", "/var/", "/tmp/", "/library/"} {
		if strings.Contains(lower, pathMarker) {
			return "The archive Mac could not read the photo file."
		}
	}
	return trimmed
}

func (scope agentSourceScope) registeredTrawlerManifestSnapshotAllowed(
	snapshot registeredTrawlerManifestSnapshot,
) registeredTrawlerManifestSnapshot {
	allowedCatalog := make([]*federation.RegisteredTrawlerCatalogEntry, 0, len(snapshot.registeredTrawlerCatalogEntries))
	for _, entry := range snapshot.registeredTrawlerCatalogEntries {
		if entry == nil {
			continue
		}
		identity := trawlkit.RegisteredTrawlerIdentityText(entry.GetRegisteredTrawlerManifest().GetRegisteredTrawler())
		if scope.allowsSource(identity) {
			allowedCatalog = append(allowedCatalog, entry)
		}
	}
	return registeredTrawlerManifestSnapshot{
		installedTrawlers:                         scope.installedTrawlersAllowed(snapshot.installedTrawlers),
		registeredTrawlerCatalogEntries:           allowedCatalog,
		registeredTrawlerCatalogConstructionError: snapshot.registeredTrawlerCatalogConstructionError,
	}
}

func writeAppProtobufHTTPResponse(response http.ResponseWriter, message proto.Message) {
	size := proto.Size(message)
	if size == 0 || size > appFrameLimit {
		writeMCPHTTPError(response, http.StatusInternalServerError, "remote archive response exceeded size limit")
		return
	}
	payload, err := proto.Marshal(message)
	if err != nil {
		writeMCPHTTPError(response, http.StatusInternalServerError, "remote archive response could not be encoded")
		return
	}
	response.Header().Set("Content-Type", remoteAppProtobufMimeType)
	response.Header().Set("Cache-Control", "no-store")
	response.Header().Set("X-Content-Type-Options", "nosniff")
	response.WriteHeader(http.StatusOK)
	_, _ = response.Write(payload)
}

func (handler *agentMCPHTTPHandler) handleIssueIngestToken(response http.ResponseWriter, request *http.Request, scope agentSourceScope) {
	if request.Method != http.MethodPost {
		response.Header().Set("Allow", http.MethodPost)
		writeMCPHTTPError(response, http.StatusMethodNotAllowed, "use POST to issue an upload token")
		return
	}
	if scope.pairingHash == "" || scope.ingestWriterID != "" {
		writeMCPHTTPError(response, http.StatusForbidden, "an upload token cannot issue another token")
		return
	}
	var grant app.IssueIngestTokenRequest
	if !readRemoteAppProtobuf(response, request, 4096, &grant, "IssueIngestTokenRequest") {
		return
	}
	source := grant.GetSource().GetRegisteredTrawlerIdentity()
	if !(mobilelog.Stream{WriterID: grant.WriterId}).Valid() || !slices.Contains(supportedRemoteIngestSourceIdentities, source) {
		writeMCPHTTPError(response, http.StatusBadRequest, "invalid source or writer")
		return
	}
	if !scope.allowsIngestSource(source) {
		writeMCPHTTPError(response, http.StatusForbidden, "this pairing cannot upload to this source")
		return
	}
	bearer, err := issueIngestToken(handler.service.stateRoot, scope, source, grant.WriterId)
	switch {
	case errors.Is(err, errAgentAccessTokenNotRecognised):
		writeMCPHTTPError(response, http.StatusUnauthorized, err.Error())
	case errors.Is(err, errIngestGrantLimit):
		writeMCPHTTPError(response, http.StatusConflict, err.Error())
	case err != nil:
		writeMCPHTTPError(response, http.StatusInternalServerError, "could not issue upload token")
	default:
		writeAppProtobufHTTPResponse(response, &app.IssueIngestTokenResponse{BearerToken: bearer})
	}
}

// The caller can inspect its own upload progress with ingest permission alone.
// Log progress contains no archive contents or identifiers for other writers.
func (handler *agentMCPHTTPHandler) mobileLogProgress(response http.ResponseWriter, request *http.Request, scope agentSourceScope) {
	source := strings.TrimPrefix(request.URL.Path, "/app/ingest/")
	if !scope.allowsIngestSource(source) {
		writeMCPHTTPError(response, http.StatusForbidden, "this access token cannot ingest this source")
		return
	}
	query := request.URL.Query()
	historical, err := strconv.ParseBool(query.Get("historical"))
	stream := mobilelog.Stream{WriterID: query.Get("writer"), Historical: historical}
	if scope.ingestWriterID != "" && stream.WriterID != scope.ingestWriterID {
		writeMCPHTTPError(response, http.StatusForbidden, "this upload token belongs to a different writer")
		return
	}
	if err != nil || !stream.Valid() || (historical && source != "health") {
		writeMCPHTTPError(response, http.StatusBadRequest, "invalid mobile log")
		return
	}
	progress, err := trawlkit.MobileLogProgress(request.Context(), handler.service.stateRoot, trawlkit.NewRegisteredTrawlerIdentity(source), stream)
	if err != nil {
		writeMCPHTTPError(response, http.StatusServiceUnavailable, "cannot read mobile log progress")
		return
	}
	writeAppProtobufHTTPResponse(response, progress)
}

func (handler *agentMCPHTTPHandler) handleRemoteAppIngestHealth(response http.ResponseWriter, request *http.Request, scope agentSourceScope) {
	batch := &healthcontract.HealthKitExportBatch{}
	if !readRemoteAppIngestProtobufPayload(response, request, scope, "health", remoteAppMaxIngestBytes, batch, "HealthKitExportBatch") {
		return
	}
	stateRoot, err := trawlkit.ResolveStateRoot(handler.service.stateRoot)
	if err != nil {
		writeMCPHTTPError(response, http.StatusInternalServerError, "archive state directory could not be resolved")
		return
	}
	importsDir := health.HealthImportsDirectoryForStateRoot(stateRoot)
	batchID, duplicate, err := health.StageHealthKitExportBatchBinaryImport(importsDir, batch)
	if err != nil {
		writeMobileLogError(response, "health", health.ErrInvalidHealthKitBatch, err)
		return
	}
	handler.service.scheduleCoalescedTrawlerUpdate("health")
	writeAppProtobufHTTPResponse(response, &healthcontract.HealthKitExportBatchIngestResponse{
		LogPosition:                   batch.GetLogPosition(),
		StagedImportBatchIdentifier:   batchID,
		DuplicateBatchAlreadyReceived: duplicate,
		StagedSampleCount:             int64(len(batch.GetSamples())),
		StagedWorkoutCount:            int64(len(batch.GetWorkouts())),
		StagedSleepSessionCount:       int64(len(batch.GetSleepSessions())),
		StagedDailyMetricCount:        int64(len(batch.GetDailyMetrics())),
		StagedElectrocardiogramCount:  int64(len(batch.GetElectrocardiograms())),
		StagedDeletedSampleCount:      int64(len(batch.GetDeletedHealthkitSampleUuids())),
	})
}

func writeMobileLogError(response http.ResponseWriter, source string, invalidBatch, err error) {
	switch {
	case errors.Is(err, mobilelog.ErrInvalidPosition), errors.Is(err, invalidBatch):
		writeMCPHTTPError(response, http.StatusBadRequest, err.Error())
	case errors.Is(err, mobilelog.ErrMissingPredecessor), errors.Is(err, mobilelog.ErrSequenceConflict):
		writeMCPHTTPError(response, http.StatusConflict, err.Error())
	default:
		writeMCPHTTPError(response, http.StatusInternalServerError, "could not store "+source+" ingest batch on the archive Mac")
	}
}

func readRemoteAppIngestProtobufPayload(
	response http.ResponseWriter,
	request *http.Request,
	scope agentSourceScope,
	sourceIdentity string,
	maxBytes int64,
	target mobilelog.Batch,
	payloadTypeName string,
) bool {
	if request.Method != http.MethodPost {
		response.Header().Set("Allow", "GET, POST")
		writeMCPHTTPError(response, http.StatusMethodNotAllowed, sourceIdentity+" ingest endpoint takes POST")
		return false
	}
	if !scope.allowsIngestSource(sourceIdentity) {
		writeMCPHTTPError(response, http.StatusForbidden, "this access token cannot ingest "+sourceIdentity+" batches")
		return false
	}
	if !readRemoteAppProtobuf(response, request, maxBytes, target, payloadTypeName) {
		return false
	}
	if scope.ingestWriterID != "" && target.GetLogPosition().GetWriterId() != scope.ingestWriterID {
		writeMCPHTTPError(response, http.StatusForbidden, "this upload token belongs to a different writer")
		return false
	}
	return true
}

func readRemoteAppProtobuf(response http.ResponseWriter, request *http.Request, maxBytes int64, target proto.Message, payloadTypeName string) bool {
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(request.Header.Get("Content-Type"), ";")[0]))
	if contentType != remoteAppProtobufMimeType {
		writeMCPHTTPError(response, http.StatusUnsupportedMediaType, "Content-Type must be application/x-protobuf")
		return false
	}
	limitedBody, err := io.ReadAll(io.LimitReader(request.Body, maxBytes+1))
	if err != nil {
		writeMCPHTTPError(response, http.StatusBadRequest, "could not read request body")
		return false
	}
	if len(limitedBody) == 0 {
		writeMCPHTTPError(response, http.StatusBadRequest, payloadTypeName+" is empty")
		return false
	}
	if int64(len(limitedBody)) > maxBytes {
		writeMCPHTTPError(response, http.StatusRequestEntityTooLarge, payloadTypeName+" exceeded size limit")
		return false
	}
	if err := proto.Unmarshal(limitedBody, target); err != nil {
		writeMCPHTTPError(response, http.StatusBadRequest, "invalid "+payloadTypeName+" protobuf")
		return false
	}
	return true
}

func (handler *agentMCPHTTPHandler) handleRemoteAppIngestReminders(
	response http.ResponseWriter,
	request *http.Request,
	scope agentSourceScope,
) {
	batch := &reminderscontract.RemindersExportBatch{}
	if !readRemoteAppIngestProtobufPayload(
		response, request, scope, "reminders", remoteAppMaxIngestBytes, batch, "RemindersExportBatch",
	) {
		return
	}
	stateRoot, err := trawlkit.ResolveStateRoot(handler.service.stateRoot)
	if err != nil {
		writeMCPHTTPError(response, http.StatusInternalServerError, "archive state directory could not be resolved")
		return
	}
	importsDir := reminders.RemindersImportsDirectoryForStateRoot(stateRoot)
	batchID, duplicate, err := reminders.StageRemindersExportBatchBinaryImport(importsDir, batch)
	if err != nil {
		writeMobileLogError(response, "reminders", reminders.ErrInvalidRemindersBatch, err)
		return
	}
	handler.service.scheduleCoalescedTrawlerUpdate("reminders")
	writeAppProtobufHTTPResponse(response, &reminderscontract.RemindersBatchIngestResponse{
		LogPosition:           batch.GetLogPosition(),
		BatchIdentifier:       batchID,
		Duplicate:             duplicate,
		AcceptedListCount:     int64(len(batch.GetLists())),
		AcceptedReminderCount: int64(len(batch.GetReminders())),
		ReceivedAt:            timestamppb.New(time.Now().UTC()),
	})
}

func (handler *agentMCPHTTPHandler) handleRemoteAppIngestInbox(
	response http.ResponseWriter,
	request *http.Request,
	scope agentSourceScope,
) {
	batch := &inboxcontract.InboxDropBatch{}
	if !readRemoteAppIngestProtobufPayload(
		response, request, scope, "inbox", inbox.MaxInboxBatchPayloadBytes, batch, "InboxDropBatch",
	) {
		return
	}
	stateRoot, err := trawlkit.ResolveStateRoot(handler.service.stateRoot)
	if err != nil {
		writeMCPHTTPError(response, http.StatusInternalServerError, "archive state directory could not be resolved")
		return
	}
	importsDir := inbox.InboxImportsDirectoryForStateRoot(stateRoot)
	batchID, duplicate, err := inbox.StageInboxDropBatchBinaryImport(importsDir, batch)
	if err != nil {
		writeMobileLogError(response, "inbox", inbox.ErrInvalidInboxBatch, err)
		return
	}
	handler.service.scheduleCoalescedTrawlerUpdate("inbox")
	writeAppProtobufHTTPResponse(response, &inboxcontract.InboxDropIngestResponse{
		LogPosition:       batch.GetLogPosition(),
		BatchIdentifier:   batchID,
		Duplicate:         duplicate,
		AcceptedItemCount: int64(len(batch.GetItems())),
		ReceivedAt:        timestamppb.New(time.Now().UTC()),
	})
}

func (handler *agentMCPHTTPHandler) handleRemoteAppIngestLocation(
	response http.ResponseWriter,
	request *http.Request,
	scope agentSourceScope,
) {
	batch := &locationcontract.LocationExportBatch{}
	if !readRemoteAppIngestProtobufPayload(
		response, request, scope, "location", remoteAppMaxIngestBytes, batch, "LocationExportBatch",
	) {
		return
	}
	stateRoot, err := trawlkit.ResolveStateRoot(handler.service.stateRoot)
	if err != nil {
		writeMCPHTTPError(response, http.StatusInternalServerError, "archive state directory could not be resolved")
		return
	}
	importsDir := location.LocationImportsDirectoryForStateRoot(stateRoot)
	batchID, duplicate, err := location.StageLocationExportBatchBinaryImport(importsDir, batch)
	if err != nil {
		writeMobileLogError(response, "location", location.ErrInvalidLocationBatch, err)
		return
	}
	handler.service.scheduleCoalescedTrawlerUpdate("location")
	writeAppProtobufHTTPResponse(response, &locationcontract.LocationBatchIngestResponse{
		LogPosition:        batch.GetLogPosition(),
		BatchIdentifier:    batchID,
		Duplicate:          duplicate,
		AcceptedPointCount: int64(len(batch.GetPoints())),
		AcceptedVisitCount: int64(len(batch.GetVisits())),
		ReceivedAt:         timestamppb.New(time.Now().UTC()),
	})
}
