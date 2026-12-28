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
	"os"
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
	gitHubPluginPath = regexp.MustCompile(`^([a-zA-Z0-9-]{1,39}/[a-zA-Z0-9_.-]{1,100})(?:/tree/([a-zA-Z0-9_./+-]+))?$`)
	gitHubCommitSHA  = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

func (c *PluginDiscoverCmd) Run(r *Runtime) error {
	repoPath, github := strings.CutPrefix(c.URL, "https://github.com/")
	repoPath = strings.TrimSuffix(repoPath, "/")
	parts := gitHubPluginPath.FindStringSubmatch(repoPath)
	if !github || !fs.ValidPath(repoPath) || parts == nil {
		return render.ExternalPluginCommandUsageFailed("Use a public GitHub repository URL or a tree URL ending in /plugins or /plugins/trawl-ID")
	}
	repository := gitHubPluginRepository(strings.TrimSuffix(parts[1], ".git"))
	if !fs.ValidPath(string(repository)) {
		return render.ExternalPluginCommandUsageFailed("Invalid GitHub repository")
	}
	ref := parts[2]
	var directory gitHubPluginDirectory
	if ref == "" {
		ref = "HEAD"
	} else if n := strings.LastIndex(ref, "/plugins/"); n >= 0 {
		directory = gitHubPluginDirectory(ref[n+len("/plugins/"):])
		ref = ref[:n]
	} else {
		ref = strings.TrimSuffix(ref, "/plugins")
	}
	revision := gitHubPluginRevision(ref)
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
	commit := string(revision)
	if !gitHubCommitSHA.MatchString(commit) {
		resolved, err := repository.readMetadata(ctx, "/commits/"+url.PathEscape(commit), "application/vnd.github.sha")
		if err != nil {
			return nil, fmt.Errorf("resolve GitHub repository revision: %w", err)
		}
		commit = strings.TrimSpace(string(resolved))
		if !gitHubCommitSHA.MatchString(commit) {
			return nil, errors.New("GitHub returned an invalid commit ID")
		}
	}

	// Resolve once, then read the plugins tree at that commit even if the branch moves.
	body, err := repository.readMetadata(ctx, "/git/trees/"+commit+":plugins", "application/vnd.github+json")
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
	req.Header.Set("User-Agent", "OpenTrawl")
	// Only the host talks to the fixed API origin. Never send this credential to
	// a repository URL, a redirect destination or a plugin.
	if token := os.Getenv("TRAWL_GITHUB_TOKEN"); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	switch response.StatusCode {
	case http.StatusOK:
		return io.ReadAll(io.LimitReader(response.Body, 1<<20))
	case http.StatusUnauthorized:
		return nil, errors.New("GitHub rejected the repository token. Check TRAWL_GITHUB_TOKEN")
	case http.StatusForbidden, http.StatusTooManyRequests:
		if response.Header.Get("X-RateLimit-Remaining") == "0" || response.StatusCode == http.StatusTooManyRequests {
			return nil, errors.New("GitHub API rate limit reached. Retry later or supply a repository read token in TRAWL_GITHUB_TOKEN")
		}
		return nil, errors.New("GitHub denied repository access")
	case http.StatusNotFound:
		return nil, errGitHubMetadataNotFound
	default:
		return nil, fmt.Errorf("GitHub returned HTTP %d", response.StatusCode)
	}
}
