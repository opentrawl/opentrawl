package cli

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit/pluginruntime"
	plugincontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/plugin"
	"github.com/opentrawl/opentrawl/trawlkit/render"
)

type PluginCmd struct {
	Inspect PluginInspectCmd `cmd:"" help:"Show the executable hash and requested access without installing"`
	List    PluginListCmd    `cmd:"" default:"withargs" help:"List bundled and external plugins"`
	Install PluginInstallCmd `cmd:"" help:"Stage a standalone plugin executable and pin its hash and capabilities"`
	Remove  PluginRemoveCmd  `cmd:"" help:"Remove a staged standalone plugin; keep its archive"`
}

type PluginListCmd struct{}

type PluginInspectCmd struct {
	Path string `arg:"" name:"path" help:"Path to standalone plugin executable"`
}

type PluginInstallCmd struct {
	SHA256 *pluginruntime.PluginExecutableSHA256 `name:"sha256" placeholder:"DIGEST" help:"Require the exact SHA-256 shown by plugin inspect"`

	Path             string   `arg:"" name:"path" help:"Path to standalone plugin executable"`
	AllowHost        []string `sep:"none" name:"allow-host" placeholder:"HOST:PORT" help:"Approve an outbound public HTTPS host and port"`
	AllowSelfHosted  []string `sep:"none" name:"allow-self-hosted" placeholder:"HOST:PORT=CIDR" help:"Approve an outbound self-hosted HTTPS host on explicit IP ranges"`
	AllowReadPath    []string `sep:"none" name:"allow-read-path" placeholder:"PATH" help:"Approve a read-only file or directory path"`
	AllowReadSecret  []string `sep:"none" name:"allow-read-secret" placeholder:"KEY" help:"Approve a readable Keychain secret key"`
	AllowWriteSecret []string `sep:"none" name:"allow-write-secret" placeholder:"KEY" help:"Approve a writable Keychain secret key"`
	AllowAuthOrigin  []string `sep:"none" name:"allow-auth-origin" placeholder:"ORIGIN" help:"Approve an https:// authentication origin"`
	ArchiveDir       string   `name:"archive-dir" placeholder:"DIR" help:"Override the plugin archive directory"`
}

type PluginRemoveCmd struct {
	Plugin string `arg:"" name:"plugin" help:"Staged plugin identifier to remove"`
}

func (c *PluginListCmd) Run(r *Runtime) error {
	bundled := pluginruntime.LoadBundledMultiCallPlugins(bundledMultiCallPlugins)
	external := pluginruntime.DiscoverExternalPlugins(r.stateRoot, builtInTrawlerSnapshot().reservedPluginIdentifiers(), nil)
	rows := make([]render.ExternalPluginRowPresentation, 0, len(bundled)+len(external))
	for _, plugin := range bundled {
		rows = append(rows, externalPluginRowPresentation(plugin))
	}
	for _, plugin := range external {
		if plugin.DiscoveryError == nil {
			plugin.DiscoveryError = plugin.VerifyStagedExecutable()
		}
		rows = append(rows, externalPluginRowPresentation(plugin))
	}
	return r.output.WriteExternalPluginList(render.ExternalPluginListPresentation{Plugins: rows})
}

func (c *PluginInspectCmd) Run(r *Runtime) error {
	inspected, err := pluginruntime.InspectExternalPluginExecutable(r.ctx, c.Path, nil, builtInTrawlerSnapshot().reservedPluginIdentifiers())
	if err != nil {
		return render.ExternalPluginOperationFailed(err.Error())
	}
	replacing, err := pluginruntime.StagedPluginExists(r.stateRoot, inspected.GetPluginManifest().GetRegisteredTrawlerManifest().GetRegisteredTrawler())
	if err != nil {
		return render.ExternalPluginOperationFailed(err.Error())
	}
	return r.output.WriteExternalPluginInspection(inspected, replacing)
}

func (c *PluginInstallCmd) Run(r *Runtime) error {
	selfHostedApprovals := make([]*plugincontract.SelfHostedNetworkHostApproval, 0, len(c.AllowSelfHosted))
	for _, spec := range c.AllowSelfHosted {
		parsed, err := pluginruntime.ParseSelfHostedHostApprovalSpec(spec)
		if err != nil {
			return render.ExternalPluginCommandUsageFailed(err.Error())
		}
		selfHostedApprovals = append(selfHostedApprovals, parsed)
	}
	outcome, err := pluginruntime.StageExternalPluginExecutable(
		r.ctx,
		r.stateRoot,
		pluginruntime.StageExternalPluginRequest{
			SourceExecutablePath:       c.Path,
			ExpectedSHA256:             c.SHA256,
			ApprovedReadPaths:          c.AllowReadPath,
			ApprovedNetworkHosts:       c.AllowHost,
			ApprovedSelfHostedHosts:    selfHostedApprovals,
			ApprovedReadSecretKeys:     c.AllowReadSecret,
			ApprovedWriteSecretKeys:    c.AllowWriteSecret,
			ApprovedAuthOrigins:        c.AllowAuthOrigin,
			ApprovedArchiveDirOverride: c.ArchiveDir,
		},
		builtInTrawlerSnapshot().reservedPluginIdentifiers(),
	)
	if err != nil {
		return render.ExternalPluginOperationFailed(err.Error())
	}
	return r.output.WriteExternalPluginInstalled(render.ExternalPluginInstalledPresentation{
		PluginIdentifier:               outcome.PluginIdentifier,
		DisplayName:                    outcome.DisplayName,
		StagedBinaryPath:               outcome.StagedBinaryPath,
		ExecutableSHA256:               outcome.ExecutableSHA256,
		ApprovedCapabilitiesSummary:    formatTrustRecordCapabilities(outcome.TrustRecord),
		UnapprovedDeclaredCapabilities: findUnapprovedDeclaredCapabilities(outcome.Manifest.GetDeclaredCapabilities(), outcome.TrustRecord),
	})
}

func (c *PluginRemoveCmd) Run(r *Runtime) error {
	removed, err := pluginruntime.RemoveStagedExternalPlugin(r.stateRoot, c.Plugin)
	if err != nil {
		return render.ExternalPluginOperationFailed(err.Error())
	}
	if !removed {
		return render.ExternalPluginCommandUsageFailed("No staged plugin is named " + c.Plugin + "; see trawl plugin list")
	}
	return r.output.WriteExternalPluginRemoved(c.Plugin)
}

// Source IDs also name writable archive directories and agent access scopes.
func reservedHostNames() map[string]struct{} {
	names := map[string]struct{}{
		agentAccessDirectoryName: {}, "trawl": {}, "plugins": {}, "shortrefs": {}, "logs": {},
		agentAccessAllSourcesKeyword: {}, agentAccessNoSourcesKeyword: {},
	}
	for _, name := range builtInCommandNames {
		names[name] = struct{}{}
	}
	return names
}

func (snapshot registeredTrawlerManifestSnapshot) reservedPluginIdentifiers() map[string]struct{} {
	names := reservedHostNames()
	for _, source := range snapshot.installedTrawlers {
		manifest := source.RegisteredTrawlerManifest
		names[installedTrawlerIdentityText(source)] = struct{}{}
		names[strings.ToLower(trawlerCommandToken(source))] = struct{}{}
		names[trawlerDisplayNameAlias(manifest.GetRegisteredTrawlerDisplayName())] = struct{}{}
		for _, alias := range manifest.GetRegisteredTrawlerAliases() {
			names[strings.ToLower(strings.TrimSpace(alias))] = struct{}{}
		}
	}
	return names
}

func externalPluginRowPresentation(plugin pluginruntime.DiscoveredExternalPlugin) render.ExternalPluginRowPresentation {
	status := "ok"
	errorSentence := ""
	if plugin.DiscoveryError != nil {
		status = "error"
		errorSentence = plugin.DiscoveryError.Error()
	}
	shortHash := plugin.ExecutableSHA256
	if len(shortHash) > 12 {
		shortHash = shortHash[:12]
	}
	displayName := strings.TrimSpace(plugin.Manifest.GetRegisteredTrawlerManifest().GetRegisteredTrawlerDisplayName())
	return render.ExternalPluginRowPresentation{
		PluginIdentifier:            plugin.PluginIdentifier,
		DisplayName:                 displayName,
		OriginLabel:                 plugin.DiscoveryOrigin.Label(),
		StatusLabel:                 status,
		ExecutableSHA256Short:       shortHash,
		ApprovedCapabilitiesSummary: formatDiscoveredPluginCapabilities(plugin),
		ErrorSentence:               errorSentence,
	}
}

func formatDiscoveredPluginCapabilities(plugin pluginruntime.DiscoveredExternalPlugin) string {
	var parts []string
	if plugin.DiscoveryOrigin.TrustsDeclaredCapabilities() {
		declared := plugin.Manifest.GetDeclaredCapabilities()
		for _, host := range declared.GetDeclaredNetworkHosts() {
			parts = append(parts, "host:"+host)
		}
		for _, path := range declared.GetDeclaredReadPaths() {
			parts = append(parts, "read:"+path)
		}
		for _, field := range declared.GetDeclaredConfigReadPathFields() {
			parts = append(parts, "config-read:"+field)
		}
		for _, key := range declared.GetDeclaredReadSecretKeys() {
			parts = append(parts, "secret-read:"+key)
		}
		for _, key := range declared.GetDeclaredWriteSecretKeys() {
			parts = append(parts, "secret-write:"+key)
		}
	}
	if trustSummary := formatTrustRecordCapabilities(plugin.TrustRecord); trustSummary != "" {
		parts = append(parts, trustSummary)
	}
	return strings.Join(parts, ", ")
}

func formatTrustRecordCapabilities(record *plugincontract.PluginTrustRecord) string {
	if record == nil {
		return ""
	}
	var parts []string
	for _, host := range record.GetApprovedNetworkHosts() {
		parts = append(parts, "host:"+host)
	}
	for _, selfHosted := range record.GetApprovedSelfHostedNetworkHosts() {
		parts = append(parts, fmt.Sprintf("self-hosted:%s=%s", selfHosted.GetHostAndPort(), strings.Join(selfHosted.GetAllowedIpPrefixes(), ",")))
	}
	for _, path := range record.GetApprovedReadPaths() {
		parts = append(parts, "read:"+path)
	}
	for _, key := range record.GetApprovedReadSecretKeys() {
		parts = append(parts, "secret-read:"+key)
	}
	for _, key := range record.GetApprovedWriteSecretKeys() {
		parts = append(parts, "secret-write:"+key)
	}
	for _, origin := range record.GetApprovedAuthOrigins() {
		parts = append(parts, "auth:"+origin)
	}
	if override := strings.TrimSpace(record.GetApprovedArchiveDirectoryOverride()); override != "" {
		parts = append(parts, "archive-dir:"+override)
	}
	return strings.Join(parts, ", ")
}

func findUnapprovedDeclaredCapabilities(
	declared *plugincontract.PluginDeclaredCapabilities,
	trust *plugincontract.PluginTrustRecord,
) []string {
	if declared == nil {
		return nil
	}
	approvedHosts := stringSet(trust.GetApprovedNetworkHosts())
	approvedSelfHostedHosts := make(map[string]struct{})
	for _, selfHosted := range trust.GetApprovedSelfHostedNetworkHosts() {
		approvedHosts[selfHosted.GetHostAndPort()] = struct{}{}
		approvedSelfHostedHosts[selfHosted.GetHostAndPort()] = struct{}{}
	}
	approvedReadPaths := stringSet(trust.GetApprovedReadPaths())
	approvedReadSecrets := stringSet(trust.GetApprovedReadSecretKeys())
	approvedWriteSecrets := stringSet(trust.GetApprovedWriteSecretKeys())
	approvedOrigins := stringSet(trust.GetApprovedAuthOrigins())

	var unapproved []string
	for _, host := range declared.GetDeclaredNetworkHosts() {
		if _, ok := approvedHosts[host]; !ok {
			unapproved = append(unapproved, "--allow-host "+strconv.Quote(host))
		}
	}
	for _, host := range declared.GetDeclaredSelfHostedNetworkHosts() {
		if _, ok := approvedSelfHostedHosts[host]; !ok {
			unapproved = append(unapproved, "--allow-self-hosted "+strconv.Quote(host+"=CIDR"))
		}
	}
	for _, path := range declared.GetDeclaredReadPaths() {
		if _, ok := approvedReadPaths[path]; !ok {
			unapproved = append(unapproved, "--allow-read-path "+strconv.Quote(path))
		}
	}
	for _, key := range declared.GetDeclaredReadSecretKeys() {
		if _, ok := approvedReadSecrets[key]; !ok {
			unapproved = append(unapproved, "--allow-read-secret "+strconv.Quote(key))
		}
	}
	for _, key := range declared.GetDeclaredWriteSecretKeys() {
		if _, ok := approvedWriteSecrets[key]; !ok {
			unapproved = append(unapproved, "--allow-write-secret "+strconv.Quote(key))
		}
	}
	for _, origin := range declared.GetDeclaredAuthOrigins() {
		if _, ok := approvedOrigins[origin]; !ok {
			unapproved = append(unapproved, "--allow-auth-origin "+strconv.Quote(origin))
		}
	}
	return unapproved
}

func stringSet(values []string) map[string]struct{} {
	result := make(map[string]struct{}, len(values))
	for _, value := range values {
		result[strings.TrimSpace(value)] = struct{}{}
	}
	return result
}
