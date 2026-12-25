package beeper

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/opentrawl/opentrawl/plugins/trawl-beeper/internal/beeperapi"
	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/config"
	command "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/command"
	"github.com/opentrawl/opentrawl/trawlkit/render"
)

type beeperConnectFlagValues struct {
	token    string
	filePath string
}

func (t *BeeperTrawler) bindConnectFlags(fs *flag.FlagSet) {
	t.connectFlags = beeperConnectFlagValues{}
	fs.StringVar(&t.connectFlags.token, "token", "", "Beeper Desktop read-only Bearer token")
	fs.StringVar(&t.connectFlags.filePath, "file", "", "Read the Beeper Desktop read-only Bearer token from a local file")
}

func (t *BeeperTrawler) runConnect(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*command.TrawlerCommandResponse, error) {
	token, err := resolveTokenFromConnectFlags(t.connectFlags)
	if err != nil {
		return nil, err
	}
	if req.RecordSecretMutation == nil {
		return nil, render.OpenTrawlBuildCannotUseKeychain()
	}

	client, err := t.newBeeperDesktopClient(req, token)
	if err != nil {
		return nil, err
	}
	accounts, err := client.ListAccounts(ctx)
	if err != nil {
		return nil, t.beeperRequestFailure(req, err)
	}

	if err := req.RecordSecretMutation(beeperAccessTokenSecretKey, []byte(token), false); err != nil {
		return nil, fmt.Errorf("save beeper access token in keychain: %w", err)
	}

	connectedIdentifier := summarizeConnectedBeeperAccounts(accounts)
	if req.TrawlerCommandLog != nil {
		_ = req.TrawlerCommandLog.Info("beeper_connected", fmt.Sprintf("accounts=%d", len(accounts)))
	}
	return &command.TrawlerCommandResponse{
		TypedTrawlerCommandResponse: &command.TrawlerCommandResponse_AccountConnectionChangeResponse{
			AccountConnectionChangeResponse: &command.AccountConnectionChangeResponse{
				AccountConnectionChangeKind: command.AccountConnectionChangeKind_ACCOUNT_CONNECTION_CHANGE_KIND_CONNECTED,
				TrawlerCommandName:          beeperTrawlerIdentifier,
				TrawlerDisplayName:          beeperTrawlerDisplayName,
				AccountProviderDisplayName:  beeperProviderDisplayName,
				ConnectedAccountIdentifier:  connectedIdentifier,
			},
		},
	}, nil
}

func (t *BeeperTrawler) runDisconnect(_ context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*command.TrawlerCommandResponse, error) {
	if req.RecordSecretMutation == nil {
		return nil, render.OpenTrawlBuildCannotUseKeychain()
	}
	if err := req.RecordSecretMutation(beeperAccessTokenSecretKey, nil, true); err != nil {
		return nil, fmt.Errorf("delete beeper access token from keychain: %w", err)
	}
	if req.TrawlerCommandLog != nil {
		_ = req.TrawlerCommandLog.Info("beeper_disconnected", "archive_kept=true")
	}
	return &command.TrawlerCommandResponse{
		TypedTrawlerCommandResponse: &command.TrawlerCommandResponse_AccountConnectionChangeResponse{
			AccountConnectionChangeResponse: &command.AccountConnectionChangeResponse{
				AccountConnectionChangeKind: command.AccountConnectionChangeKind_ACCOUNT_CONNECTION_CHANGE_KIND_DISCONNECTED,
				TrawlerCommandName:          beeperTrawlerIdentifier,
				TrawlerDisplayName:          beeperTrawlerDisplayName,
				AccountProviderDisplayName:  beeperProviderDisplayName,
				LocalArchiveKeptOnMac:       true,
			},
		},
	}, nil
}

func resolveTokenFromConnectFlags(flags beeperConnectFlagValues) (string, error) {
	token := strings.TrimSpace(flags.token)
	filePath := strings.TrimSpace(flags.filePath)
	if token != "" && filePath != "" {
		return "", render.OptionsCannotBeUsedTogether("token", "file")
	}
	if filePath != "" {
		fileContents, err := os.ReadFile(filePath)
		if err != nil {
			return "", render.OptionFileCouldNotBeRead("file")
		}
		if token = strings.TrimSpace(string(fileContents)); token == "" {
			return "", render.OptionFileMustNotBeEmpty("file")
		}
	}
	if token == "" {
		return "", render.CommandFailureFromTrawler(
			render.CommandFailureKindCommandIsWrong,
			"Provide a Beeper Desktop read-only Bearer token with --token or --file PATH",
		)
	}
	return token, nil
}

func (t *BeeperTrawler) resolveBeeperAccessToken(req *trawlkit.TrawlerCommandExecutionRequest) (string, error) {
	if brokered := strings.TrimSpace(string(req.BrokeredSecrets[beeperAccessTokenSecretKey])); brokered != "" {
		return brokered, nil
	}
	if t.cfg.TokenFile != "" {
		fileContents, err := os.ReadFile(config.ExpandHome(t.cfg.TokenFile))
		token := strings.TrimSpace(string(fileContents))
		if err != nil || token == "" {
			return "", render.CommandFailureFromTrawler(
				render.CommandFailureKindArchiveOrOperationFailed,
				"The token_file in Beeper's config.toml could not be read or is empty",
			)
		}
		return token, nil
	}
	return "", render.TrawlerIsNotConnected(beeperTrawlerDisplayName)
}

func (t *BeeperTrawler) newBeeperDesktopClient(req *trawlkit.TrawlerCommandExecutionRequest, token string) (*beeperapi.BeeperDesktopClient, error) {
	// OpenTrawl gives a plugin an HTTP client only when a host was approved.
	if req.PluginHTTPClient == nil {
		return nil, render.CommandFailureFromTrawler(
			render.CommandFailureKindArchiveOrOperationFailed,
			"The Beeper plugin is not approved to connect to "+t.cfg.EffectiveAPIBaseURL(),
		)
	}
	return beeperapi.NewBeeperDesktopClient(t.cfg.EffectiveAPIBaseURL(), token, req.PluginHTTPClient, t.cfg.EffectiveRequestTimeout()), nil
}

// beeperRequestFailure words a failed connection for the person and puts its
// cause in the run log. Any other error reaches the log as it is.
func (t *BeeperTrawler) beeperRequestFailure(req *trawlkit.TrawlerCommandExecutionRequest, err error) error {
	var unreachable *beeperapi.BeeperUnreachableError
	var failure render.CommandFailure
	switch {
	case errors.Is(err, beeperapi.ErrBeeperRejectedToken):
		failure = render.AccountProviderNoLongerAcceptsConnection(beeperProviderDisplayName, beeperTrawlerDisplayName)
	case errors.As(err, &unreachable):
		failure = render.CommandFailureFromTrawler(
			render.CommandFailureKindArchiveOrOperationFailed,
			"Beeper Desktop did not respond at "+t.cfg.EffectiveAPIBaseURL(),
		)
	default:
		return err
	}
	_ = req.TrawlerCommandLog.Warn("beeper_request_failed", err.Error())
	return failure
}

func summarizeConnectedBeeperAccounts(accounts []beeperapi.BeeperAccount) string {
	seen := make(map[string]struct{}, len(accounts))
	var networks []string
	for _, acc := range accounts {
		name := resolveAccountNetworkName(acc)
		if name == "" {
			continue
		}
		key := strings.ToLower(name)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		networks = append(networks, name)
	}
	if len(networks) == 0 {
		return beeperDefaultSelfHostedHost
	}
	return strings.Join(networks, ", ")
}

func resolveAccountNetworkName(acc beeperapi.BeeperAccount) string {
	return firstNonEmpty(acc.Network, acc.Bridge.Type, acc.AccountID)
}
