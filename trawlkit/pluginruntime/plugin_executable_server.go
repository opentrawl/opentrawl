package pluginruntime

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit"
	cklog "github.com/opentrawl/opentrawl/trawlkit/log"
	"github.com/opentrawl/opentrawl/trawlkit/output"
	"github.com/opentrawl/opentrawl/trawlkit/pluginproxy"
	indexcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/index"
	open "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/open"
	person "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/person"
	plugincontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/plugin"
	worker "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/worker"
	"github.com/opentrawl/opentrawl/trawlkit/prototransport"
)

const defaultPluginHTTPClientTimeout = 90 * time.Second

// IndexedPlugin is the Go contract for a source that participates in unified search.
type IndexedPlugin interface {
	trawlkit.Trawler
	trawlkit.PluginCapabilityDeclarator
	trawlkit.Updater
	trawlkit.Searcher
	trawlkit.ArchiveIndexChangeExporter
	trawlkit.CanonicalRecordOpener
}

// StandalonePlugin checks configuration, grants and credentials before the
// SDK creates an archive. Preparation must not contact the provider.
type StandalonePlugin interface {
	IndexedPlugin
	PrepareArchiveUpdate(*trawlkit.TrawlerCommandExecutionRequest) error
}

// ServePluginExecutable runs one standalone plugin invocation.
func ServePluginExecutable(source StandalonePlugin) int {
	return servePlugin(source)
}

func (registration BundledMultiCallPluginRegistration) ServeBundledPluginWorker() int {
	return servePlugin(registration.Factory())
}

// ServeBundledPluginWorkerError writes a terminal plugin error frame to stdout
// when multi-call worker dispatch receives invalid or unknown plugin arguments.
func ServeBundledPluginWorkerError(err error) int {
	stdout, _ := output.ProcessOutputStreams()
	writer := &serializedPluginFrameWriter{w: stdout}
	return writeTerminalPluginError(writer, err)
}

func servePlugin(trawler IndexedPlugin) int {
	ctx := context.Background()
	stdout, _ := output.ProcessOutputStreams()
	writer := &serializedPluginFrameWriter{w: stdout}
	stopParentWatch, watchErr := trawlkit.WatchExternalPluginParentLifetime()
	if watchErr != nil {
		return writeTerminalPluginError(writer, watchErr)
	}
	defer stopParentWatch()

	var request plugincontract.PluginInvocationRequest
	if err := prototransport.ReadDelimited(bufio.NewReader(os.Stdin), &request); err != nil {
		return writeTerminalPluginError(writer, fmt.Errorf("read plugin invocation request: %w", err))
	}

	result, err := dispatchPluginInvocationRequest(ctx, trawler, &request, writer)
	if err != nil {
		return writeTerminalPluginError(writer, err)
	}
	if err := writer.WriteFrame(&plugincontract.PluginStreamFrame{
		Kind: &plugincontract.PluginStreamFrame_Result{Result: result},
	}); err != nil {
		return writeTerminalPluginError(writer, fmt.Errorf("write plugin result: %w", err))
	}
	return 0
}

type serializedPluginFrameWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (writer *serializedPluginFrameWriter) WriteFrame(frame *plugincontract.PluginStreamFrame) error {
	writer.mu.Lock()
	defer writer.mu.Unlock()
	return prototransport.WriteDelimited(writer.w, frame)
}

func writeTerminalPluginError(writer *serializedPluginFrameWriter, err error) int {
	description := trawlkit.TrawlerOperationErrorDescription(err)
	_ = writer.WriteFrame(&plugincontract.PluginStreamFrame{
		Kind: &plugincontract.PluginStreamFrame_Result{
			Result: &plugincontract.PluginInvocationResult{
				Error: &worker.Error{
					Code:     description.Code,
					Message:  description.Message,
					LockPath: description.LockPath,
				},
			},
		},
	})
	return trawlkit.ExternalPluginExitCodeForError(err)
}

func dispatchPluginInvocationRequest(
	ctx context.Context,
	trawler IndexedPlugin,
	request *plugincontract.PluginInvocationRequest,
	writer *serializedPluginFrameWriter,
) (*plugincontract.PluginInvocationResult, error) {
	if _, isManifest := request.GetOperation().(*plugincontract.PluginInvocationRequest_Manifest); isManifest {
		manifestResp, err := trawlkit.BuildTrawlerPluginManifest(trawler)
		if err != nil {
			return nil, err
		}
		return &plugincontract.PluginInvocationResult{
			Success: &plugincontract.PluginInvocationResult_Manifest{Manifest: manifestResp},
		}, nil
	}

	execReq, err := buildPluginSDKExecutionRequest(trawler, request, writer)
	if err != nil {
		return nil, err
	}
	if err := trawler.LoadTrawlerConfiguration(execReq.TrawlerArchivePaths.TrawlerConfigurationPath); err != nil {
		return nil, err
	}

	switch op := request.GetOperation().(type) {
	case *plugincontract.PluginInvocationRequest_Status:
		return runSDKStatus(ctx, trawler, execReq)
	case *plugincontract.PluginInvocationRequest_Update:
		return runSDKUpdate(ctx, trawler, execReq, op.Update, writer)
	case *plugincontract.PluginInvocationRequest_Search:
		return runSDKSearch(ctx, trawler, execReq, op.Search)
	case *plugincontract.PluginInvocationRequest_OpenRecord:
		return runSDKOpenRecord(ctx, trawler, execReq, op.OpenRecord)
	case *plugincontract.PluginInvocationRequest_ExportArchiveIndexChanges:
		return runSDKExportArchiveIndexChanges(ctx, trawler, execReq, op.ExportArchiveIndexChanges, writer)
	case *plugincontract.PluginInvocationRequest_BespokeCommand:
		return runSDKBespokeCommand(ctx, trawler, execReq, op.BespokeCommand, writer)
	case *plugincontract.PluginInvocationRequest_Who:
		return runSDKWho(ctx, trawler, execReq, op.Who)
	case *plugincontract.PluginInvocationRequest_CountPersonMessages:
		return runSDKCountPersonMessages(ctx, trawler, execReq, op.CountPersonMessages)
	case *plugincontract.PluginInvocationRequest_Conversations:
		return runSDKConversations(ctx, trawler, execReq, op.Conversations)
	case *plugincontract.PluginInvocationRequest_PeopleSnapshot:
		return runSDKPeopleSnapshot(ctx, trawler, execReq)
	default:
		return nil, errors.New("plugin invocation request operation is unspecified")
	}
}

func buildPluginSDKExecutionRequest(
	trawler trawlkit.Trawler,
	request *plugincontract.PluginInvocationRequest,
	writer *serializedPluginFrameWriter,
) (*trawlkit.TrawlerCommandExecutionRequest, error) {
	execReq := &trawlkit.TrawlerCommandExecutionRequest{
		TrawlerArchivePaths: trawlkit.TrawlerArchivePaths{
			TrawlerArchiveDirectoryPath: request.GetArchiveDirectoryPath(),
			TrawlerArchivePath:          request.GetArchiveDatabasePath(),
			TrawlerConfigurationPath:    trawlkit.TrawlerConfigurationFilePath(request.GetConfigurationFilePath()),
		},
		ReportTrawlerCommandProgress: func(progress trawlkit.Progress) {
			_ = writer.WriteFrame(&plugincontract.PluginStreamFrame{
				Kind: &plugincontract.PluginStreamFrame_Progress{
					Progress: &worker.Progress{
						Phase:   progress.Phase,
						Done:    progress.Done,
						Total:   progress.Total,
						Message: progress.Message,
					},
				},
			})
		},
		RecordSecretMutation: func(secretKey string, secretBytes []byte, deleteSecret bool) error {
			return writer.WriteFrame(&plugincontract.PluginStreamFrame{
				Kind: &plugincontract.PluginStreamFrame_SecretMutation{
					SecretMutation: &plugincontract.PluginSecretMutation{
						SecretKey:    secretKey,
						SecretBytes:  append([]byte(nil), secretBytes...),
						DeleteSecret: deleteSecret,
					},
				},
			})
		},
		RequestOpenBrowserURL: func(targetURL string) error {
			return writer.WriteFrame(&plugincontract.PluginStreamFrame{
				Kind: &plugincontract.PluginStreamFrame_OpenBrowserUrl{
					OpenBrowserUrl: &plugincontract.PluginOpenBrowserURLNotice{Url: targetURL},
				},
			})
		},
	}

	if runLog := request.GetRunLog(); runLog != nil {
		attachedRunLog, err := attachPluginRunLog(trawler, runLog, int(request.GetVerbosityLevel()), writer)
		if err != nil {
			return nil, fmt.Errorf("attach plugin run log: %w", err)
		}
		execReq.TrawlerCommandLog = attachedRunLog
	}

	if mappings := request.GetPreResolvedLocalShortReferences(); len(mappings) > 0 {
		byAlias := make(map[string]string, len(mappings))
		for _, mapping := range mappings {
			alias := trawlkit.LocalTrawlerShortReferenceText(mapping.GetLocalShortReference())
			canonical := trawlkit.CanonicalArchiveRecordReferenceText(mapping.GetCanonicalRecordReference())
			if alias != "" && canonical != "" {
				byAlias[alias] = canonical
			}
		}
		execReq.SetPreResolvedLocalShortReferences(byAlias)
	}

	if secretEntries := request.GetBrokeredSecrets(); len(secretEntries) > 0 {
		execReq.BrokeredSecrets = make(map[string][]byte, len(secretEntries))
		for _, entry := range secretEntries {
			execReq.BrokeredSecrets[entry.GetSecretKey()] = append([]byte(nil), entry.GetSecretBytes()...)
		}
	}

	if grant := request.GetNetworkProxyGrant(); grant != nil && grant.GetLoopbackProxyAddress() != "" {
		httpClient, err := pluginproxy.NewProxyHTTPClient(
			grant.GetLoopbackProxyAddress(),
			grant.GetProxyAuthenticationToken(),
			defaultPluginHTTPClientTimeout,
		)
		if err != nil {
			return nil, fmt.Errorf("configure plugin proxy HTTP client: %w", err)
		}
		execReq.PluginHTTPClient = httpClient
	}
	return execReq, nil
}

func attachPluginRunLog(
	trawler trawlkit.Trawler,
	runLog *plugincontract.PluginRunLog,
	verbosity int,
	writer *serializedPluginFrameWriter,
) (*cklog.Run, error) {
	logOwner, err := cklog.NewRegisteredTrawlerLogOwner(trawler.RegisteredTrawlerDeclaration().RegisteredTrawler)
	if err != nil {
		return nil, err
	}
	return cklog.AttachRun(cklog.Options{
		StateRoot: runLog.GetStateRootPath(),
		LogOwner:  logOwner,
		RunID:     runLog.GetRunIdentifier(),
		Command:   runLog.GetCommandName(),
		Version:   trawlkit.BuildVersion(),
		Stderr:    pluginLogFrameWriter{frames: writer},
		// The host decides which of the lines it receives to show.
		Verbosity: max(verbosity, 1),
	})
}

// pluginLogFrameWriter sends each line of the run log to the host as one frame.
type pluginLogFrameWriter struct {
	frames *serializedPluginFrameWriter
}

func (writer pluginLogFrameWriter) Write(line []byte) (int, error) {
	return len(line), writer.frames.WriteFrame(&plugincontract.PluginStreamFrame{
		Kind: &plugincontract.PluginStreamFrame_Log{Log: &worker.Log{Text: strings.TrimRight(string(line), "\n")}},
	})
}

func runSDKStatus(
	ctx context.Context,
	trawler trawlkit.Trawler,
	execReq *trawlkit.TrawlerCommandExecutionRequest,
) (*plugincontract.PluginInvocationResult, error) {
	opened, err := trawlkit.OpenExternalPluginArchiveStore(ctx, execReq.TrawlerArchivePaths.TrawlerArchivePath, trawlkit.ArchiveStoreAccessReadOnlyOptional)
	if err != nil {
		return nil, err
	}
	if opened != nil {
		defer func() { _ = opened.Close() }()
		execReq.OpenedTrawlerArchiveStore = opened
	}
	resp, err := trawler.Status(ctx, execReq)
	if err != nil {
		return nil, err
	}
	return &plugincontract.PluginInvocationResult{
		Success: &plugincontract.PluginInvocationResult_Status{Status: resp},
	}, nil
}

func runSDKUpdate(
	ctx context.Context,
	trawler IndexedPlugin,
	execReq *trawlkit.TrawlerCommandExecutionRequest,
	op *plugincontract.PluginUpdateOperationRequest,
	writer *serializedPluginFrameWriter,
) (*plugincontract.PluginInvocationResult, error) {
	if source, ok := trawler.(StandalonePlugin); ok {
		if err := source.PrepareArchiveUpdate(execReq); err != nil {
			return nil, err
		}
	}
	opened, err := trawlkit.OpenExternalPluginArchiveStore(ctx, execReq.TrawlerArchivePaths.TrawlerArchivePath, trawlkit.ArchiveStoreAccessReadWrite)
	if err != nil {
		return nil, err
	}
	if opened != nil {
		defer func() { _ = opened.Close() }()
		execReq.OpenedTrawlerArchiveStore = opened
	}
	report, err := trawlkit.ExecuteUpdateForExternalPluginSDK(ctx, trawler, execReq, op.GetUpdateArguments())
	if err != nil {
		return nil, err
	}
	if err := streamArchiveIndexChanges(ctx, trawler, execReq, op.GetSinceOpaqueIndexCursor(), writer); err != nil {
		return nil, err
	}
	return &plugincontract.PluginInvocationResult{
		Success: &plugincontract.PluginInvocationResult_Update{Update: report},
	}, nil
}

func runSDKSearch(
	ctx context.Context,
	trawler trawlkit.Trawler,
	execReq *trawlkit.TrawlerCommandExecutionRequest,
	op *plugincontract.PluginSearchOperationRequest,
) (*plugincontract.PluginInvocationResult, error) {
	opened, err := trawlkit.OpenExternalPluginArchiveStore(ctx, execReq.TrawlerArchivePaths.TrawlerArchivePath, trawlkit.ArchiveStoreAccessReadOnlyRequired)
	if err != nil {
		return nil, err
	}
	if opened != nil {
		defer func() { _ = opened.Close() }()
		execReq.OpenedTrawlerArchiveStore = opened
	}
	query := trawlkit.Query{
		Text:  op.GetQueryText(),
		Limit: int(op.GetResultLimit()),
		SearchTotalIsLowerBoundWhenResultLimitIsReached: op.GetSearchTotalIsLowerBoundWhenResultLimitIsReached(),
	}
	if op.GetAfterTimeIsSet() && op.GetAfterTime() != nil {
		query.After = op.GetAfterTime().AsTime()
	}
	if op.GetBeforeTimeIsSet() && op.GetBeforeTime() != nil {
		query.Before = op.GetBeforeTime().AsTime()
	}
	if len(op.GetExactPersonFilterIdentifiers()) > 0 {
		query.PersonFilter = trawlkit.NewResolvedSearchPersonFilter(op.GetPersonFilterText(), op.GetExactPersonFilterIdentifiers())
	} else if op.GetPersonFilterText() != "" {
		query.PersonFilter = trawlkit.NewUnresolvedSearchPersonFilter(op.GetPersonFilterText())
	}
	resp, err := trawlkit.ExecuteSearchForExternalPluginSDK(ctx, trawler, execReq, query)
	if err != nil {
		return nil, err
	}
	return &plugincontract.PluginInvocationResult{
		Success: &plugincontract.PluginInvocationResult_Search{Search: resp},
	}, nil
}

func runSDKOpenRecord(
	ctx context.Context,
	trawler IndexedPlugin,
	execReq *trawlkit.TrawlerCommandExecutionRequest,
	op *plugincontract.PluginOpenRecordOperationRequest,
) (*plugincontract.PluginInvocationResult, error) {
	opened, err := trawlkit.OpenExternalPluginArchiveStore(ctx, execReq.TrawlerArchivePaths.TrawlerArchivePath, trawlkit.ArchiveStoreAccessReadOnlyRequired)
	if err != nil {
		return nil, err
	}
	if opened != nil {
		defer func() { _ = opened.Close() }()
		execReq.OpenedTrawlerArchiveStore = opened
	}
	if conversationLister, ok := trawler.(trawlkit.ConversationLister); ok {
		conversationRecord, err := trawlkit.FindConversationRecordWithCanonicalReference(
			ctx, conversationLister, execReq, trawler, op.GetCanonicalRecordReference(),
		)
		if err != nil {
			return nil, err
		}
		if conversationRecord != nil {
			return &plugincontract.PluginInvocationResult{
				Success: &plugincontract.PluginInvocationResult_OpenRecord{OpenRecord: &open.OpenRecord{
					RecordTrawler:            trawler.RegisteredTrawlerDeclaration().RegisteredTrawler,
					CanonicalRecordReference: conversationRecord.GetCanonicalRecordReference(),
					TypedOpenedRecord: &open.OpenRecord_ConversationRecord{
						ConversationRecord: conversationRecord,
					},
				}},
			}, nil
		}
	}
	execReq.RequestedRecordAnchor = op.GetRequestedRecordAnchor()
	record, err := trawler.OpenCanonicalRecord(ctx, execReq, op.GetCanonicalRecordReference())
	if err != nil {
		return nil, err
	}
	return &plugincontract.PluginInvocationResult{
		Success: &plugincontract.PluginInvocationResult_OpenRecord{OpenRecord: record},
	}, nil
}

func runSDKExportArchiveIndexChanges(
	ctx context.Context,
	trawler IndexedPlugin,
	execReq *trawlkit.TrawlerCommandExecutionRequest,
	op *plugincontract.PluginExportArchiveIndexChangesOperationRequest,
	writer *serializedPluginFrameWriter,
) (*plugincontract.PluginInvocationResult, error) {
	opened, err := trawlkit.OpenExternalPluginArchiveStore(ctx, execReq.TrawlerArchivePaths.TrawlerArchivePath, trawlkit.ArchiveStoreAccessReadOnlyOptional)
	if err != nil {
		return nil, err
	}
	if opened != nil {
		defer func() { _ = opened.Close() }()
		execReq.OpenedTrawlerArchiveStore = opened
	}
	if err := streamArchiveIndexChanges(ctx, trawler, execReq, op.GetSinceOpaqueIndexCursor(), writer); err != nil {
		return nil, err
	}
	return &plugincontract.PluginInvocationResult{
		Success: &plugincontract.PluginInvocationResult_ArchiveIndexExportCompleted{
			ArchiveIndexExportCompleted: &plugincontract.PluginArchiveIndexExportCompleted{},
		},
	}, nil
}

func runSDKBespokeCommand(
	ctx context.Context,
	trawler IndexedPlugin,
	execReq *trawlkit.TrawlerCommandExecutionRequest,
	op *plugincontract.PluginBespokeCommandOperationRequest,
	writer *serializedPluginFrameWriter,
) (*plugincontract.PluginInvocationResult, error) {
	resp, mutated, err := trawlkit.ExecuteBespokeCommandForExternalPluginSDK(ctx, trawler, op.GetCommandArguments(), execReq)
	if err != nil {
		return nil, err
	}
	if mutated {
		opened, openErr := trawlkit.OpenExternalPluginArchiveStore(ctx, execReq.TrawlerArchivePaths.TrawlerArchivePath, trawlkit.ArchiveStoreAccessReadOnlyOptional)
		if openErr != nil {
			return nil, openErr
		}
		if opened != nil {
			defer func() { _ = opened.Close() }()
			execReq.OpenedTrawlerArchiveStore = opened
			if err := streamArchiveIndexChanges(ctx, trawler, execReq, op.GetSinceOpaqueIndexCursor(), writer); err != nil {
				return nil, err
			}
		}
	}
	return &plugincontract.PluginInvocationResult{
		Success: &plugincontract.PluginInvocationResult_TrawlerCommandResponse{TrawlerCommandResponse: resp},
	}, nil
}

func runSDKWho(
	ctx context.Context,
	trawler trawlkit.Trawler,
	execReq *trawlkit.TrawlerCommandExecutionRequest,
	op *plugincontract.PluginWhoOperationRequest,
) (*plugincontract.PluginInvocationResult, error) {
	matcher, ok := trawler.(trawlkit.WhoMatcher)
	if !ok {
		return nil, errors.New("plugin trawler does not support who")
	}
	opened, err := trawlkit.OpenExternalPluginArchiveStore(ctx, execReq.TrawlerArchivePaths.TrawlerArchivePath, trawlkit.ArchiveStoreAccessReadOnlyRequired)
	if err != nil {
		return nil, err
	}
	if opened != nil {
		defer func() { _ = opened.Close() }()
		execReq.OpenedTrawlerArchiveStore = opened
	}
	resp, err := matcher.Who(ctx, execReq, op.GetQueryText())
	if err != nil {
		return nil, err
	}
	return &plugincontract.PluginInvocationResult{
		Success: &plugincontract.PluginInvocationResult_Who{Who: resp},
	}, nil
}

func runSDKCountPersonMessages(
	ctx context.Context,
	trawler trawlkit.Trawler,
	execReq *trawlkit.TrawlerCommandExecutionRequest,
	personFilter *person.ExactPersonMessageCountRequest,
) (*plugincontract.PluginInvocationResult, error) {
	counter, ok := trawler.(trawlkit.PersonMessageCounter)
	if !ok {
		return nil, errors.New("plugin trawler does not support person message counts")
	}
	opened, err := trawlkit.OpenExternalPluginArchiveStore(ctx, execReq.TrawlerArchivePaths.TrawlerArchivePath, trawlkit.ArchiveStoreAccessReadOnlyRequired)
	if err != nil {
		return nil, err
	}
	if opened != nil {
		defer func() { _ = opened.Close() }()
		execReq.OpenedTrawlerArchiveStore = opened
	}
	resp, err := counter.CountPersonMessages(ctx, execReq, personFilter)
	if err != nil {
		return nil, err
	}
	return &plugincontract.PluginInvocationResult{
		Success: &plugincontract.PluginInvocationResult_CountPersonMessages{CountPersonMessages: resp},
	}, nil
}

func runSDKConversations(
	ctx context.Context,
	trawler trawlkit.Trawler,
	execReq *trawlkit.TrawlerCommandExecutionRequest,
	op *plugincontract.PluginConversationsOperationRequest,
) (*plugincontract.PluginInvocationResult, error) {
	opened, err := trawlkit.OpenExternalPluginArchiveStore(ctx, execReq.TrawlerArchivePaths.TrawlerArchivePath, trawlkit.ArchiveStoreAccessReadOnlyRequired)
	if err != nil {
		return nil, err
	}
	if opened != nil {
		defer func() { _ = opened.Close() }()
		execReq.OpenedTrawlerArchiveStore = opened
	}
	resp, err := trawlkit.ExecuteConversationsForExternalPluginSDK(ctx, trawler, execReq, trawlkit.ConversationQuery{
		Limit:  int(op.GetResultLimit()),
		All:    op.GetIncludeAllConversations(),
		Unread: op.GetUnreadOnly(),
		PersonConversationFilterResolvedAcrossTrawlerArchives: op.GetResolvedPersonConversationFilter(),
	})
	if err != nil {
		return nil, err
	}
	return &plugincontract.PluginInvocationResult{
		Success: &plugincontract.PluginInvocationResult_Conversations{Conversations: resp},
	}, nil
}

func runSDKPeopleSnapshot(
	ctx context.Context,
	trawler trawlkit.Trawler,
	execReq *trawlkit.TrawlerCommandExecutionRequest,
) (*plugincontract.PluginInvocationResult, error) {
	provider, ok := trawler.(trawlkit.PeopleSnapshotProvider)
	if !ok {
		return nil, errors.New("plugin trawler does not support people snapshots")
	}
	opened, err := trawlkit.OpenExternalPluginArchiveStore(ctx, execReq.TrawlerArchivePaths.TrawlerArchivePath, trawlkit.ArchiveStoreAccessReadOnlyRequired)
	if err != nil {
		return nil, err
	}
	if opened != nil {
		defer func() { _ = opened.Close() }()
		execReq.OpenedTrawlerArchiveStore = opened
	}
	snapshot, err := provider.PeopleSnapshot(ctx, execReq)
	if err != nil {
		return nil, err
	}
	return &plugincontract.PluginInvocationResult{
		Success: &plugincontract.PluginInvocationResult_PeopleSnapshot{PeopleSnapshot: snapshot},
	}, nil
}

func streamArchiveIndexChanges(
	ctx context.Context,
	trawler IndexedPlugin,
	execReq *trawlkit.TrawlerCommandExecutionRequest,
	sinceCursor string,
	writer *serializedPluginFrameWriter,
) error {
	if execReq.OpenedTrawlerArchiveStore == nil {
		return nil
	}
	return trawler.ExportArchiveIndexChanges(ctx, execReq, sinceCursor, func(batch *indexcontract.ArchiveIndexChangeBatch) error {
		if batch == nil {
			return nil
		}
		return writer.WriteFrame(&plugincontract.PluginStreamFrame{
			Kind: &plugincontract.PluginStreamFrame_ArchiveIndexChangeBatch{
				ArchiveIndexChangeBatch: batch,
			},
		})
	})
}
