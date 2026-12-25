package trawlkit

import (
	"context"
	"flag"
	"time"

	command "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/command"
	federation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	"github.com/opentrawl/opentrawl/trawlkit/render"
)

type TrawlerCommand struct {
	SharedTrawlerOperation                federation.SharedTrawlerOperation
	TrawlerCommandName                    string
	TrawlerCommandRunsAtNamespaceRoot     bool
	TrawlerCommandHelpDescription         string
	TrawlerCommandPositionalArgumentNames []string
	RegisterTrawlerCommandFlags           func(fs *flag.FlagSet)
	TrawlerCommandChangesArchive          bool
	TrawlerCommandDiscoveryPlacement      TrawlerCommandDiscoveryPlacement
	// Only a trawler's own commands may set another access than the default,
	// which opens the archive for writing when the command changes it and
	// read-only when it does not.
	TrawlerCommandArchiveAccess              TrawlerCommandArchiveAccess
	TrawlerCommandArchiveAccessWithoutWrites func(positionalArguments []string) (TrawlerCommandArchiveAccess, bool)
	TrawlerCommandMaximumExecutionTime       time.Duration
	ExecuteTrawlerCommand                    func(ctx context.Context, req *TrawlerCommandExecutionRequest) (*command.TrawlerCommandResponse, error)
	BuildTrawlerSpecificCommandActions       func(response *command.TrawlerCommandResponse) render.TrawlerSpecificCommandActions
}

type TrawlerCommandDiscoveryPlacement int

const (
	TrawlerCommandDiscoveryPlacementUnspecified TrawlerCommandDiscoveryPlacement = iota
	TrawlerCommandShownInBareTrawlOverviewAndTrawlerNamespaceHelp
	TrawlerCommandShownOnlyInTrawlerNamespaceHelp
	TrawlerCommandRoutedOnlyByRootSharedCommand
)

type TrawlerCommandArchiveAccess int

const (
	TrawlerCommandArchiveAccessDefault TrawlerCommandArchiveAccess = iota
	TrawlerCommandArchiveAccessNone
	// TrawlerCommandArchiveAccessOptional opens the archive read-only when it exists. It is only
	// valid on non-mutating commands.
	TrawlerCommandArchiveAccessOptional
	// TrawlerCommandArchiveAccessRequired opens a bespoke command's archive, read-only for
	// non-mutating commands and read-write for mutating commands.
	TrawlerCommandArchiveAccessRequired
)
