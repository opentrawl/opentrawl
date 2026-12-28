// Package livearchive builds standalone Go trawlers from a paginated reader.
// The reader owns the source schema, identity and refresh semantics. The host
// grants access and publishes each committed page to the shared index.
package livearchive

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/control"
	"github.com/opentrawl/opentrawl/trawlkit/pluginproxy"
	"github.com/opentrawl/opentrawl/trawlkit/pluginruntime"
	"github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	"github.com/opentrawl/opentrawl/trawlkit/proto/trawl/index"
	"github.com/opentrawl/opentrawl/trawlkit/proto/trawl/plugin"
	"github.com/opentrawl/opentrawl/trawlkit/proto/trawl/presentation"
	"github.com/opentrawl/opentrawl/trawlkit/render"
)

type SourceID string
type SourceName string
type RecordKind string
type AccountID string
type ArchiveSchema string
type HTTPSHost string

// RecordURL is an optional permanent HTTPS link without credentials, query or fragment.
type RecordURL string

// Reader describes one collection. Use different named Go types for a record
// identifier, the position within a scan and the starting point for the next one.
type Reader[ID, Page, Checkpoint ~string] struct {
	ID               SourceID
	Name             SourceName
	Singular, Plural RecordKind
	Coverage         string
	Host             HTTPSHost
	Privacy          control.Privacy
	Schema           ArchiveSchema
	// A nil credential means public access. Private sources must verify the
	// account both at connect time and when a scan starts.
	Credential *Credential
	Identify   func(context.Context, Client) (AccountID, error)
	// Detail reads source-native fields locally when the index projection
	// alone cannot describe the record. The default opens the indexed text.
	Detail   func(context.Context, *sql.DB, ID) (*presentation.TrawlerSpecificCommandDetailPresentation, error)
	ReadPage func(context.Context, Client, Position[Page, Checkpoint], *Changes[ID]) (Next[Page, Checkpoint], error)
}

type Position[Page, Checkpoint ~string] struct {
	Started       time.Time
	Resume        Page
	LastCompleted Checkpoint
}

// Next can be constructed only through More or Complete. The zero value fails
// before commit, so an accidental early return cannot acknowledge a scan.
type Next[Page, Checkpoint ~string] struct {
	page       Page
	checkpoint Checkpoint
}

func (p Position[Page, Checkpoint]) More(next Page) Next[Page, Checkpoint] {
	return Next[Page, Checkpoint]{page: next}
}

func (p Position[Page, Checkpoint]) Complete(checkpoint Checkpoint) Next[Page, Checkpoint] {
	return Next[Page, Checkpoint]{checkpoint: checkpoint}
}

// Record separates native evidence from the disposable search projection.
// Store runs inside the same transaction, only when this record changed.
// The library assigns both references from ID. Do not retain the transaction.
type Record[ID ~string] struct {
	ID       ID
	URL      RecordURL
	Original []byte
	Index    *index.IndexedArchiveRecordUpsert
	Store    func(context.Context, *sql.Tx) error
}

type readerPlugin[ID, Page, Checkpoint ~string] struct {
	Reader[ID, Page, Checkpoint]
	credentialFile string
}

func Serve[ID, Page, Checkpoint ~string](reader Reader[ID, Page, Checkpoint]) int {
	if reader.ReadPage == nil || reader.Singular == "" || reader.Plural == "" {
		return pluginruntime.ReportPluginStartupFailure(render.ExternalPluginOperationFailed("Specify the record names and page reader"))
	}
	if reader.Credential != nil && (reader.Identify == nil || reader.Credential.apply == nil) {
		return pluginruntime.ReportPluginStartupFailure(render.ExternalPluginOperationFailed("An authenticated reader needs a credential and account lookup"))
	}
	if host, err := pluginproxy.NormalizeHostAndPort(string(reader.Host) + ":443"); err != nil || host != string(reader.Host)+":443" || strings.ContainsAny(string(reader.Host), ":/@?#") {
		return pluginruntime.ReportPluginStartupFailure(render.ExternalPluginOperationFailed("Specify one lowercase HTTPS hostname without scheme, path or port"))
	}
	return serveWithCGOAndSQLiteFTS5(&readerPlugin[ID, Page, Checkpoint]{Reader: reader})
}

func (r *readerPlugin[ID, Page, Checkpoint]) RegisteredTrawlerDeclaration() trawlkit.RegisteredTrawlerDeclaration {
	return trawlkit.RegisteredTrawlerDeclaration{
		RegisteredTrawler:                trawlkit.NewRegisteredTrawlerIdentity(string(r.ID)),
		RegisteredTrawlerCommandName:     string(r.ID),
		RegisteredTrawlerDisplayName:     string(r.Name),
		RegisteredTrawlerPrivacyBoundary: r.Privacy,
		SourceFreshnessDependency:        federation.SourceFreshnessDependency_SOURCE_FRESHNESS_DEPENDENCY_NONE,
		RegisteredTrawlerBranding:        &federation.TrawlerBranding{SymbolName: "archivebox", AccentColor: "#3569B0"},
	}
}

func (r *readerPlugin[ID, Page, Checkpoint]) DeclaredPluginCapabilities() *plugin.PluginDeclaredCapabilities {
	caps := &plugin.PluginDeclaredCapabilities{DeclaredNetworkHosts: []string{string(r.Host) + ":443"}}
	if r.Credential != nil {
		caps.DeclaredReadSecretKeys = []string{credentialKey}
		caps.RequiredUpdateSecretKeys = []string{credentialKey}
		caps.DeclaredWriteSecretKeys = []string{credentialKey}
	}
	return caps
}

func (*readerPlugin[ID, Page, Checkpoint]) LoadTrawlerConfiguration(trawlkit.TrawlerConfigurationFilePath) error {
	return nil
}

func (r *readerPlugin[ID, Page, Checkpoint]) PrepareArchiveUpdate(req *trawlkit.TrawlerCommandExecutionRequest) error {
	if req.PluginHTTPClient == nil {
		return render.ExternalPluginOperationFailed("Approve the source HTTPS host before updating")
	}
	if r.Credential != nil && len(req.BrokeredSecrets[credentialKey]) == 0 {
		return render.AccountNeedsReconnect(string(r.Name))
	}
	return nil
}

// Client authenticates only to the approved origin. Get returns the response
// headers for provider pagination. The caller must close the response body.
type Client struct {
	host      HTTPSHost
	http      *http.Client
	authorize *Credential
	key       []byte
	retryPath string
}

func (c Client) Get(ctx context.Context, path string, query url.Values) (*http.Response, error) {
	if err := c.checkRetryTime(); err != nil {
		return nil, err
	}
	target := url.URL{Scheme: "https", Host: string(c.host), Path: path, RawQuery: query.Encode()}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, render.ExternalPluginOperationFailed("Invalid source request")
	}
	request.Header.Set("User-Agent", "OpenTrawl")
	if c.authorize != nil {
		c.authorize.apply(request, c.key)
	}
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, render.ExternalPluginOperationFailed("Could not reach " + string(c.host))
	}
	if response.StatusCode == http.StatusOK {
		return response, nil
	}
	_ = response.Body.Close()
	switch response.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, render.AccountNeedsReconnect(string(c.host))
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return nil, c.retryAfter(response.Header.Get("Retry-After"), response.StatusCode)
	default:
		return nil, render.ExternalPluginOperationFailed(string(c.host) + " returned " + http.StatusText(response.StatusCode))
	}
}
