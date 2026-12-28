package pluginruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/pluginproxy"
	plugincontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/plugin"
	"github.com/opentrawl/opentrawl/trawlkit/secrets"
	"google.golang.org/protobuf/proto"
)

type PluginExecutableSHA256 [sha256.Size]byte

func (digest *PluginExecutableSHA256) UnmarshalText(text []byte) error {
	if len(text) != hex.EncodedLen(len(digest)) {
		return errors.New("SHA-256 must contain exactly 64 hexadecimal digits")
	}
	if _, err := hex.Decode(digest[:], text); err != nil {
		return errors.New("SHA-256 must contain only hexadecimal digits")
	}
	return nil
}

// StageExternalPluginRequest defines the user-approved binary and capabilities
// to stage under <stateRoot>/plugins/<plugin_id>/.
type StageExternalPluginRequest struct {
	SourceExecutablePath       string
	ExpectedSHA256             PluginExecutableSHA256
	CheckSourceAccess          func(*trawlkit.RegisteredTrawlerIdentity) error
	ApprovedReadPaths          []string
	ApprovedNetworkHosts       []string
	ApprovedSelfHostedHosts    []*plugincontract.SelfHostedNetworkHostApproval
	ApprovedReadSecretKeys     []string
	ApprovedWriteSecretKeys    []string
	ApprovedAuthOrigins        []string
	ApprovedArchiveDirOverride string
}

// StagedExternalPluginOutcome describes one successfully staged external plugin
// and its verified manifest and trust record.
type StagedExternalPluginOutcome struct {
	PluginIdentifier string
	DisplayName      string
	StagedBinaryPath string
	TrustRecordPath  string
	ExecutableSHA256 string
	Manifest         *plugincontract.PluginManifestResponse
	TrustRecord      *plugincontract.PluginTrustRecord
}

// InspectExternalPluginExecutable probes a sandboxed binary without installing
// it or granting access to the user's sources.
func InspectExternalPluginExecutable(
	ctx context.Context,
	executablePath string,
	expectedSHA256 *PluginExecutableSHA256,
	reservedBuiltInIDs map[string]struct{},
) (*plugincontract.CachedPluginManifestRecord, error) {
	sourcePath := canonicalizeExecutablePath(executablePath)
	if sourcePath == "" || !isExecutableRegularFile(sourcePath) {
		return nil, fmt.Errorf("plugin executable %q does not exist or is not executable", executablePath)
	}
	digestHex, err := computeFileSHA256Hex(sourcePath)
	if err != nil {
		return nil, fmt.Errorf("hash plugin executable: %w", err)
	}
	if expectedSHA256 != nil && hex.EncodeToString(expectedSHA256[:]) != digestHex {
		return nil, errors.New("plugin executable does not match the reviewed SHA-256")
	}
	manifestResp, err := probePluginManifest(ctx, sourcePath)
	if err != nil {
		return nil, err
	}
	pluginID := trawlkit.RegisteredTrawlerIdentityText(manifestResp.GetRegisteredTrawlerManifest().GetRegisteredTrawler())
	if err := validateStandalonePluginManifest(manifestResp, externalPluginCandidate{expectedPluginID: pluginID}, reservedBuiltInIDs); err != nil {
		return nil, err
	}

	return &plugincontract.CachedPluginManifestRecord{ExecutableSha256Hex: digestHex, PluginManifest: manifestResp}, nil
}

// StageExternalPluginExecutable installs the inspected binary and its grants.
func StageExternalPluginExecutable(
	ctx context.Context,
	stateRoot string,
	req StageExternalPluginRequest,
	reservedBuiltInIDs map[string]struct{},
) (StagedExternalPluginOutcome, error) {
	resolvedStateRoot, err := trawlkit.ResolveStateRoot(stateRoot)
	if err != nil {
		return StagedExternalPluginOutcome{}, err
	}
	inspected, err := InspectExternalPluginExecutable(ctx, req.SourceExecutablePath, &req.ExpectedSHA256, reservedBuiltInIDs)
	if err != nil {
		return StagedExternalPluginOutcome{}, err
	}
	manifestResp := inspected.GetPluginManifest()
	pluginID := trawlkit.RegisteredTrawlerIdentityText(manifestResp.GetRegisteredTrawlerManifest().GetRegisteredTrawler())
	digestHex := inspected.GetExecutableSha256Hex()
	trustRecord, err := buildValidatedPluginTrustRecord(pluginID, digestHex, req)
	if err != nil {
		return StagedExternalPluginOutcome{}, err
	}

	if req.CheckSourceAccess == nil {
		return StagedExternalPluginOutcome{}, errors.New("plugin installation requires a source access check")
	}
	if err := req.CheckSourceAccess(manifestResp.GetRegisteredTrawlerManifest().GetRegisteredTrawler()); err != nil {
		return StagedExternalPluginOutcome{}, err
	}

	pluginDir := filepath.Join(resolvedStateRoot, "plugins", pluginID)
	if err := os.MkdirAll(pluginDir, 0o700); err != nil {
		return StagedExternalPluginOutcome{}, fmt.Errorf("create plugin directory: %w", err)
	}
	if err := saveInstalledPluginManifest(resolvedStateRoot, inspected); err != nil {
		return StagedExternalPluginOutcome{}, fmt.Errorf("save installed plugin manifest: %w", err)
	}
	stagedPath := filepath.Join(pluginDir, stagedPluginBinaryFilename)
	if err := stageInspectedPluginBinary(req.SourceExecutablePath, stagedPath, digestHex); err != nil {
		return StagedExternalPluginOutcome{}, fmt.Errorf("stage plugin executable: %w", err)
	}
	trustBytes, err := proto.Marshal(trustRecord)
	if err != nil {
		return StagedExternalPluginOutcome{}, fmt.Errorf("encode plugin trust record: %w", err)
	}
	trustPath := filepath.Join(pluginDir, pluginTrustRecordFilename)
	if err := writeBytesAtomically(trustPath, trustBytes, 0o600); err != nil {
		return StagedExternalPluginOutcome{}, fmt.Errorf("write plugin trust record: %w", err)
	}

	return StagedExternalPluginOutcome{
		PluginIdentifier: pluginID,
		DisplayName:      manifestResp.GetRegisteredTrawlerManifest().GetRegisteredTrawlerDisplayName(),
		StagedBinaryPath: stagedPath,
		TrustRecordPath:  trustPath,
		ExecutableSHA256: digestHex,
		Manifest:         manifestResp,
		TrustRecord:      trustRecord,
	}, nil
}

// StagedPluginExists identifies an install that would replace an existing source.
func StagedPluginExists(stateRoot string, source *trawlkit.RegisteredTrawlerIdentity) (bool, error) {
	id := trawlkit.RegisteredTrawlerIdentityText(source)
	if err := secrets.ValidatePluginIdentifier(id); err != nil {
		return false, err
	}
	resolved, err := trawlkit.ResolveStateRoot(stateRoot)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(filepath.Join(resolved, "plugins", id, stagedPluginBinaryFilename))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// RemoveStagedExternalPlugin removes a staged user plugin executable and trust
// record without deleting the plugin's archive directory.
func RemoveStagedExternalPlugin(stateRoot string, pluginIdentifier string) (bool, error) {
	resolvedStateRoot, err := trawlkit.ResolveStateRoot(stateRoot)
	if err != nil {
		return false, err
	}
	pluginID := strings.TrimSpace(pluginIdentifier)
	if err := secrets.ValidatePluginIdentifier(pluginID); err != nil {
		return false, err
	}
	pluginDir := filepath.Join(resolvedStateRoot, "plugins", pluginID)
	removedAny := false
	for _, filename := range []string{stagedPluginBinaryFilename, pluginTrustRecordFilename} {
		target := filepath.Join(pluginDir, filename)
		if err := os.Remove(target); err == nil {
			removedAny = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return removedAny, err
		}
	}
	_ = os.Remove(pluginDir)
	return removedAny, nil
}

// ParseSelfHostedHostApprovalSpec parses "host:port=cidr1[,cidr2]" into a
// validated SelfHostedNetworkHostApproval protobuf message.
func ParseSelfHostedHostApprovalSpec(spec string) (*plugincontract.SelfHostedNetworkHostApproval, error) {
	rawHost, rawPrefixes, hasEq := strings.Cut(strings.TrimSpace(spec), "=")
	if !hasEq || strings.TrimSpace(rawHost) == "" || strings.TrimSpace(rawPrefixes) == "" {
		return nil, fmt.Errorf("self-hosted approval %q must use HOST:PORT=CIDR[,CIDR...]", spec)
	}
	normalizedHost, err := pluginproxy.NormalizeHostAndPort(rawHost)
	if err != nil {
		return nil, fmt.Errorf("self-hosted approval host %q: %w", rawHost, err)
	}
	rawList := strings.Split(rawPrefixes, ",")
	parsedPrefixes, err := pluginproxy.ParseIPPrefixes(rawList)
	if err != nil {
		return nil, fmt.Errorf("self-hosted approval prefixes for %q: %w", normalizedHost, err)
	}
	canonicalPrefixes := make([]string, 0, len(parsedPrefixes))
	for _, prefix := range parsedPrefixes {
		canonicalPrefixes = append(canonicalPrefixes, prefix.String())
	}
	return &plugincontract.SelfHostedNetworkHostApproval{
		HostAndPort:       normalizedHost,
		AllowedIpPrefixes: canonicalPrefixes,
	}, nil
}

func buildValidatedPluginTrustRecord(
	pluginID string,
	digestHex string,
	req StageExternalPluginRequest,
) (*plugincontract.PluginTrustRecord, error) {
	record := &plugincontract.PluginTrustRecord{
		PluginIdentifier:        pluginID,
		ApprovedBinarySha256Hex: digestHex,
	}
	for _, rawHost := range req.ApprovedNetworkHosts {
		normalized, err := pluginproxy.NormalizeHostAndPort(rawHost)
		if err != nil {
			return nil, fmt.Errorf("approved network host %q: %w", rawHost, err)
		}
		record.ApprovedNetworkHosts = append(record.ApprovedNetworkHosts, normalized)
	}
	for _, approval := range req.ApprovedSelfHostedHosts {
		if approval == nil {
			continue
		}
		normalizedHost, err := pluginproxy.NormalizeHostAndPort(approval.GetHostAndPort())
		if err != nil {
			return nil, fmt.Errorf("approved self-hosted host %q: %w", approval.GetHostAndPort(), err)
		}
		if _, err := pluginproxy.ParseIPPrefixes(approval.GetAllowedIpPrefixes()); err != nil {
			return nil, fmt.Errorf("approved self-hosted host %q prefixes: %w", normalizedHost, err)
		}
		record.ApprovedSelfHostedNetworkHosts = append(record.ApprovedSelfHostedNetworkHosts, &plugincontract.SelfHostedNetworkHostApproval{
			HostAndPort:       normalizedHost,
			AllowedIpPrefixes: append([]string(nil), approval.GetAllowedIpPrefixes()...),
		})
	}
	for _, rawPath := range req.ApprovedReadPaths {
		absPath, err := filepath.Abs(rawPath)
		if err != nil || rawPath == "" || rawPath != strings.TrimSpace(rawPath) || absPath != strings.TrimSpace(absPath) {
			return nil, fmt.Errorf("approved read path %q is invalid", rawPath)
		}
		record.ApprovedReadPaths = append(record.ApprovedReadPaths, absPath)
	}
	for _, rawKey := range req.ApprovedReadSecretKeys {
		key := strings.TrimSpace(rawKey)
		if err := secrets.ValidatePluginSecretKey(key); err != nil {
			return nil, fmt.Errorf("approved read secret key: %w", err)
		}
		record.ApprovedReadSecretKeys = append(record.ApprovedReadSecretKeys, key)
	}
	for _, rawKey := range req.ApprovedWriteSecretKeys {
		key := strings.TrimSpace(rawKey)
		if err := secrets.ValidatePluginSecretKey(key); err != nil {
			return nil, fmt.Errorf("approved write secret key: %w", err)
		}
		record.ApprovedWriteSecretKeys = append(record.ApprovedWriteSecretKeys, key)
	}
	for _, rawOrigin := range req.ApprovedAuthOrigins {
		parsed, err := url.Parse(strings.TrimSpace(rawOrigin))
		if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.Path != "" {
			return nil, fmt.Errorf("approved auth origin %q must be https://host", rawOrigin)
		}
		record.ApprovedAuthOrigins = append(record.ApprovedAuthOrigins, "https://"+strings.ToLower(parsed.Host))
	}
	override, err := ResolvePluginArchiveDirectoryOverride(req.ApprovedArchiveDirOverride)
	if err != nil {
		return nil, err
	}
	record.ApprovedArchiveDirectoryOverride = override
	return record, nil
}

func ResolvePluginArchiveDirectoryOverride(override string) (string, error) {
	if override == "" {
		return "", nil
	}
	if strings.TrimSpace(override) != override {
		return "", fmt.Errorf("invalid archive directory %q", override)
	}
	return filepath.Abs(override)
}

func stageInspectedPluginBinary(sourcePath, destinationPath, expectedSHA256 string) error {
	src, err := os.Open(sourcePath)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	tmp, err := os.CreateTemp(filepath.Dir(destinationPath), ".stage-bin-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if _, err := io.Copy(tmp, src); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o755); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	digest, err := computeFileSHA256Hex(tmpPath)
	if err != nil {
		return err
	}
	if digest != expectedSHA256 {
		return errors.New("plugin executable changed during installation")
	}
	return os.Rename(tmpPath, destinationPath)
}

func writeBytesAtomically(destinationPath string, content []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(destinationPath), ".stage-trust-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, destinationPath)
}
