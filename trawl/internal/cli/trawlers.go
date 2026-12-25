package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/opentrawl/opentrawl/calendar"
	"github.com/opentrawl/opentrawl/gmail"
	contacts "github.com/opentrawl/opentrawl/trawlers/contacts"
	health "github.com/opentrawl/opentrawl/trawlers/health"
	imessage "github.com/opentrawl/opentrawl/trawlers/imessage"
	inbox "github.com/opentrawl/opentrawl/trawlers/inbox"
	location "github.com/opentrawl/opentrawl/trawlers/location"
	mail "github.com/opentrawl/opentrawl/trawlers/mail"
	money "github.com/opentrawl/opentrawl/trawlers/money"
	notes "github.com/opentrawl/opentrawl/trawlers/notes"
	photos "github.com/opentrawl/opentrawl/trawlers/photos"
	reminders "github.com/opentrawl/opentrawl/trawlers/reminders"
	telegram "github.com/opentrawl/opentrawl/trawlers/telegram"
	whatsapp "github.com/opentrawl/opentrawl/trawlers/whatsapp"
	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/pluginruntime"
	federation "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	twitter "github.com/opentrawl/opentrawl/twitter"
	"google.golang.org/protobuf/proto"
)

type registeredTrawlerManifestSnapshot struct {
	installedTrawlers                         []InstalledTrawler
	registeredTrawlerCatalogEntries           []*federation.RegisteredTrawlerCatalogEntry
	registeredTrawlerCatalogConstructionError error
}

// trawlerFactories lists the trawlers that run inside trawl, in display order.
// bundledMultiCallPlugins and installed plugins follow them.
var trawlerFactories = []func() trawlkit.Trawler{
	func() trawlkit.Trawler { return imessage.New() },
	func() trawlkit.Trawler { return contacts.New() },
	func() trawlkit.Trawler { return mail.New() },
	func() trawlkit.Trawler { return gmail.New() },
	func() trawlkit.Trawler { return calendar.New() },
	func() trawlkit.Trawler { return photos.New() },
	func() trawlkit.Trawler { return inbox.New() },
	func() trawlkit.Trawler { return location.New() },
}

// bundledMultiCallPlugins lists first-party plugins compiled into the single
// multi-call trawl binary. Each plugin still runs out-of-process inside the
// exact same Seatbelt sandbox, capability policy, secret broker, and loopback
// HTTP allowlist proxy as standalone external plugins.
var bundledMultiCallPlugins = []pluginruntime.BundledMultiCallPluginRegistration{
	{PluginIdentifier: "health", Factory: func() trawlkit.Trawler { return health.New() }},
	{PluginIdentifier: "money", Factory: func() trawlkit.Trawler { return money.New() }},
	{PluginIdentifier: "notes", Factory: func() trawlkit.Trawler { return notes.New() }},
	{PluginIdentifier: "reminders", Factory: func() trawlkit.Trawler { return reminders.New() }},
	{PluginIdentifier: "telegram", Factory: func() trawlkit.Trawler { return telegram.New() }},
	{PluginIdentifier: "twitter", Factory: func() trawlkit.Trawler { return twitter.New() }},
	{PluginIdentifier: "whatsapp", Factory: func() trawlkit.Trawler { return whatsapp.New() }},
}

func buildRegisteredTrawlerManifestSnapshot() registeredTrawlerManifestSnapshot {
	return buildRegisteredTrawlerManifestSnapshotForContext(context.Background(), "")
}

func buildRegisteredTrawlerManifestSnapshotForContext(ctx context.Context, stateRoot string) registeredTrawlerManifestSnapshot {
	snapshot := registeredTrawlerManifestSnapshot{
		installedTrawlers:               make([]InstalledTrawler, 0, len(trawlerFactories)),
		registeredTrawlerCatalogEntries: make([]*federation.RegisteredTrawlerCatalogEntry, 0, len(trawlerFactories)),
	}
	seenRegisteredTrawlerIdentities := make(map[string]struct{}, len(trawlerFactories))
	for factoryIndex, newTrawler := range trawlerFactories {
		installedTrawler := installedTrawlerRunningInsideTrawl(newTrawler())
		if installedTrawler.TrawlerDiscoveryError == nil {
			registeredTrawlerIdentity := installedTrawlerIdentityText(installedTrawler)
			if _, identityAlreadyRegistered := seenRegisteredTrawlerIdentities[registeredTrawlerIdentity]; identityAlreadyRegistered {
				installedTrawler.TrawlerDiscoveryError = fmt.Errorf("duplicate manifest identity %q", registeredTrawlerIdentity)
			}
			seenRegisteredTrawlerIdentities[registeredTrawlerIdentity] = struct{}{}
		}
		snapshot.installedTrawlers = append(snapshot.installedTrawlers, installedTrawler)
		if installedTrawler.TrawlerDiscoveryError != nil {
			if snapshot.registeredTrawlerCatalogConstructionError == nil {
				snapshot.registeredTrawlerCatalogConstructionError = fmt.Errorf(
					"registered trawler catalogue entry %d: %w",
					factoryIndex,
					installedTrawler.TrawlerDiscoveryError,
				)
			}
			continue
		}
		snapshot.registeredTrawlerCatalogEntries = append(snapshot.registeredTrawlerCatalogEntries, availableTrawlerCatalogEntry(installedTrawler.RegisteredTrawlerManifest))
	}
	appendBundledMultiCallPluginsToSnapshot(seenRegisteredTrawlerIdentities, &snapshot)
	appendDiscoveredExternalPluginsToSnapshot(ctx, stateRoot, seenRegisteredTrawlerIdentities, &snapshot)
	return snapshot
}

func appendBundledMultiCallPluginsToSnapshot(
	seenIdentities map[string]struct{},
	snapshot *registeredTrawlerManifestSnapshot,
) {
	bundled := pluginruntime.LoadBundledMultiCallPlugins(bundledMultiCallPlugins)
	for _, plugin := range bundled {
		if id := strings.TrimSpace(plugin.PluginIdentifier); id != "" {
			seenIdentities[id] = struct{}{}
		}
	}
	appendDiscoveredPluginsToSnapshot(bundled, snapshot)
}

func appendDiscoveredExternalPluginsToSnapshot(
	ctx context.Context,
	stateRoot string,
	builtInIdentities map[string]struct{},
	snapshot *registeredTrawlerManifestSnapshot,
) {
	discovered := pluginruntime.DiscoverExternalPlugins(ctx, stateRoot, builtInIdentities)
	appendDiscoveredPluginsToSnapshot(discovered, snapshot)
}

func appendDiscoveredPluginsToSnapshot(
	discovered []pluginruntime.DiscoveredExternalPlugin,
	snapshot *registeredTrawlerManifestSnapshot,
) {
	for _, plugin := range discovered {
		manifest := plugin.Manifest.GetRegisteredTrawlerManifest()
		discoveryErr := plugin.DiscoveryError
		if discoveryErr == nil && manifest == nil {
			discoveryErr = errors.New("external plugin manifest is nil")
		}
		if discoveryErr == nil {
			manifest = proto.Clone(manifest).(*federation.RegisteredTrawlerManifest)
			id := trawlkit.RegisteredTrawlerIdentityText(manifest.GetRegisteredTrawler())
			discoveryErr = validateTrawlerPresentation(
				id,
				manifest.GetRegisteredTrawlerDisplayName(),
				manifest.GetTrawlerBranding(),
				manifest.GetSourceFreshnessDependency(),
			)
		} else if manifest == nil && strings.TrimSpace(plugin.PluginIdentifier) != "" {
			id := strings.TrimSpace(plugin.PluginIdentifier)
			manifest = &federation.RegisteredTrawlerManifest{
				RegisteredTrawler:            trawlkit.NewRegisteredTrawlerIdentity(id),
				RegisteredTrawlerCommandName: id,
				RegisteredTrawlerDisplayName: id,
			}
		}
		snapshot.installedTrawlers = append(snapshot.installedTrawlers, InstalledTrawler{
			RegisteredTrawlerManifest: manifest,
			TrawlerDiscoveryError:     discoveryErr,
			Trawler:                   plugin.Trawler,
		})
		if discoveryErr != nil {
			continue
		}
		snapshot.registeredTrawlerCatalogEntries = append(snapshot.registeredTrawlerCatalogEntries, availableTrawlerCatalogEntry(manifest))
	}
}

// availableTrawlerCatalogEntry fills in the release state because a Mac app
// that is already installed refuses an entry without one.
func availableTrawlerCatalogEntry(manifest *federation.RegisteredTrawlerManifest) *federation.RegisteredTrawlerCatalogEntry {
	return &federation.RegisteredTrawlerCatalogEntry{
		RegisteredTrawlerManifest:     manifest,
		RegisteredTrawlerReleaseState: federation.RegisteredTrawlerReleaseState_REGISTERED_TRAWLER_RELEASE_STATE_AVAILABLE,
		RegisteredTrawlerIsEnabled:    true,
	}
}

func installedTrawlerRunningInsideTrawl(trawler trawlkit.Trawler) InstalledTrawler {
	manifest, err := trawlkit.Manifest(trawler)
	if err == nil {
		registeredTrawlerIdentity := trawlkit.RegisteredTrawlerIdentityText(manifest.GetRegisteredTrawler())
		if registeredTrawlerIdentity == "" {
			err = errors.New("registered trawler identity is empty")
		} else {
			manifest.RegisteredTrawler.RegisteredTrawlerIdentity = registeredTrawlerIdentity
			err = validateTrawlerPresentation(
				registeredTrawlerIdentity,
				manifest.GetRegisteredTrawlerDisplayName(),
				manifest.GetTrawlerBranding(),
				manifest.GetSourceFreshnessDependency(),
			)
		}
	}
	return InstalledTrawler{RegisteredTrawlerManifest: manifest, TrawlerDiscoveryError: err, Trawler: trawler}
}

func registeredTrawlers() []trawlkit.Trawler {
	snapshot := buildRegisteredTrawlerManifestSnapshot()
	trawlers := make([]trawlkit.Trawler, 0, len(snapshot.installedTrawlers))
	for _, installedTrawler := range snapshot.installedTrawlers {
		if installedTrawler.TrawlerDiscoveryError == nil {
			trawlers = append(trawlers, installedTrawler.Trawler)
		}
	}
	return trawlers
}

func validateTrawlerPresentation(
	id, displayName string,
	branding *federation.TrawlerBranding,
	sourceFreshnessDependency federation.SourceFreshnessDependency,
) error {
	if id == "" {
		return fmt.Errorf("registered trawler manifest identity is empty")
	}
	if displayName == "" {
		return fmt.Errorf("registered trawler %q display name is empty", id)
	}
	if branding == nil || strings.TrimSpace(branding.SymbolName) == "" {
		return fmt.Errorf("registered trawler %q symbol name is empty", id)
	}
	if !validHexColour(branding.AccentColor) {
		return fmt.Errorf("registered trawler %q accent colour %q is not #RRGGBB", id, branding.AccentColor)
	}
	switch sourceFreshnessDependency {
	case federation.SourceFreshnessDependency_SOURCE_FRESHNESS_DEPENDENCY_NONE:
	case federation.SourceFreshnessDependency_SOURCE_FRESHNESS_DEPENDENCY_SOURCE_APP_RUNNING:
		if strings.TrimSpace(branding.GetBundleIdentifier()) == "" {
			return fmt.Errorf("registered trawler %q requires source app running but has no bundle identifier", id)
		}
	default:
		return fmt.Errorf("registered trawler %q has unspecified source freshness dependency", id)
	}
	return nil
}

func validHexColour(value string) bool {
	if len(value) != 7 || value[0] != '#' {
		return false
	}
	for _, char := range value[1:] {
		if (char < '0' || char > '9') && (char < 'A' || char > 'F') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

func ExecuteTrawlerWire(args []string) int {
	return trawlkit.ExecuteTrawlerWireChild(args[1:], registeredTrawlers())
}

// ExecuteBundledPluginWorker runs one bundled first-party plugin as a sandboxed
// protobuf worker process invoked via trawlkit.HiddenBundledPluginWorkerSubcommand.
func ExecuteBundledPluginWorker(args []string) int {
	if len(args) != 1 {
		return pluginruntime.ServeBundledPluginWorkerError(
			fmt.Errorf("bundled plugin worker requires one plugin identifier, got %d arguments", len(args)),
		)
	}
	pluginID := strings.TrimSpace(args[0])
	for _, registration := range bundledMultiCallPlugins {
		if registration.PluginIdentifier == pluginID {
			return pluginruntime.ServePluginExecutable(registration.Factory())
		}
	}
	return pluginruntime.ServeBundledPluginWorkerError(fmt.Errorf("unknown bundled plugin %q", pluginID))
}
