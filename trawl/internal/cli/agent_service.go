package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/netip"
	"os/exec"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/render"
)

// agentArchiveService answers read-only agent and remote app requests for
// trawl mcp. It finds the installed trawlers once, at start, and runs each
// request restricted to the requesting token's allowed sources.
type agentArchiveService struct {
	stateRoot                                      string
	registeredTrawlerManifestSnapshotAtServerStart registeredTrawlerManifestSnapshot
	installedTrawlersDiscoveredAtServerStart       []InstalledTrawler
}

func newAgentArchiveService(ctx context.Context, stateRoot string) *agentArchiveService {
	snapshot := buildRegisteredTrawlerManifestSnapshotForContext(ctx, stateRoot)
	return &agentArchiveService{
		stateRoot: stateRoot,
		registeredTrawlerManifestSnapshotAtServerStart: snapshot,
		installedTrawlersDiscoveredAtServerStart:       snapshot.installedTrawlers,
	}
}

// newAgentRequestRuntime builds a scoped Runtime for one MCP or remote archive
// request.
func (service *agentArchiveService) newAgentRequestRuntime(ctx context.Context, scope agentSourceScope) *Runtime {
	requestCtx := withAgentServingContext(ctx, agentServingContext{
		installedTrawlersDiscoveredAtServerStart: service.installedTrawlersDiscoveredAtServerStart,
		agentSourceScope:                         scope,
	})
	if !scope.allSourcesAllowed {
		allowedSources := make([]string, 0, len(scope.allowedSourceIdentities))
		for sourceIdentity := range scope.allowedSourceIdentities {
			allowedSources = append(allowedSources, sourceIdentity)
		}
		requestCtx = trawlkit.WithAllowedSourceIdentities(requestCtx, allowedSources)
	}
	return &Runtime{
		ctx:       requestCtx,
		output:    render.NewTrawlCommandOutput(&bytes.Buffer{}, &bytes.Buffer{}, "trawl"),
		root:      &CLI{},
		now:       time.Now,
		timeout:   registeredTrawlerCommandTimeout,
		stateRoot: service.stateRoot,
	}
}

var tailscaleIPv4Prefix = netip.MustParsePrefix("100.64.0.0/10")

// detectTailscaleIdentity returns this machine's Tailscale MagicDNS host name
// and its Tailscale CGNAT IPv4 address (100.64.0.0/10), or empty strings when
// Tailscale is not running.
func detectTailscaleIdentity(ctx context.Context) (string, string) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for _, tailscaleExecutable := range []string{
		"tailscale",
		"/Applications/Tailscale.app/Contents/MacOS/Tailscale",
		"/opt/homebrew/bin/tailscale",
		"/usr/local/bin/tailscale",
		"/run/current-system/sw/bin/tailscale",
		"/nix/var/nix/profiles/default/bin/tailscale",
		"/usr/bin/tailscale",
	} {
		encoded, err := exec.CommandContext(ctx, tailscaleExecutable, "status", "--json").Output() // #nosec G204 -- fixed executable names.
		if err != nil {
			continue
		}
		var tailscaleStatus struct {
			Self struct {
				DNSName      string   `json:"DNSName"`
				TailscaleIPs []string `json:"TailscaleIPs"`
			} `json:"Self"`
		}
		if json.Unmarshal(encoded, &tailscaleStatus) != nil {
			continue
		}
		dnsName := strings.TrimSuffix(tailscaleStatus.Self.DNSName, ".")
		var tailscaleIPv4 string
		for _, rawIP := range tailscaleStatus.Self.TailscaleIPs {
			if address, err := netip.ParseAddr(rawIP); err == nil && tailscaleIPv4Prefix.Contains(address) {
				tailscaleIPv4 = rawIP
				break
			}
		}
		if dnsName != "" || tailscaleIPv4 != "" {
			return dnsName, tailscaleIPv4
		}
	}
	return "", ""
}
