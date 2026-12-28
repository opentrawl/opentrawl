//go:build cgo && sqlite_fts5

package livearchive

import (
	"bytes"
	"context"
	"flag"
	"io"
	"net/http"
	"os"

	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/proto/trawl/command"
	"github.com/opentrawl/opentrawl/trawlkit/render"
)

const credentialKey = "api-key"

type Credential struct{ apply func(*http.Request, []byte) }
type BasicUsername string

func BasicAuth(user BasicUsername) *Credential {
	return &Credential{apply: func(req *http.Request, key []byte) { req.SetBasicAuth(string(user), string(key)) }}
}

func BearerToken() *Credential {
	return &Credential{apply: func(req *http.Request, key []byte) { req.Header.Set("Authorization", "Bearer "+string(key)) }}
}

func (r *readerPlugin[ID, Page, Checkpoint]) TrawlerCommands() []trawlkit.TrawlerCommand {
	commands := trawlkit.IndexedArchiveCommands()
	if r.Credential == nil {
		return commands
	}
	connect := trawlkit.TrawlerCommand{
		TrawlerCommandName:               "connect",
		TrawlerCommandHelpDescription:    "Check the account and save its credential",
		TrawlerCommandDiscoveryPlacement: trawlkit.TrawlerCommandShownOnlyInTrawlerNamespaceHelp,
		RegisterTrawlerCommandFlags: func(flags *flag.FlagSet) {
			flags.StringVar(&r.credentialFile, "file", "", "Private file containing the credential")
		},
		TrawlerCommandChangesArchive: true,
		TrawlerCommandArchiveAccess:  trawlkit.TrawlerCommandArchiveAccessNone,
		ExecuteTrawlerCommand:        r.connect,
	}
	disconnect := trawlkit.TrawlerCommand{
		TrawlerCommandName:               "disconnect",
		TrawlerCommandHelpDescription:    "Forget the credential and keep the archive",
		TrawlerCommandDiscoveryPlacement: trawlkit.TrawlerCommandShownOnlyInTrawlerNamespaceHelp,
		TrawlerCommandChangesArchive:     true,
		TrawlerCommandArchiveAccess:      trawlkit.TrawlerCommandArchiveAccessNone,
		ExecuteTrawlerCommand:            r.disconnect,
	}
	return append(commands, connect, disconnect)
}

func (r *readerPlugin[ID, Page, Checkpoint]) session(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest, key []byte) (Client, AccountID, error) {
	if req.PluginHTTPClient == nil {
		return Client{}, "", render.ExternalPluginOperationFailed("Approve the source HTTPS host first")
	}
	site := Client{host: r.Host, http: req.PluginHTTPClient, authorize: r.Credential, key: key}
	if r.Identify == nil {
		return site, AccountID(r.Host), nil
	}
	account, err := r.Identify(ctx, site)
	if err != nil {
		return Client{}, "", err
	}
	if account == "" {
		return Client{}, "", render.ExternalPluginOperationFailed("Missing source account identifier")
	}
	return site, account, nil
}

func (r *readerPlugin[ID, Page, Checkpoint]) connect(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*command.TrawlerCommandResponse, error) {
	file, err := os.Open(r.credentialFile)
	if err != nil {
		return nil, render.OptionFileCouldNotBeRead("file")
	}
	defer func() { _ = file.Close() }()
	const maxBytes = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	defer clear(raw)
	key := bytes.TrimSpace(raw)
	if err != nil || len(raw) > maxBytes || len(key) == 0 || bytes.ContainsAny(key, "\r\n\x00") {
		return nil, render.ExternalPluginOperationFailed("Supply a single credential in a private file")
	}
	_, account, err := r.session(ctx, req, key)
	if err != nil {
		return nil, err
	}
	archive, err := trawlkit.OpenExternalPluginArchiveStore(ctx, req.TrawlerArchivePaths.TrawlerArchivePath, trawlkit.ArchiveStoreAccessReadOnlyOptional)
	if err != nil {
		return nil, err
	}
	if archive != nil {
		defer func() { _ = archive.Close() }()
		progress, err := readProgress(ctx, archive.DB())
		if err != nil {
			return nil, err
		}
		if err = progress.checkAccount(account); err != nil {
			return nil, err
		}
	}
	return r.changeCredential(req, key)
}

func (r *readerPlugin[ID, Page, Checkpoint]) disconnect(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*command.TrawlerCommandResponse, error) {
	// The status sandbox never receives credentials. Pause refresh until the
	// next successful sync without affecting offline access.
	path := req.TrawlerArchivePaths.TrawlerArchivePath
	if _, err := os.Stat(path); err == nil {
		archive, err := trawlkit.OpenExternalPluginArchiveStore(ctx, path, trawlkit.ArchiveStoreAccessReadWrite)
		if err != nil {
			return nil, err
		}
		defer func() { _ = archive.Close() }()
		if _, err = archive.DB().ExecContext(ctx, syncSchema+"UPDATE reader_sync SET paused=1"); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	return r.changeCredential(req, nil)
}

func (r *readerPlugin[ID, Page, Checkpoint]) changeCredential(req *trawlkit.TrawlerCommandExecutionRequest, key []byte) (*command.TrawlerCommandResponse, error) {
	if req.RecordSecretMutation == nil {
		return nil, render.OpenTrawlBuildCannotUseKeychain()
	}
	remove := len(key) == 0
	if err := req.RecordSecretMutation(credentialKey, key, remove); err != nil {
		return nil, err
	}
	kind := command.AccountConnectionChangeKind_ACCOUNT_CONNECTION_CHANGE_KIND_CONNECTED
	if remove {
		kind = command.AccountConnectionChangeKind_ACCOUNT_CONNECTION_CHANGE_KIND_DISCONNECTED
	}
	change := &command.AccountConnectionChangeResponse{
		AccountConnectionChangeKind:     kind,
		TrawlerCommandName:              string(r.ID),
		TrawlerDisplayName:              string(r.Name),
		AccountProviderDisplayName:      string(r.Host),
		LocalArchiveKeptOnMac:           remove,
		ConnectCommandRequiresArguments: true,
	}
	return &command.TrawlerCommandResponse{TypedTrawlerCommandResponse: &command.TrawlerCommandResponse_AccountConnectionChangeResponse{AccountConnectionChangeResponse: change}}, nil
}
