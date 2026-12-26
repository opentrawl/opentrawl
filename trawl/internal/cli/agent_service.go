package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/render"
)

// agentArchiveService answers read-only agent and remote app requests for
// trawl mcp, and coalesces background archive updates after authenticated
// device ingest batches are staged.
type agentArchiveService struct {
	stateRoot                                      string
	registeredTrawlerManifestSnapshotAtServerStart registeredTrawlerManifestSnapshot
	installedTrawlersDiscoveredAtServerStart       []InstalledTrawler
	coalescedUpdateMutex                           sync.Mutex
	coalescedUpdateCtx                             context.Context
	coalescedUpdateCancel                          context.CancelFunc
	coalescedUpdateStopped                         bool
	coalescedUpdateTimers                          map[string]*time.Timer
	coalescedUpdateRunning                         map[string]bool
	coalescedUpdateRerun                           map[string]bool
}

func newAgentArchiveService(ctx context.Context, stateRoot string) *agentArchiveService {
	snapshot := buildRegisteredTrawlerManifestSnapshotForContext(ctx, stateRoot)
	updateCtx, updateCancel := context.WithCancel(context.Background())
	return &agentArchiveService{
		stateRoot: stateRoot,
		registeredTrawlerManifestSnapshotAtServerStart: snapshot,
		installedTrawlersDiscoveredAtServerStart:       snapshot.installedTrawlers,
		coalescedUpdateCtx:                             updateCtx,
		coalescedUpdateCancel:                          updateCancel,
		coalescedUpdateTimers:                          map[string]*time.Timer{},
		coalescedUpdateRunning:                         map[string]bool{},
		coalescedUpdateRerun:                           map[string]bool{},
	}
}

const (
	remoteIngestUpdateCoalesceDelay     = 3 * time.Second
	remoteIngestUpdateLockRetryDelay    = 15 * time.Second
	remoteIngestUpdateLockMaxRetryCount = 60
)

// stopBackgroundUpdates cancels any pending debounced ingest timers and any
// in-flight background update on server shutdown.
func (service *agentArchiveService) stopBackgroundUpdates() {
	service.coalescedUpdateMutex.Lock()
	service.coalescedUpdateStopped = true
	cancel := service.coalescedUpdateCancel
	for id, timer := range service.coalescedUpdateTimers {
		timer.Stop()
		delete(service.coalescedUpdateTimers, id)
	}
	for id := range service.coalescedUpdateRerun {
		delete(service.coalescedUpdateRerun, id)
	}
	service.coalescedUpdateMutex.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (service *agentArchiveService) resumeMobileLogs() {
	for _, source := range supportedRemoteIngestSourceIdentities {
		pending, err := trawlkit.MobileLogNeedsReplay(service.coalescedUpdateCtx, service.stateRoot, trawlkit.NewRegisteredTrawlerIdentity(source))
		if pending || err != nil {
			service.scheduleCoalescedTrawlerUpdate(source)
		}
	}
}

// scheduleCoalescedTrawlerUpdate debounces background archive updates after a
// device stages one or more immutable ingest batches, so multi-chunk backfills
// acknowledge quickly and then import and index in one clean pass.
func (service *agentArchiveService) scheduleCoalescedTrawlerUpdate(trawlerIdentity string) {
	service.coalescedUpdateMutex.Lock()
	defer service.coalescedUpdateMutex.Unlock()
	if service.coalescedUpdateStopped {
		return
	}
	if service.coalescedUpdateCtx == nil {
		service.coalescedUpdateCtx, service.coalescedUpdateCancel = context.WithCancel(context.Background())
	}
	if service.coalescedUpdateTimers == nil {
		service.coalescedUpdateTimers = map[string]*time.Timer{}
		service.coalescedUpdateRunning = map[string]bool{}
		service.coalescedUpdateRerun = map[string]bool{}
	}
	if service.coalescedUpdateRunning[trawlerIdentity] {
		service.coalescedUpdateRerun[trawlerIdentity] = true
		return
	}
	// Do not defer import indefinitely while history is streaming.
	if service.coalescedUpdateTimers[trawlerIdentity] != nil {
		return
	}
	service.coalescedUpdateTimers[trawlerIdentity] = time.AfterFunc(remoteIngestUpdateCoalesceDelay, func() {
		service.runCoalescedTrawlerUpdate(trawlerIdentity)
	})
}

func (service *agentArchiveService) runCoalescedTrawlerUpdate(trawlerIdentity string) {
	service.coalescedUpdateMutex.Lock()
	delete(service.coalescedUpdateTimers, trawlerIdentity)
	if service.coalescedUpdateStopped {
		service.coalescedUpdateMutex.Unlock()
		return
	}
	if service.coalescedUpdateRunning[trawlerIdentity] {
		service.coalescedUpdateRerun[trawlerIdentity] = true
		service.coalescedUpdateMutex.Unlock()
		return
	}
	parentCtx := service.coalescedUpdateCtx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	service.coalescedUpdateRunning[trawlerIdentity] = true
	service.coalescedUpdateMutex.Unlock()

	for {
		var lastErr error
		for attempt := 0; attempt <= remoteIngestUpdateLockMaxRetryCount; attempt++ {
			if parentCtx.Err() != nil {
				break
			}
			ctx, cancel := context.WithTimeout(parentCtx, 10*time.Minute)
			updateRuntime := &Runtime{
				ctx:       ctx,
				output:    render.NewTrawlCommandOutput(&bytes.Buffer{}, &bytes.Buffer{}, "trawl"),
				root:      &CLI{},
				now:       time.Now,
				timeout:   registeredTrawlerCommandTimeout,
				stateRoot: service.stateRoot,
			}
			_ = updateRuntime.startLogRun("ingest-update " + trawlerIdentity)
			lastErr = (&UpdateCmd{Args: []string{trawlerIdentity}}).Run(updateRuntime)
			_ = updateRuntime.finishLogRun(lastErr)
			cancel()

			if lastErr == nil || parentCtx.Err() != nil {
				break
			}
			var alreadyRunning updateAlreadyRunningError
			pending, replayErr := trawlkit.MobileLogNeedsReplay(parentCtx, service.stateRoot, trawlkit.NewRegisteredTrawlerIdentity(trawlerIdentity))
			if (errors.As(lastErr, &alreadyRunning) || pending || replayErr != nil) && attempt < remoteIngestUpdateLockMaxRetryCount {
				timer := time.NewTimer(remoteIngestUpdateLockRetryDelay)
				select {
				case <-parentCtx.Done():
					timer.Stop()
				case <-timer.C:
				}
				continue
			}
			break
		}

		service.coalescedUpdateMutex.Lock()
		if !service.coalescedUpdateStopped && service.coalescedUpdateRerun[trawlerIdentity] {
			delete(service.coalescedUpdateRerun, trawlerIdentity)
			service.coalescedUpdateMutex.Unlock()
			continue
		}
		delete(service.coalescedUpdateRunning, trawlerIdentity)
		service.coalescedUpdateMutex.Unlock()
		return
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
