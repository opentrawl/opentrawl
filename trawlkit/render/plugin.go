package render

import (
	"strconv"
	"strings"

	plugincontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/plugin"
)

// ExternalPluginRowPresentation carries one discovered standalone plugin for
// `trawl plugin list`.
type ExternalPluginRowPresentation struct {
	PluginIdentifier            string
	DisplayName                 string
	OriginLabel                 string
	StatusLabel                 string
	ExecutableSHA256Short       string
	ApprovedCapabilitiesSummary string
	ErrorSentence               string
}

// ExternalPluginListPresentation carries the full list of discovered standalone
// plugins rendered by `trawl plugin list`.
type ExternalPluginListPresentation struct {
	Plugins []ExternalPluginRowPresentation
}

// ExternalPluginInstalledPresentation carries the result of staging a standalone
// plugin executable via `trawl plugin install`.
type ExternalPluginInstalledPresentation struct {
	PluginIdentifier               string
	DisplayName                    string
	StagedBinaryPath               string
	ExecutableSHA256               string
	ApprovedCapabilitiesSummary    string
	UnapprovedDeclaredCapabilities []string
}

// ExternalPluginCommandUsageFailed formats a command-line usage error for
// `trawl plugin` subcommands.
func ExternalPluginCommandUsageFailed(reason string) CommandFailure {
	return commandIsWrong(completeFailureSentence(reason))
}

// ExternalPluginOperationFailed formats an operational failure for `trawl plugin`.
func ExternalPluginOperationFailed(reason string) CommandFailure {
	return archiveOrOperationFailed(completeFailureSentence(reason))
}

// WriteExternalPluginList renders discovered standalone plugins as compact rows.
func (output TrawlCommandOutput) WriteExternalPluginList(list ExternalPluginListPresentation) error {
	writer := output.standardOutput
	if len(list.Plugins) == 0 {
		return writeLine(writer, "No external plugins are installed.")
	}
	rows := make([][]string, 0, len(list.Plugins))
	for _, plugin := range list.Plugins {
		name := strings.TrimSpace(plugin.PluginIdentifier)
		if displayName := strings.TrimSpace(plugin.DisplayName); displayName != "" && !strings.EqualFold(displayName, name) {
			name = name + " (" + displayName + ")"
		}
		detail := strings.TrimSpace(plugin.ApprovedCapabilitiesSummary)
		if errText := strings.TrimSpace(plugin.ErrorSentence); errText != "" {
			detail = errText
		}
		if detail == "" {
			detail = "archive only"
		}
		rows = append(rows, []string{
			name,
			strings.TrimSpace(plugin.OriginLabel),
			strings.TrimSpace(plugin.StatusLabel),
			strings.TrimSpace(plugin.ExecutableSHA256Short),
			detail,
		})
	}
	return writeTable(writer, []TableColumn{
		{Header: "plugin", MinimumWidth: 10, NeverTruncateCellValues: true},
		{Header: "origin", MinimumWidth: 7, NeverTruncateCellValues: true},
		{Header: "status", MinimumWidth: 6, NeverTruncateCellValues: true},
		{Header: "sha256", MinimumWidth: 12, NeverTruncateCellValues: true},
		{Header: "capabilities", Wrap: true},
	}, rows, 4)
}

type ExternalPluginSourceAccess struct {
	ArchiveDirectory           string
	ReplacesInstalledPlugin    bool
	ExistingSourceDirectories  []string
	Indexed                    bool
	SourceAgents               []string
	AllSourceAgents            []string
	RequiresReuseApproval      bool
	ExistingCredentials        []string
	CredentialStoreUnavailable bool
}

// WriteExternalPluginInspection shows declarations, never an executable command.
func (output TrawlCommandOutput) WriteExternalPluginInspection(inspected *plugincontract.CachedPluginManifestRecord, source ExternalPluginSourceAccess) error {
	manifest := inspected.GetPluginManifest().GetRegisteredTrawlerManifest()
	access := inspected.GetPluginManifest().GetDeclaredCapabilities()
	rows := [][]string{
		{"plugin", manifest.GetRegisteredTrawler().GetRegisteredTrawlerIdentity()},
		{"display name", strconv.Quote(manifest.GetRegisteredTrawlerDisplayName())},
		{"replaces installed plugin", strconv.FormatBool(source.ReplacesInstalledPlugin)},
		{"writable archive", strconv.Quote(source.ArchiveDirectory)},
		{"local agent access", "Unrestricted local MCP sessions can read this source as soon as it is installed."},
		{"existing search index", strconv.FormatBool(source.Indexed)},
		{"sha256", inspected.GetExecutableSha256Hex()},
		{"exports index", strconv.FormatBool(access.GetSupportsArchiveIndexChangeExport())},
	}
	add := func(label string, requests []string) {
		for _, request := range requests {
			rows = append(rows, []string{label, strconv.Quote(request)})
		}
	}
	add("existing source directory", source.ExistingSourceDirectories)
	add("retained credential", source.ExistingCredentials)
	if source.CredentialStoreUnavailable {
		rows = append(rows, []string{"stored credentials", "cannot check with this build. Inspect with the signed app"})
	}
	add("agent with source grant", source.SourceAgents)
	add("agent with all sources", source.AllSourceAgents)
	if source.RequiresReuseApproval {
		rows = append(rows, []string{"approval required", "--reuse-source " + manifest.GetRegisteredTrawler().GetRegisteredTrawlerIdentity()})
	}
	add("changes archive", access.GetMutatingBespokeCommandNames())
	rows = append(rows, []string{"one-time read", "file passed with --file on update or archive changes"})
	beforeGrants := len(rows)
	add("read path", access.GetDeclaredReadPaths())
	add("host", access.GetDeclaredNetworkHosts())
	add("self-hosted", access.GetDeclaredSelfHostedNetworkHosts())
	add("read secret", access.GetDeclaredReadSecretKeys())
	add("write secret", access.GetDeclaredWriteSecretKeys())
	if len(access.GetDeclaredReadSecretKeys())+len(access.GetDeclaredWriteSecretKeys()) > 0 {
		rows = append(rows, []string{"secret scope", "includes existing values for this source in this state root"})
	}
	add("auth origin", access.GetDeclaredAuthOrigins())
	if len(rows) == beforeGrants {
		rows = append(rows, []string{"static requests", "none"})
	}
	return writeTable(output.standardOutput, []TableColumn{
		{Header: "field", NeverTruncateCellValues: true},
		{Header: "value", NeverTruncateCellValues: true},
	}, rows, 1)
}

// WriteExternalPluginInstalled renders the outcome of staging a plugin executable.
func (output TrawlCommandOutput) WriteExternalPluginInstalled(installed ExternalPluginInstalledPresentation) error {
	writer := output.standardOutput
	width := OutputWidth(writer)
	label := strings.TrimSpace(installed.PluginIdentifier)
	if displayName := strings.TrimSpace(installed.DisplayName); displayName != "" && !strings.EqualFold(displayName, label) {
		label = displayName + " (" + label + ")"
	}
	if err := writeLines(writer, Wrap("Installed plugin "+label+".", width)); err != nil {
		return err
	}
	rows := [][]string{
		{"binary", strings.TrimSpace(installed.StagedBinaryPath)},
		{"sha256", strings.TrimSpace(installed.ExecutableSHA256)},
		{"approved", fallbackText(installed.ApprovedCapabilitiesSummary, "archive only")},
	}
	if err := writeTable(writer, []TableColumn{
		{Header: "field", MinimumWidth: 8, NeverTruncateCellValues: true},
		{Header: "value", Wrap: true},
	}, rows, 1); err != nil {
		return err
	}
	if len(installed.UnapprovedDeclaredCapabilities) > 0 {
		notice := "Unapproved requests: " + strings.Join(installed.UnapprovedDeclaredCapabilities, ", ") + "."
		if err := writeLine(writer, ""); err != nil {
			return err
		}
		if err := writeLines(writer, Wrap(notice, width)); err != nil {
			return err
		}
	}
	return writeNextCommands(writer, []NextCommand{{
		nextCommandLabel:                     "Check status",
		trawlCommandArgumentsAfterInvocation: []string{"status", strings.TrimSpace(installed.PluginIdentifier)},
	}})
}

// WriteExternalPluginRemoved confirms that a staged plugin is gone.
func (output TrawlCommandOutput) WriteExternalPluginRemoved(pluginIdentifier string) error {
	writer := output.standardOutput
	id := strings.TrimSpace(pluginIdentifier)
	return writeLine(writer, "Removed staged plugin "+id+". Its archive, stored credentials and agent access were left unchanged.")
}

func fallbackText(value string, fallback string) string {
	if trimmed := strings.TrimSpace(value); trimmed != "" {
		return trimmed
	}
	return fallback
}
