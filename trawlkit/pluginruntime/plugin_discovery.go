package pluginruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/pluginproxy"
	"github.com/opentrawl/opentrawl/trawlkit/pluginsandbox"
	"github.com/opentrawl/opentrawl/trawlkit/proto/trawl/federation"
	plugincontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/plugin"
	"github.com/opentrawl/opentrawl/trawlkit/secrets"
	"google.golang.org/protobuf/proto"
)

const (
	stagedPluginBinaryFilename   = "staged.bin"
	pluginTrustRecordFilename    = "trust.pb"
	pluginManifestCacheDirectory = ".manifest-cache"
)

// PluginDiscoveryOrigin identifies how a sandboxed plugin was loaded and which
// capability approval policy applies to it.
type PluginDiscoveryOrigin int

const (
	// PluginDiscoveryOriginStagedExternal represents a standalone external plugin
	// installed under <stateRoot>/plugins/<id>/staged.bin with a SHA-256-pinned
	// trust.pb record.
	PluginDiscoveryOriginStagedExternal PluginDiscoveryOrigin = iota
	// PluginDiscoveryOriginBundledMultiCall represents a first-party plugin
	// compiled into the host trawl binary and executed inside Seatbelt via
	// HiddenBundledPluginWorkerSubcommand.
	PluginDiscoveryOriginBundledMultiCall
)

// Label returns the short human-readable origin label shown by `trawl plugin list`.
func (origin PluginDiscoveryOrigin) Label() string {
	switch origin {
	case PluginDiscoveryOriginBundledMultiCall:
		return "bundled"
	default:
		return "staged"
	}
}

// TrustsDeclaredCapabilities reports whether the host grants capabilities
// declared by the plugin manifest without requiring a separate staged trust.pb
// approval record.
func (origin PluginDiscoveryOrigin) TrustsDeclaredCapabilities() bool {
	return origin == PluginDiscoveryOriginBundledMultiCall
}

// BundledMultiCallPluginRegistration registers one first-party plugin compiled
// into the host trawl executable and run out-of-process inside Seatbelt.
type BundledMultiCallPluginRegistration struct {
	PluginIdentifier string
	Factory          func() IndexedPlugin
}

// DiscoveredExternalPlugin holds one loaded sandboxed plugin (either a bundled
// multi-call first-party plugin or a standalone external executable) together
// with its verified manifest, trust policy, and ready-to-use adapter.
type DiscoveredExternalPlugin struct {
	PluginIdentifier string
	ExecutablePath   string
	ExecutableArgs   []string
	ExecutableSHA256 string
	DiscoveryOrigin  PluginDiscoveryOrigin
	Manifest         *plugincontract.PluginManifestResponse
	TrustRecord      *plugincontract.PluginTrustRecord
	Trawler          trawlkit.Trawler
	DiscoveryError   error
}

// LoadBundledMultiCallPlugins builds in-process manifests and sandboxed
// multi-call worker adapters for first-party plugins compiled into the host
// trawl binary. Each plugin still runs out-of-process inside the exact same
// Seatbelt sandbox, capability policy, Keychain secret broker, and loopback
// HTTP allowlist proxy as standalone external plugins.
func LoadBundledMultiCallPlugins(registrations []BundledMultiCallPluginRegistration) []DiscoveredExternalPlugin {
	exePath, exeErr := os.Executable()
	canonicalExePath := ""
	if exeErr == nil {
		canonicalExePath = canonicalizeExecutablePath(exePath)
	}

	discovered := make([]DiscoveredExternalPlugin, 0, len(registrations))
	for _, registration := range registrations {
		discovered = append(discovered, loadBundledMultiCallPlugin(canonicalExePath, exeErr, registration))
	}
	return discovered
}

func loadBundledMultiCallPlugin(
	canonicalExePath string,
	exeErr error,
	registration BundledMultiCallPluginRegistration,
) DiscoveredExternalPlugin {
	expectedID := strings.TrimSpace(registration.PluginIdentifier)
	if exeErr != nil || canonicalExePath == "" {
		return DiscoveredExternalPlugin{
			PluginIdentifier: expectedID,
			DiscoveryOrigin:  PluginDiscoveryOriginBundledMultiCall,
			DiscoveryError:   fmt.Errorf("resolve host trawl executable for bundled plugin %q: %w", expectedID, exeErr),
		}
	}
	if registration.Factory == nil {
		return DiscoveredExternalPlugin{
			PluginIdentifier: expectedID,
			ExecutablePath:   canonicalExePath,
			DiscoveryOrigin:  PluginDiscoveryOriginBundledMultiCall,
			DiscoveryError:   fmt.Errorf("bundled plugin %q factory is nil", expectedID),
		}
	}
	manifestResp, err := trawlkit.BuildTrawlerPluginManifest(registration.Factory())
	if err != nil {
		return DiscoveredExternalPlugin{
			PluginIdentifier: expectedID,
			ExecutablePath:   canonicalExePath,
			DiscoveryOrigin:  PluginDiscoveryOriginBundledMultiCall,
			DiscoveryError:   err,
		}
	}
	pluginID := trawlkit.RegisteredTrawlerIdentityText(manifestResp.GetRegisteredTrawlerManifest().GetRegisteredTrawler())
	if err := trawlkit.ValidateTrawlerPresentation(manifestResp.GetRegisteredTrawlerManifest()); err != nil {
		return DiscoveredExternalPlugin{
			PluginIdentifier: pluginID,
			ExecutablePath:   canonicalExePath,
			DiscoveryOrigin:  PluginDiscoveryOriginBundledMultiCall,
			Manifest:         manifestResp,
			DiscoveryError:   err,
		}
	}
	if err := secrets.ValidatePluginIdentifier(pluginID); err != nil {
		return DiscoveredExternalPlugin{
			PluginIdentifier: pluginID,
			ExecutablePath:   canonicalExePath,
			DiscoveryOrigin:  PluginDiscoveryOriginBundledMultiCall,
			Manifest:         manifestResp,
			DiscoveryError:   fmt.Errorf("invalid bundled plugin identity: %w", err),
		}
	}
	if expectedID != "" && expectedID != pluginID {
		return DiscoveredExternalPlugin{
			PluginIdentifier: pluginID,
			ExecutablePath:   canonicalExePath,
			DiscoveryOrigin:  PluginDiscoveryOriginBundledMultiCall,
			Manifest:         manifestResp,
			DiscoveryError:   fmt.Errorf("bundled plugin registration %q does not match manifest identity %q", expectedID, pluginID),
		}
	}
	workerArgs := []string{trawlkit.HiddenBundledPluginWorkerSubcommand, pluginID}
	adapter := NewExternalPluginTrawler(ExternalPluginTrawlerConfig{
		PluginIdentifier: pluginID,
		ExecutablePath:   canonicalExePath,
		ExecutableArgs:   workerArgs,
		DiscoveryOrigin:  PluginDiscoveryOriginBundledMultiCall,
		Manifest:         manifestResp,
	})
	return DiscoveredExternalPlugin{
		PluginIdentifier: pluginID,
		ExecutablePath:   canonicalExePath,
		ExecutableArgs:   workerArgs,
		DiscoveryOrigin:  PluginDiscoveryOriginBundledMultiCall,
		Manifest:         manifestResp,
		Trawler:          adapter,
	}
}

// DiscoverExternalPlugins reads only the installed declarations and grants.
// Verify the executable when listing it or before running it. An index search
// never needs to open the binary, run a probe or write a manifest.
func DiscoverExternalPlugins(stateRoot string, reservedNames map[string]struct{}, allowed func(string) bool) []DiscoveredExternalPlugin {
	root, err := trawlkit.ResolveStateRoot(stateRoot)
	if err != nil {
		return nil
	}
	var discovered []DiscoveredExternalPlugin
	for _, candidate := range collectExternalPluginCandidates(root, allowed) {
		discovered = append(discovered, loadExternalPluginCandidate(root, candidate, reservedNames))
	}
	return discovered
}

type externalPluginCandidate struct {
	expectedPluginID string
	executablePath   string
	trustRecordPath  string
}

func collectExternalPluginCandidates(stateRoot string, allowed func(string) bool) []externalPluginCandidate {
	pluginsDir := filepath.Join(stateRoot, "plugins")
	entries, err := os.ReadDir(pluginsDir)
	if err != nil {
		return nil
	}
	var candidates []externalPluginCandidate
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") || (allowed != nil && !allowed(entry.Name())) {
			continue
		}
		pluginDir := filepath.Join(pluginsDir, entry.Name())
		stagedPath := filepath.Join(pluginDir, stagedPluginBinaryFilename)
		if !isExecutableRegularFile(stagedPath) {
			continue
		}
		candidates = append(candidates, externalPluginCandidate{
			expectedPluginID: entry.Name(),
			executablePath:   canonicalizeExecutablePath(stagedPath),
			trustRecordPath:  filepath.Join(pluginDir, pluginTrustRecordFilename),
		})
	}
	return candidates
}

func isExecutableRegularFile(path string) bool {
	stat, err := os.Stat(path)
	if err != nil || !stat.Mode().IsRegular() {
		return false
	}
	return stat.Mode().Perm()&0o111 != 0
}

func canonicalizeExecutablePath(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return ""
	}
	if resolved, resolveErr := filepath.EvalSymlinks(abs); resolveErr == nil {
		return resolved
	}
	return abs
}

func loadExternalPluginCandidate(root string, candidate externalPluginCandidate, reservedNames map[string]struct{}) DiscoveredExternalPlugin {
	entry := DiscoveredExternalPlugin{
		PluginIdentifier: candidate.expectedPluginID,
		ExecutablePath:   candidate.executablePath,
		DiscoveryOrigin:  PluginDiscoveryOriginStagedExternal,
	}
	trust, err := readPluginTrustRecord(candidate.trustRecordPath, candidate.expectedPluginID)
	if err != nil {
		entry.DiscoveryError = err
		return entry
	}
	entry.ExecutableSHA256 = trust.GetApprovedBinarySha256Hex()
	manifest, err := readInstalledPluginManifest(root, entry.ExecutableSHA256)
	if err != nil {
		entry.DiscoveryError = err
		return entry
	}
	if err := validateStandalonePluginManifest(manifest, candidate, reservedNames); err != nil {
		entry.DiscoveryError = err
		return entry
	}
	entry.Manifest = manifest
	entry.TrustRecord = trust
	entry.Trawler = NewExternalPluginTrawler(ExternalPluginTrawlerConfig{
		PluginIdentifier: entry.PluginIdentifier,
		ExecutablePath:   entry.ExecutablePath,
		DiscoveryOrigin:  entry.DiscoveryOrigin,
		Manifest:         manifest,
		TrustRecord:      trust,
	})
	return entry
}

func validateStandalonePluginManifest(manifest *plugincontract.PluginManifestResponse, candidate externalPluginCandidate, reservedNames map[string]struct{}) error {
	declaration := manifest.GetRegisteredTrawlerManifest()
	id := declaration.GetRegisteredTrawler().GetRegisteredTrawlerIdentity()
	if err := validateDiscoveredPluginIdentity(id, candidate, reservedNames); err != nil {
		return err
	}
	if declaration.GetRegisteredTrawlerCommandName() != id || len(declaration.GetRegisteredTrawlerAliases()) != 0 {
		return fmt.Errorf("standalone plugin %q must use its identifier as its only command name", id)
	}
	if !manifest.GetDeclaredCapabilities().GetSupportsArchiveIndexChangeExport() {
		return fmt.Errorf("plugin %q must export its archive index", id)
	}
	for _, required := range trawlkit.IndexedArchiveCommands() {
		if !slices.ContainsFunc(declaration.GetRegisteredTrawlerCommandDeclarations(), func(command *federation.RegisteredTrawlerCommandDeclaration) bool {
			return command.GetSharedTrawlerOperation() == required.SharedTrawlerOperation
		}) {
			return fmt.Errorf("plugin %q must declare %s", id, trawlkit.SharedTrawlerOperationCommandName(required.SharedTrawlerOperation))
		}
	}
	privacy := declaration.GetRegisteredTrawlerPrivacyBoundary()
	if strings.TrimSpace(privacy.GetArchiveContentReadByTrawler()) == "" || strings.TrimSpace(privacy.GetArchiveContentThatLeavesMachine()) == "" || strings.TrimSpace(privacy.GetNetworkRequestsMadeByTrawler()) == "" {
		return fmt.Errorf("plugin %q must explain what it reads, what leaves the machine and which network requests it makes", id)
	}
	for _, key := range manifest.GetDeclaredCapabilities().GetRequiredUpdateSecretKeys() {
		if !slices.Contains(manifest.GetDeclaredCapabilities().GetDeclaredReadSecretKeys(), key) {
			return fmt.Errorf("plugin %q must declare read access for required credentials", id)
		}
	}
	return trawlkit.ValidateTrawlerPresentation(declaration)
}

func validateDiscoveredPluginIdentity(
	pluginID string,
	candidate externalPluginCandidate,
	reservedBuiltInIDs map[string]struct{},
) error {
	if err := secrets.ValidatePluginIdentifier(pluginID); err != nil {
		return fmt.Errorf("invalid plugin identity: %w", err)
	}
	if candidate.expectedPluginID != pluginID {
		return fmt.Errorf("staged plugin directory %q does not match manifest identity %q", candidate.expectedPluginID, pluginID)
	}
	if _, collides := reservedBuiltInIDs[pluginID]; collides {
		return fmt.Errorf("external plugin identity %q collides with a built-in trawler or reserved host name", pluginID)
	}
	return nil
}

// VerifyStagedExecutable checks the same approval that supplied this request's grants.
func (plugin DiscoveredExternalPlugin) VerifyStagedExecutable() error {
	return verifyStagedExecutable(plugin.ExecutablePath, plugin.TrustRecord)
}

func verifyStagedExecutable(path string, approved *plugincontract.PluginTrustRecord) error {
	if approved == nil {
		return fmt.Errorf("missing plugin approval")
	}
	digest, err := computeFileSHA256Hex(path)
	if err != nil {
		return err
	}
	current, err := loadAndVerifyPluginTrustRecord(filepath.Join(filepath.Dir(path), pluginTrustRecordFilename), approved.GetPluginIdentifier(), digest)
	if err != nil {
		return err
	}
	if !proto.Equal(current, approved) {
		return fmt.Errorf("plugin approval changed during the request")
	}
	return nil
}

func loadAndVerifyPluginTrustRecord(trustPath string, expectedPluginID string, actualSHA256Hex string) (*plugincontract.PluginTrustRecord, error) {
	record, err := readPluginTrustRecord(trustPath, expectedPluginID)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(strings.TrimSpace(record.GetApprovedBinarySha256Hex()), actualSHA256Hex) {
		return nil, fmt.Errorf("plugin %q binary hash does not match approved trust record", expectedPluginID)
	}
	return record, nil
}

func readPluginTrustRecord(trustPath, expectedPluginID string) (*plugincontract.PluginTrustRecord, error) {
	encoded, err := os.ReadFile(trustPath)
	if err != nil {
		return nil, fmt.Errorf("read plugin trust record %q: %w", trustPath, err)
	}
	record := &plugincontract.PluginTrustRecord{}
	if err := proto.Unmarshal(encoded, record); err != nil {
		return nil, fmt.Errorf("decode plugin trust record %q: %w", trustPath, err)
	}
	if strings.TrimSpace(record.GetPluginIdentifier()) != expectedPluginID {
		return nil, fmt.Errorf("plugin trust record identity %q does not match %q", record.GetPluginIdentifier(), expectedPluginID)
	}
	var digest PluginExecutableSHA256
	if err := digest.UnmarshalText([]byte(record.GetApprovedBinarySha256Hex())); err != nil {
		return nil, err
	}
	return record, nil
}

func readInstalledPluginManifest(root, digest string) (*plugincontract.PluginManifestResponse, error) {
	path := filepath.Join(root, "plugins", pluginManifestCacheDirectory, digest+".pb")
	encoded, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read installed plugin manifest: %w", err)
	}
	cached := &plugincontract.CachedPluginManifestRecord{}
	if err := proto.Unmarshal(encoded, cached); err != nil {
		return nil, fmt.Errorf("decode installed plugin manifest: %w", err)
	}
	if cached.GetExecutableSha256Hex() != digest || cached.GetPluginManifest().GetRegisteredTrawlerManifest() == nil {
		return nil, fmt.Errorf("installed plugin manifest does not match approval")
	}
	return cached.GetPluginManifest(), nil
}

func probePluginManifest(ctx context.Context, executablePath string) (*plugincontract.PluginManifestResponse, error) {
	outcome, err := invokeSandboxedPlugin(ctx, pluginInvocationExecutionOptions{
		ExecutablePath: executablePath,
		SandboxPolicy: pluginsandbox.PluginSandboxPolicy{
			ExecutablePath: executablePath,
		},
		Request: &plugincontract.PluginInvocationRequest{
			Operation: &plugincontract.PluginInvocationRequest_Manifest{
				Manifest: &plugincontract.PluginManifestOperationRequest{},
			},
		},
		HardDeadline: pluginManifestProbeTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("probe plugin manifest %q: %w", filepath.Base(executablePath), err)
	}
	manifestResp := outcome.Result.GetManifest()
	if manifestResp == nil || manifestResp.GetRegisteredTrawlerManifest() == nil {
		return nil, fmt.Errorf("plugin %q returned empty manifest response", filepath.Base(executablePath))
	}

	return manifestResp, nil
}

func saveInstalledPluginManifest(stateRoot string, record *plugincontract.CachedPluginManifestRecord) error {
	path := filepath.Join(stateRoot, "plugins", pluginManifestCacheDirectory, record.GetExecutableSha256Hex()+".pb")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	encoded, err := proto.Marshal(record)
	if err != nil {
		return err
	}
	return writeBytesAtomically(path, encoded, 0o600)
}

func computeFileSHA256Hex(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	hasher := sha256.New()
	if _, err := io.Copy(hasher, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

// parseTrustSelfHostedApprovals converts protobuf self-hosted host approvals
// into validated proxy exemptions.
func parseTrustSelfHostedApprovals(approvals []*plugincontract.SelfHostedNetworkHostApproval) ([]pluginproxy.SelfHostedNetworkHostExemption, error) {
	exemptions := make([]pluginproxy.SelfHostedNetworkHostExemption, 0, len(approvals))
	for _, approval := range approvals {
		if approval == nil {
			continue
		}
		prefixes, err := pluginproxy.ParseIPPrefixes(approval.GetAllowedIpPrefixes())
		if err != nil {
			return nil, fmt.Errorf("self-hosted approval for %q: %w", approval.GetHostAndPort(), err)
		}
		exemptions = append(exemptions, pluginproxy.SelfHostedNetworkHostExemption{
			HostAndPort:       approval.GetHostAndPort(),
			AllowedIPPrefixes: prefixes,
		})
	}
	return exemptions, nil
}

// extractBundledConfigReadPaths reads host-owned read-only config.toml for a
// bundled first-party plugin and returns existing file and directory paths
// referenced by the plugin's declared_config_read_path_fields (e.g.
// "enable_banking.private_key_file", "source").
func extractBundledConfigReadPaths(configPath string, fieldPaths []string) (files []string, dirs []string) {
	if strings.TrimSpace(configPath) == "" || len(fieldPaths) == 0 {
		return nil, nil
	}
	encoded, err := os.ReadFile(configPath)
	if err != nil {
		return nil, nil
	}
	wanted := make(map[string]struct{}, len(fieldPaths))
	for _, field := range fieldPaths {
		if trimmed := strings.TrimSpace(field); trimmed != "" {
			wanted[trimmed] = struct{}{}
		}
	}
	return resolveExistingBundledReadPaths(scanTOMLStringValuesForDottedFields(string(encoded), wanted))
}

func resolveExistingBundledReadPaths(rawPaths []string) (files []string, dirs []string) {
	seen := make(map[string]struct{})
	for _, rawPath := range rawPaths {
		expanded := expandBundledHomeRelativePath(rawPath)
		if expanded == "" || !filepath.IsAbs(expanded) {
			continue
		}
		stat, statErr := os.Stat(expanded)
		if statErr != nil {
			continue
		}
		if _, dup := seen[expanded]; dup {
			continue
		}
		seen[expanded] = struct{}{}
		if stat.IsDir() {
			dirs = append(dirs, expanded)
		} else if stat.Mode().IsRegular() {
			files = append(files, expanded)
		}
	}
	return files, dirs
}

func expandBundledHomeRelativePath(rawPath string) string {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return ""
	}
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") {
		home, err := os.UserHomeDir()
		if err != nil || strings.TrimSpace(home) == "" {
			return ""
		}
		if trimmed == "~" {
			return filepath.Clean(home)
		}
		return filepath.Join(home, strings.TrimPrefix(trimmed, "~/"))
	}
	return filepath.Clean(trimmed)
}

func scanTOMLStringValuesForDottedFields(content string, wantedFields map[string]struct{}) []string {
	var values []string
	currentSection := ""
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[[") && strings.HasSuffix(line, "]]") {
			currentSection = strings.TrimSpace(line[2 : len(line)-2])
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			currentSection = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		keyPart, valuePart, hasEq := strings.Cut(line, "=")
		if !hasEq {
			continue
		}
		key := strings.TrimSpace(keyPart)
		fullKey := key
		if currentSection != "" {
			fullKey = currentSection + "." + key
		}
		if _, match := wantedFields[fullKey]; !match {
			continue
		}
		if parsed, ok := unquoteTOMLStringLiteral(strings.TrimSpace(valuePart)); ok {
			values = append(values, parsed)
		}
	}
	return values
}

func unquoteTOMLStringLiteral(raw string) (string, bool) {
	if len(raw) < 2 {
		return "", false
	}
	if raw[0] == '\'' {
		end := strings.IndexByte(raw[1:], '\'')
		if end < 0 {
			return "", false
		}
		return raw[1 : 1+end], true
	}
	if raw[0] != '"' {
		return "", false
	}
	var b strings.Builder
	escaped := false
	for i := 1; i < len(raw); i++ {
		ch := raw[i]
		if escaped {
			b.WriteByte(ch)
			escaped = false
			continue
		}
		if ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' {
			return b.String(), true
		}
		b.WriteByte(ch)
	}
	return "", false
}
