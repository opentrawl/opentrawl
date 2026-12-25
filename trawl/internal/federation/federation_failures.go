package federation

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit"
	federation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	open "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/open"
	search "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/search"
	status "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/status"
	"github.com/opentrawl/opentrawl/trawlkit/render"
	"google.golang.org/protobuf/proto"
)

type StatusTrawler struct {
	Manifest *federation.RegisteredTrawlerManifest
	Run      func(context.Context) (*status.TrawlerStatusResponse, *federation.TrawlerOperationFailure)
}

type SearchTrawler struct {
	Manifest *federation.RegisteredTrawlerManifest
	Run      func(context.Context, trawlkit.Query) (*search.TrawlerSearchResponse, []trawlkit.CanonicalArchiveRecordReferenceWithLocalTrawlerShortReference, *federation.TrawlerOperationFailure)
}

type OpenTrawler struct {
	Manifest *federation.RegisteredTrawlerManifest
	Run      func(
		context.Context,
		*trawlkit.LocalTrawlerShortReference,
		*trawlkit.RecordAnchorIdentifier,
	) (*open.OpenRecord, *federation.TrawlerOperationFailure)
}

func FailureForError(
	manifest *federation.RegisteredTrawlerManifest,
	err error,
) *federation.TrawlerOperationFailure {
	description := trawlkit.TrawlerOperationErrorDescription(err)
	code := failureCode(description.Code)
	if errors.Is(err, context.Canceled) {
		code = federation.FailureCode_FAILURE_CODE_CANCELLED
	} else if errors.Is(err, context.DeadlineExceeded) {
		code = federation.FailureCode_FAILURE_CODE_TIMEOUT
	} else if errors.Is(err, os.ErrPermission) {
		code = federation.FailureCode_FAILURE_CODE_PERMISSION
	}
	return &federation.TrawlerOperationFailure{
		FailedTrawler:                manifest.GetRegisteredTrawler(),
		RegisteredTrawlerDisplayName: trawlerDisplayName(manifest),
		FailureCode:                  code,
		FailureMessage:               description.Message,
		PhotosStepsNotBuilt:          description.PhotosStepsNotBuilt,
	}
}

func failureCode(value string) federation.FailureCode {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "cancelled", "canceled":
		return federation.FailureCode_FAILURE_CODE_CANCELLED
	case "deadline_exceeded", "timeout":
		return federation.FailureCode_FAILURE_CODE_TIMEOUT
	case "permission", "permission_denied":
		return federation.FailureCode_FAILURE_CODE_PERMISSION
	case "authentication", "authentication_required":
		return federation.FailureCode_FAILURE_CODE_AUTHENTICATION
	case "invalid_ref", "invalid_input", "usage", "ambiguous_short_ref":
		return federation.FailureCode_FAILURE_CODE_INVALID_INPUT
	case "not_found", "source_not_found", "unknown_short_ref":
		return federation.FailureCode_FAILURE_CODE_NOT_FOUND
	case "unavailable", "archive", "archive_missing", "archive_unreadable":
		return federation.FailureCode_FAILURE_CODE_UNAVAILABLE
	case render.TrawlerErrorCodeForLibraryWordedOperationFailure:
		return federation.FailureCode_FAILURE_CODE_LIBRARY_WORDED_OPERATION_FAILURE
	default:
		return federation.FailureCode_FAILURE_CODE_INTERNAL
	}
}

func registeredTrawlerIdentityText(manifest *federation.RegisteredTrawlerManifest) string {
	return trawlkit.RegisteredTrawlerIdentityText(manifest.GetRegisteredTrawler())
}

func trawlerDisplayName(manifest *federation.RegisteredTrawlerManifest) string {
	for _, candidate := range []string{
		manifest.GetRegisteredTrawlerDisplayName(),
		manifest.GetRegisteredTrawlerCommandName(),
		registeredTrawlerIdentityText(manifest),
	} {
		if value := strings.TrimSpace(candidate); value != "" {
			return value
		}
	}
	return ""
}

func stampedFailure(manifest *federation.RegisteredTrawlerManifest, failure *federation.TrawlerOperationFailure) *federation.TrawlerOperationFailure {
	failure = proto.Clone(failure).(*federation.TrawlerOperationFailure)
	failure.FailedTrawler = manifest.GetRegisteredTrawler()
	failure.RegisteredTrawlerDisplayName = trawlerDisplayName(manifest)
	return failure
}

func callbackFailure(ctx context.Context, manifest *federation.RegisteredTrawlerManifest, failure *federation.TrawlerOperationFailure) *federation.TrawlerOperationFailure {
	failure = stampedFailure(manifest, failure)
	switch ctx.Err() {
	case context.Canceled:
		failure.FailureCode = federation.FailureCode_FAILURE_CODE_CANCELLED
	case context.DeadlineExceeded:
		failure.FailureCode = federation.FailureCode_FAILURE_CODE_TIMEOUT
	}
	return failure
}

func operationFailure(
	manifest *federation.RegisteredTrawlerManifest,
	message string,
	code federation.FailureCode,
) *federation.TrawlerOperationFailure {
	return &federation.TrawlerOperationFailure{
		FailedTrawler:                manifest.GetRegisteredTrawler(),
		RegisteredTrawlerDisplayName: trawlerDisplayName(manifest),
		FailureCode:                  code,
		FailureMessage:               message,
	}
}

func panicFailure(manifest *federation.RegisteredTrawlerManifest, recovered any) *federation.TrawlerOperationFailure {
	return operationFailure(manifest, fmt.Sprintf("trawler panicked: %v", recovered), federation.FailureCode_FAILURE_CODE_INTERNAL)
}

// OutcomeForCounts sums up an operation over several trawlers.
func OutcomeForCounts(successes, failures int) federation.OperationOutcome {
	switch {
	case successes == 0:
		return federation.OperationOutcome_OPERATION_OUTCOME_FAILED
	case failures > 0:
		return federation.OperationOutcome_OPERATION_OUTCOME_PARTIAL
	default:
		return federation.OperationOutcome_OPERATION_OUTCOME_COMPLETE
	}
}
