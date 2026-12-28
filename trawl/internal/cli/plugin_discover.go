package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit/render"
	"github.com/opentrawl/opentrawl/trawlkit/secrets"
)

type PluginDiscoverCmd struct {
	URL string `arg:"" name:"url" help:"Public GitHub repository or tree URL ending in /plugins or /plugins/trawl-ID"`
}

type gitHubPluginRepository string
type gitHubPluginRevision string
type gitHubPluginDirectory string

var (
	gitHubPluginPath = regexp.MustCompile(`^([a-zA-Z0-9-]{1,39}/[a-zA-Z0-9_.-]{1,100})(?:/tree/([a-zA-Z0-9_./+-]+)/plugins(?:/([^/]+))?)?$`)
	gitHubCommitSHA  = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

func (c *PluginDiscoverCmd) Run(r *Runtime) error {
	repoPath, github := strings.CutPrefix(c.URL, "https://github.com/")
	repoPath = strings.TrimSuffix(repoPath, "/")
	parts := gitHubPluginPath.FindStringSubmatch(repoPath)
	if !github || !fs.ValidPath(repoPath) || parts == nil {
		return render.ExternalPluginCommandUsageFailed("Use a public GitHub repository URL or a tree URL ending in /plugins or /plugins/trawl-ID")
	}
	repository := gitHubPluginRepository(parts[1])
	revision := gitHubPluginRevision(parts[2])
	if revision == "" {
		revision = "HEAD"
	}
	directory := gitHubPluginDirectory(parts[3])
	if directory != "" && !directory.isPlugin() {
		return render.ExternalPluginCommandUsageFailed("Use a plugin directory named plugins/trawl-ID")
	}
	ctx, cancel := context.WithTimeout(r.ctx, r.timeout)
	defer cancel()
	sources, err := repository.pluginSources(ctx, revision, directory)
	if err != nil {
		return render.ExternalPluginOperationFailed(err.Error())
	}
	if directory != "" && len(sources) == 0 {
		return render.ExternalPluginOperationFailed("GitHub plugin directory not found at this revision")
	}
	return r.output.WritePluginSourceURLs(sources)
}

func (directory gitHubPluginDirectory) isPlugin() bool {
	id, ok := strings.CutPrefix(string(directory), "trawl-")
	return ok && secrets.ValidatePluginIdentifier(id) == nil
}

func (repository gitHubPluginRepository) pluginSources(
	ctx context.Context, revision gitHubPluginRevision, directory gitHubPluginDirectory,
) ([]render.PluginSourceURL, error) {
	commit, err := repository.readMetadata(ctx, "/commits/"+url.PathEscape(string(revision)), "application/vnd.github.sha")
	if err != nil {
		return nil, fmt.Errorf("resolve public GitHub repository revision: %w", err)
	}
	if !gitHubCommitSHA.Match(commit) {
		return nil, errors.New("GitHub returned an invalid commit ID")
	}

	// Resolve once, then read the plugins tree at that commit even if the branch moves.
	body, err := repository.readMetadata(ctx, "/git/trees/"+string(commit)+":plugins", "application/vnd.github+json")
	if errors.Is(err, errGitHubMetadataNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list GitHub plugin directories: %w", err)
	}
	var listing struct {
		Tree []struct {
			Path gitHubPluginDirectory `json:"path"`
			Type string                `json:"type"`
		} `json:"tree"`
		Truncated bool `json:"truncated"`
	}
	if err := json.Unmarshal(body, &listing); err != nil || listing.Tree == nil || listing.Truncated {
		return nil, errors.New("GitHub returned an incomplete plugin directory listing")
	}
	var sources []render.PluginSourceURL
	for _, entry := range listing.Tree {
		if entry.Type == "tree" && entry.Path.isPlugin() && (directory == "" || directory == entry.Path) {
			sources = append(sources, render.PluginSourceURL(fmt.Sprintf("https://github.com/%s/tree/%s/plugins/%s", repository, commit, entry.Path)))
		}
	}
	return sources, nil
}

var errGitHubMetadataNotFound = errors.New("not found on GitHub")

func (repository gitHubPluginRepository) readMetadata(ctx context.Context, path, accept string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/repos/"+string(repository)+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	switch response.StatusCode {
	case http.StatusOK:
		return io.ReadAll(io.LimitReader(response.Body, 1<<20))
	case http.StatusNotFound:
		return nil, errGitHubMetadataNotFound
	default:
		return nil, fmt.Errorf("GitHub returned HTTP %d", response.StatusCode)
	}
}
