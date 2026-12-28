package cli

import (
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
	{PluginIdentifier: "health", Factory: func() pluginruntime.IndexedPlugin { return health.New() }},
	{PluginIdentifier: "money", Factory: func() pluginruntime.IndexedPlugin { return money.New() }},
	{PluginIdentifier: "notes", Factory: func() pluginruntime.IndexedPlugin { return notes.New() }},
	{PluginIdentifier: "reminders", Factory: func() pluginruntime.IndexedPlugin { return reminders.New() }},
	{PluginIdentifier: "telegram", Factory: func() pluginruntime.IndexedPlugin { return telegram.New() }},
	{PluginIdentifier: "twitter", Factory: func() pluginruntime.IndexedPlugin { return twitter.New() }},
	{PluginIdentifier: "whatsapp", Factory: func() pluginruntime.IndexedPlugin { return whatsapp.New() }},
}

func buildRegisteredTrawlerManifestSnapshot() registeredTrawlerManifestSnapshot {
	return installedTrawlerSnapshot("")
}

func installedTrawlerSnapshot(stateRoot string) registeredTrawlerManifestSnapshot {
	snapshot := builtInTrawlerSnapshot()
	snapshot.addInstalledPlugins(stateRoot, snapshot.reservedPluginIdentifiers(), nil)
	return snapshot
}

func builtInTrawlerSnapshot() registeredTrawlerManifestSnapshot {
	snapshot := registeredTrawlerManifestSnapshot{
		installedTrawlers:               make([]InstalledTrawler, 0, len(trawlerFactories)),
		registeredTrawlerCatalogEntries: make([]*federation.RegisteredTrawlerCatalogEntry, 0, len(trawlerFactories)),
	}
	seenRegisteredTrawlerIdentities := reservedHostNames()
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
	for _, plugin := range pluginruntime.LoadBundledMultiCallPlugins(bundledMultiCallPlugins) {
		snapshot.appendPlugin(plugin)
	}
	return snapshot
}

func (snapshot *registeredTrawlerManifestSnapshot) addInstalledPlugins(stateRoot string, reserved map[string]struct{}, allowed func(string) bool) {
	for _, plugin := range pluginruntime.DiscoverExternalPlugins(stateRoot, reserved, allowed) {
		// Keep broken installations visible as failures. A reserved ID may
		// only appear in plugin list, never as a second route to a source.
		if _, collision := reserved[plugin.PluginIdentifier]; collision {
			continue
		}
		snapshot.appendPlugin(plugin)
	}
}

func (snapshot *registeredTrawlerManifestSnapshot) appendPlugin(plugin pluginruntime.DiscoveredExternalPlugin) {
	manifest := plugin.Manifest.GetRegisteredTrawlerManifest()
	discoveryErr := plugin.DiscoveryError
	if discoveryErr == nil && manifest == nil {
		discoveryErr = errors.New("external plugin manifest is nil")
	}
	if discoveryErr == nil {
		manifest = proto.Clone(manifest).(*federation.RegisteredTrawlerManifest)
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
		standalone:                plugin.DiscoveryOrigin == pluginruntime.PluginDiscoveryOriginStagedExternal,
	})
	if discoveryErr != nil {
		return
	}
	entry := availableTrawlerCatalogEntry(manifest)
	entry.RegisteredTrawlerIsEnabled = plugin.DiscoveryOrigin == pluginruntime.PluginDiscoveryOriginBundledMultiCall
	snapshot.registeredTrawlerCatalogEntries = append(snapshot.registeredTrawlerCatalogEntries, entry)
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
		err = trawlkit.ValidateTrawlerPresentation(manifest)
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
			return registration.ServeBundledPluginWorker()
		}
	}
	return pluginruntime.ServeBundledPluginWorkerError(fmt.Errorf("unknown bundled plugin %q", pluginID))
}
