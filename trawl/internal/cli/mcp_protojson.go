package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"

	federationcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	"github.com/opentrawl/opentrawl/trawlkit/render"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

var mcpProtoJSONMarshalOptions = protojson.MarshalOptions{
	UseProtoNames:   false,
	EmitUnpopulated: false,
}

type mcpAroundMatchJSON struct {
	When    string `json:"when,omitempty"`
	How     string `json:"how,omitempty"`
	Source  string `json:"source,omitempty"`
	Summary string `json:"summary,omitempty"`
	Link    string `json:"link,omitempty"`
}

type mcpAroundResultJSON struct {
	AnchorSummary string               `json:"anchorSummary,omitempty"`
	AnchorLink    string               `json:"anchorLink,omitempty"`
	WindowStart   string               `json:"windowStart,omitempty"`
	WindowEnd     string               `json:"windowEnd,omitempty"`
	TotalFound    int                  `json:"totalFound"`
	Matches       []mcpAroundMatchJSON `json:"matches"`
}

// executeMCPToolCall runs the exact same typed command execution path as the
// CLI, projecting its protobuf result to ProtoJSON for both content[0].text
// and MCP structuredContent.
func (service *agentArchiveService) executeMCPToolCall(
	ctx context.Context,
	scope agentSourceScope,
	toolName string,
	arguments mcpToolArguments,
) (mcpToolCallResult, bool) {
	if !slices.ContainsFunc(mcpToolDefinitions(), func(tool mcpToolDefinition) bool { return tool.Name == toolName }) {
		return mcpToolCallResult{}, false
	}
	r := service.newAgentRequestRuntime(ctx, scope)
	_ = r.startLogRun("mcp-" + strings.TrimPrefix(toolName, "trawl_"))
	result, err := r.runMCPTool(toolName, arguments)
	if err != nil {
		result = mcpErrorToolCallResult(mcpErrorMessageText(err))
	} else if result.IsError {
		err = commandOutcomeAlreadyShown{processExitCode: processExitCodeForFailedCommandAlreadyShown}
	}
	_ = r.finishLogRun(err)
	return result, true
}

func (r *Runtime) runMCPTool(toolName string, arguments mcpToolArguments) (mcpToolCallResult, error) {
	limitOrDefault := func(defaultLimit int) int {
		limit := defaultLimit
		if arguments.Limit > 0 {
			limit = arguments.Limit
		}
		if limit > mcpMaximumRemoteQueryLimit {
			limit = mcpMaximumRemoteQueryLimit
		}
		return limit
	}
	switch toolName {
	case "trawl_status":
		cmd := &StatusCmd{Trawler: strings.TrimSpace(arguments.Trawler)}
		response, err := cmd.execute(r)
		if err != nil {
			return mcpToolCallResult{}, err
		}
		encoded, marshalErr := marshalMCPProtoJSON(response)
		failed := response.GetOutcome() == federationcontract.OperationOutcome_OPERATION_OUTCOME_FAILED &&
			len(response.GetTrawlerStatusResults()) == 0
		return mcpToolResultFromOutcome(encoded, failed, marshalErr), nil

	case "trawl_search":
		cmd := &SearchCmd{
			Query:   strings.Fields(arguments.Query),
			Trawler: arguments.Trawler,
			Limit:   limitOrDefault(20),
			After:   arguments.After,
			Before:  arguments.Before,
			Who:     arguments.Who,
		}
		executed, err := cmd.execute(r)
		if err != nil {
			return mcpToolCallResult{}, err
		}
		projected := projectFederatedSearchOperationForMCP(executed.response)
		encoded, marshalErr := marshalMCPProtoJSON(projected)
		failed := projected.GetOutcome() == federationcontract.OperationOutcome_OPERATION_OUTCOME_FAILED &&
			len(projected.GetSearchMatchesInDisplayOrder()) == 0
		return mcpToolResultFromOutcome(encoded, failed, marshalErr), nil

	case "trawl_open":
		cmd := &OpenCmd{Link: strings.TrimSpace(arguments.Link)}
		response, _, err := cmd.execute(r)
		if err != nil {
			return mcpToolCallResult{}, err
		}
		cachedPhotoPath := response.GetRecord().GetOpenedPhotoRecord().GetCachedPictureFilePath()
		encoded, marshalErr := marshalMCPProtoJSON(response)
		failed := response.GetFailure() != nil || response.GetRecord() == nil
		result := mcpToolResultFromOutcome(encoded, failed, marshalErr)
		if !result.IsError && cachedPhotoPath != "" {
			if encodedJPEG, encodeErr := encodePhotoForMCPImageBlock(r.stateRoot, cachedPhotoPath); encodeErr == nil {
				result.Content = append(result.Content, mcpToolContentBlock{
					Type:     "image",
					Data:     encodedJPEG,
					MIMEType: remotePhotoMIMETypeJPEG,
				})
			}
		}
		return result, nil

	case "trawl_who":
		cmd := &WhoCmd{
			Name:  strings.Fields(arguments.Name),
			Limit: limitOrDefault(20),
		}
		executed, err := cmd.execute(r)
		if err != nil {
			return mcpToolCallResult{}, err
		}
		encoded, marshalErr := marshalMCPProtoJSON(executed.operation)
		failed := len(executed.operation.GetOperationFailures()) > 0 &&
			len(executed.operation.GetPersonMatchCandidates()) == 0
		return mcpToolResultFromOutcome(encoded, failed, marshalErr), nil

	case "trawl_around":
		cmd := &AroundCmd{
			Target:  strings.TrimSpace(arguments.Target),
			Trip:    strings.TrimSpace(arguments.Trip),
			Window:  arguments.Window,
			Trawler: arguments.Trawler,
			Limit:   limitOrDefault(30),
		}
		result, err := cmd.execute(r)
		if err != nil {
			return mcpToolCallResult{}, err
		}
		matches := make([]mcpAroundMatchJSON, 0, len(result.Matches))
		for _, match := range result.Matches {
			matches = append(matches, mcpAroundMatchJSON{
				When:    formatAroundMatchTime(match),
				How:     match.JoinReason,
				Source:  match.TrawlerDisplay,
				Summary: formatAroundMatchSummary(match),
				Link:    match.Link,
			})
		}
		payload := mcpAroundResultJSON{
			AnchorSummary: result.AnchorSummary,
			AnchorLink:    result.AnchorLink,
			TotalFound:    result.TotalFound,
			Matches:       matches,
		}
		if !result.WindowStart.IsZero() {
			payload.WindowStart = result.WindowStart.Local().Format("2006-01-02T15:04:05-07:00")
		}
		if !result.WindowEnd.IsZero() {
			payload.WindowEnd = result.WindowEnd.Local().Format("2006-01-02T15:04:05-07:00")
		}
		encoded, marshalErr := json.MarshalIndent(payload, "", "  ")
		return mcpToolResultFromOutcome(encoded, false, marshalErr), nil

	default:
		return mcpToolCallResult{}, errors.New("unknown tool " + toolName)
	}
}

func mcpToolResultFromOutcome(payload []byte, failed bool, err error) mcpToolCallResult {
	if err != nil {
		return mcpErrorToolCallResult(mcpErrorMessageText(err))
	}
	trimmed := strings.TrimSpace(string(payload))
	return mcpToolCallResult{
		Content:           []mcpToolContentBlock{{Type: "text", Text: trimmed}},
		StructuredContent: json.RawMessage(trimmed),
		IsError:           failed,
	}
}

func mcpErrorToolCallResult(message string) mcpToolCallResult {
	encoded, err := json.MarshalIndent(mcpHTTPErrorResponse{Error: message}, "", "  ")
	if err != nil {
		return mcpToolCallResult{
			Content: []mcpToolContentBlock{{Type: "text", Text: message}},
			IsError: true,
		}
	}
	return mcpToolCallResult{
		Content:           []mcpToolContentBlock{{Type: "text", Text: string(encoded)}},
		StructuredContent: json.RawMessage(encoded),
		IsError:           true,
	}
}

// mcpErrorMessageText is what the CLI shows for the same failure, including
// the people a name could mean and the next command.
func mcpErrorMessageText(err error) string {
	var failureText bytes.Buffer
	_ = render.NewTrawlCommandOutput(io.Discard, &failureText, "trawl").WriteCommandFailure(err)
	return strings.TrimSpace(failureText.String())
}

func projectFederatedSearchOperationForMCP(
	source *federationcontract.FederatedTrawlerSearchOperation,
) *federationcontract.FederatedTrawlerSearchOperation {
	cloned, _ := proto.Clone(source).(*federationcontract.FederatedTrawlerSearchOperation)
	if cloned == nil {
		return &federationcontract.FederatedTrawlerSearchOperation{}
	}
	for _, trawlerResult := range cloned.GetTrawlerSearchResults() {
		trawlerResult.SearchMatchesFromTrawlerInDisplayOrder = nil
		trawlerResult.EmptySearchNextCommands = nil
	}
	for _, match := range cloned.GetSearchMatchesInDisplayOrder() {
		if presentation := match.GetSearchMatchPresentation(); presentation != nil {
			render.PrepareSearchMatchMonetaryAmountForApp(presentation)
			if presentation.GetAppleLibraryPhotoFacts() != nil {
				presentation.PhysicalPlaceNamesSpecificToBroadest = render.SearchMatchPhysicalPlaceNamesForHumanOutput(presentation)
			}
		}
	}
	return cloned
}

func marshalMCPProtoJSON(message proto.Message) ([]byte, error) {
	cloned := proto.Clone(message)
	removeFieldsLeftOutForAgents(cloned.ProtoReflect())
	compact, err := mcpProtoJSONMarshalOptions.Marshal(cloned)
	if err != nil {
		return nil, err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, compact, "", "  "); err != nil {
		return compact, nil
	}
	return pretty.Bytes(), nil
}

// protoFieldsLeftOutForAgents hold what other parts of trawl need: a local
// path, hashes and Apple's identifiers, the prompt and raw answer a photo card
// was made from, and the week counts that draw the Mac app's timeline.
var protoFieldsLeftOutForAgents = map[protoreflect.FullName]bool{
	"trawl.photo.OpenedPhotoRecord.cached_picture_file_path":                        true,
	"trawl.photo.PictureFetchResult.picture_sha256":                                 true,
	"trawl.photo.PhotoCard.picture_sha256_used":                                     true,
	"trawl.photo.PhotoCard.photo_card_model_input_sha256_used":                      true,
	"trawl.photo.PhotoCard.photo_card_model_input_text_used":                        true,
	"trawl.photo.PhotoCard.raw_model_answer":                                        true,
	"trawl.photo.AppleLibraryPhotoFacts.apple_moment_uuid":                          true,
	"trawl.photo.AppleLibraryPhotoFacts.apple_burst_uuid":                           true,
	"trawl.photo.AppleLibraryPhotoFacts.apple_trip_uuids":                           true,
	"trawl.photo.AppleLibraryPhotoNamedPerson.apple_person_uuid":                    true,
	"trawl.photo.AppleLibraryPhotoAlbum.apple_album_uuid":                           true,
	"trawl.photo.AppleLibraryTrip.apple_trip_uuid":                                  true,
	"trawl.status.ArchiveWeeklyHistory.weekly_record_counts_in_chronological_order": true,
}

// removeFieldsLeftOutForAgents also removes internal record references, anchors
// and exact filter handles, at any depth. A trawler's raw failure, which can
// hold a path, becomes the CLI's sentence.
func removeFieldsLeftOutForAgents(message protoreflect.Message) {
	if !message.IsValid() {
		return
	}
	if failure, isFailure := message.Interface().(*federationcontract.TrawlerOperationFailure); isFailure {
		failure.FailureMessage = render.TrawlerOperationDidNotComplete(failure).Error()
	}
	message.Range(func(field protoreflect.FieldDescriptor, value protoreflect.Value) bool {
		if protoFieldsLeftOutForAgents[field.FullName()] {
			message.Clear(field)
			return true
		}
		if field.Kind() != protoreflect.MessageKind {
			return true
		}
		if isInternalProtoIdentifierMessage(field.Message().FullName()) {
			message.Clear(field)
			return true
		}
		if field.IsList() {
			list := value.List()
			for i := 0; i < list.Len(); i++ {
				removeFieldsLeftOutForAgents(list.Get(i).Message())
			}
			return true
		}
		if field.IsMap() {
			if field.MapValue().Kind() == protoreflect.MessageKind {
				value.Map().Range(func(_ protoreflect.MapKey, mapValue protoreflect.Value) bool {
					removeFieldsLeftOutForAgents(mapValue.Message())
					return true
				})
			}
			return true
		}
		removeFieldsLeftOutForAgents(value.Message())
		return true
	})
}

func isInternalProtoIdentifierMessage(fullName protoreflect.FullName) bool {
	switch fullName {
	case "trawl.identity.CanonicalArchiveRecordReference",
		"trawl.identity.RecordAnchorIdentifier",
		"trawl.person.ExactPersonFilterIdentifier":
		return true
	default:
		return false
	}
}
