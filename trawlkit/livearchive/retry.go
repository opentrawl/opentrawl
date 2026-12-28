package livearchive

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/render"
)

func (r *readerPlugin[ID, Page, Checkpoint]) newClient(req *trawlkit.TrawlerCommandExecutionRequest, key []byte) Client {
	return Client{host: r.Host, http: req.PluginHTTPClient, authorize: r.Credential, key: key,
		retryPath: filepath.Join(req.TrawlerArchivePaths.TrawlerArchiveDirectoryPath, "retry-after")}
}

// Each page runs in a new process. A server-directed pause must survive the
// failed page's rollback and apply to both scheduled and manual requests.
func (c Client) checkRetryTime() error {
	raw, err := os.ReadFile(c.retryPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	until, err := time.Parse(time.RFC3339, string(raw))
	if err != nil {
		return err
	}
	if time.Now().Before(until) {
		return retryNotice(c.host, until)
	}
	return os.Remove(c.retryPath)
}

func (c Client) retryAfter(header string, code int) error {
	header = strings.TrimSpace(header)
	until, err := http.ParseTime(header)
	if err != nil {
		seconds, err := strconv.ParseUint(header, 10, 32)
		if err != nil {
			return render.ExternalPluginOperationFailed(string(c.host) + " returned " + http.StatusText(code) + ". Retry later")
		}
		until = time.Now().Add(time.Duration(seconds) * time.Second)
	}
	if err := os.WriteFile(c.retryPath, []byte(until.UTC().Format(time.RFC3339Nano)), 0600); err != nil {
		return err
	}
	return retryNotice(c.host, until)
}

func retryNotice(host HTTPSHost, until time.Time) error {
	return render.ExternalPluginOperationFailed(string(host) + " requested a pause until " + until.UTC().Format(time.RFC3339))
}
