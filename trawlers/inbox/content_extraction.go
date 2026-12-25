package inbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxIndexedExtractedTextBytes = 1 << 20 // 1 MiB cap for indexed text
	maxExtractorStderrBytes      = 4 << 10 // 4 KiB diagnostic stderr capture
	extractorExecutionTimeout    = 120 * time.Second

	inboxOCRExtractorEnvVar    = "OPENTRAWL_INBOX_OCR_CMD"
	inboxOfficeExtractorEnvVar = "OPENTRAWL_INBOX_OFFICE_CMD"
	inboxASRExtractorEnvVar    = "OPENTRAWL_INBOX_ASR_CMD"
	inboxWhisperModelEnvVar    = "OPENTRAWL_INBOX_WHISPER_MODEL"

	extractorNameDirectUTF8        = "direct-utf8"
	extractorVersionDirectUTF8     = "builtin-1"
	extractorNameLiteParseOCRia    = "liteparse-ocria"
	extractorNamePDFToTextFallback = "pdftotext-fallback"
	extractorNameMarkItDown        = "markitdown"
	extractorNameWhisperCLI        = "whisper-cli"
)

// inboxContentCategory classifies an inbox item's payload to choose the local
// extraction seam without relying on Apple Vision OCR.
type inboxContentCategory int

const (
	inboxContentCategoryOther inboxContentCategory = iota
	inboxContentCategoryPlainText
	inboxContentCategoryPDF
	inboxContentCategoryImage
	inboxContentCategoryOfficeDocument
	inboxContentCategoryAudio
)

// inboxItemContentExtractionResult carries derived text and provenance from one
// run of the local extractor seam.
type inboxItemContentExtractionResult struct {
	extractedText    string
	extractorName    string
	extractorVersion string
	status           inboxExtractionStatus
	extractionError  string
}

// extractInboxItemContent runs the replaceable local extraction seam for one
// archived inbox item. Missing or failing extractors never fail ingest: they
// record pending_extractor or failed so the immutable original remains safely
// archived and can be re-extracted later with a stronger extractor.
func extractInboxItemContent(
	ctx context.Context,
	originalPath string,
	mimeType string,
	filename string,
	plainText string,
	sourceURL string,
) inboxItemContentExtractionResult {
	trimmedOriginalPath := strings.TrimSpace(originalPath)
	trimmedPlainText := strings.TrimSpace(plainText)
	trimmedSourceURL := strings.TrimSpace(sourceURL)

	if trimmedOriginalPath == "" {
		combined := combineDirectTextAndURL(trimmedPlainText, trimmedSourceURL)
		if combined == "" {
			return inboxItemContentExtractionResult{
				status: inboxExtractionStatusNotNeeded,
			}
		}
		return inboxItemContentExtractionResult{
			extractedText:    truncateUTF8StringToByteLimit(combined, maxIndexedExtractedTextBytes),
			extractorName:    extractorNameDirectUTF8,
			extractorVersion: extractorVersionDirectUTF8,
			status:           inboxExtractionStatusExtracted,
		}
	}

	category := classifyInboxContentCategory(filename, trimmedOriginalPath, mimeType)
	switch category {
	case inboxContentCategoryPlainText:
		return extractDirectUTF8File(trimmedOriginalPath, trimmedPlainText, trimmedSourceURL)
	case inboxContentCategoryPDF:
		return extractPDFOrImageFile(ctx, trimmedOriginalPath, mimeType, filename, true)
	case inboxContentCategoryImage:
		return extractPDFOrImageFile(ctx, trimmedOriginalPath, mimeType, filename, false)
	case inboxContentCategoryOfficeDocument:
		return extractOfficeDocumentFile(ctx, trimmedOriginalPath)
	case inboxContentCategoryAudio:
		return extractAudioFile(ctx, trimmedOriginalPath)
	case inboxContentCategoryOther:
		combined := combineDirectTextAndURL(trimmedPlainText, trimmedSourceURL)
		if combined != "" {
			return inboxItemContentExtractionResult{
				extractedText:    truncateUTF8StringToByteLimit(combined, maxIndexedExtractedTextBytes),
				extractorName:    extractorNameDirectUTF8,
				extractorVersion: extractorVersionDirectUTF8,
				status:           inboxExtractionStatusExtracted,
			}
		}
		return inboxItemContentExtractionResult{
			status: inboxExtractionStatusNotNeeded,
		}
	default:
		return inboxItemContentExtractionResult{
			status: inboxExtractionStatusNotNeeded,
		}
	}
}

func combineDirectTextAndURL(plainText, sourceURL string) string {
	switch {
	case plainText != "" && sourceURL != "" && !strings.Contains(plainText, sourceURL):
		return plainText + "\n" + sourceURL
	case plainText != "":
		return plainText
	default:
		return sourceURL
	}
}

func normalizedInboxMIMEType(raw string) string {
	base := strings.TrimSpace(strings.Split(raw, ";")[0])
	return strings.ToLower(base)
}

func classifyInboxContentCategory(filename, originalPath, mimeType string) inboxContentCategory {
	ext := strings.ToLower(filepath.Ext(strings.TrimSpace(filename)))
	if ext == "" {
		ext = strings.ToLower(filepath.Ext(strings.TrimSpace(originalPath)))
	}
	mime := normalizedInboxMIMEType(mimeType)

	switch ext {
	case ".txt", ".md", ".markdown", ".json", ".jsonl", ".csv", ".tsv", ".xml", ".yaml", ".yml", ".toml", ".log", ".html", ".htm", ".ics", ".vcf":
		return inboxContentCategoryPlainText
	case ".pdf":
		return inboxContentCategoryPDF
	case ".png", ".jpg", ".jpeg", ".heic", ".heif", ".webp", ".tif", ".tiff", ".bmp":
		return inboxContentCategoryImage
	case ".docx", ".xlsx", ".pptx", ".doc", ".xls", ".ppt", ".odt", ".rtf":
		return inboxContentCategoryOfficeDocument
	case ".m4a", ".mp3", ".wav", ".aac", ".ogg", ".opus", ".flac":
		return inboxContentCategoryAudio
	}

	switch {
	case mime == "application/pdf":
		return inboxContentCategoryPDF
	case mime == "application/rtf" || mime == "text/rtf" ||
		mime == "application/msword" ||
		mime == "application/vnd.ms-excel" ||
		mime == "application/vnd.ms-powerpoint" ||
		mime == "application/vnd.oasis.opendocument.text" ||
		strings.HasPrefix(mime, "application/vnd.openxmlformats-officedocument."):
		return inboxContentCategoryOfficeDocument
	case strings.HasPrefix(mime, "text/") ||
		mime == "application/json" ||
		mime == "application/xml" ||
		mime == "application/javascript" ||
		mime == "application/x-yaml" ||
		mime == "application/csv":
		return inboxContentCategoryPlainText
	case mime == "image/png" || mime == "image/jpeg" || mime == "image/heic" ||
		mime == "image/heif" || mime == "image/webp" || mime == "image/tiff" || mime == "image/bmp":
		return inboxContentCategoryImage
	case strings.HasPrefix(mime, "audio/"):
		return inboxContentCategoryAudio
	default:
		return inboxContentCategoryOther
	}
}

func extractDirectUTF8File(originalPath, plainText, sourceURL string) inboxItemContentExtractionResult {
	file, err := os.Open(originalPath)
	if err != nil {
		return inboxItemContentExtractionResult{
			extractorName:    extractorNameDirectUTF8,
			extractorVersion: extractorVersionDirectUTF8,
			status:           inboxExtractionStatusFailed,
			extractionError:  fmt.Sprintf("open archived file: %v", err),
		}
	}
	defer func() { _ = file.Close() }()

	rawBytes, err := io.ReadAll(io.LimitReader(file, maxIndexedExtractedTextBytes+1))
	if err != nil {
		return inboxItemContentExtractionResult{
			extractorName:    extractorNameDirectUTF8,
			extractorVersion: extractorVersionDirectUTF8,
			status:           inboxExtractionStatusFailed,
			extractionError:  fmt.Sprintf("read archived file: %v", err),
		}
	}
	text := strings.TrimSpace(strings.ToValidUTF8(string(rawBytes), ""))
	if text == "" {
		text = combineDirectTextAndURL(plainText, sourceURL)
	}
	return inboxItemContentExtractionResult{
		extractedText:    truncateUTF8StringToByteLimit(text, maxIndexedExtractedTextBytes),
		extractorName:    extractorNameDirectUTF8,
		extractorVersion: extractorVersionDirectUTF8,
		status:           inboxExtractionStatusExtracted,
	}
}

var standardLaunchdSafeBinaryDirectories = []string{
	"/opt/homebrew/bin",
	"/usr/local/bin",
	"/run/current-system/sw/bin",
	"/usr/bin",
}

type resolvedLocalExtractorCommand struct {
	executablePath   string
	baseArguments    []string
	extractorName    string
	extractorVersion string
	fromEnvOverride  bool
}

// extractPDFOrImageFile runs the local OCR / document parser for PDFs and
// images. Apple Vision OCR is intentionally never invoked.
func extractPDFOrImageFile(
	ctx context.Context,
	originalPath string,
	mimeType string,
	filename string,
	isPDF bool,
) inboxItemContentExtractionResult {
	resolved, found, failure := resolveLocalExtractorCommand(
		inboxOCRExtractorEnvVar,
		filepath.Join("liteparse-ocria", "run"),
		extractorNameLiteParseOCRia,
		extractorNameLiteParseOCRia,
	)
	if failure != nil {
		return *failure
	}
	if found {
		inputPath := originalPath
		if !isPDF && isHEICOrHEIFImage(filename, originalPath, mimeType) {
			tmpPNGPath, cleanup, err := transcodeHEICImageToTemporaryPNG(ctx, originalPath)
			if err != nil {
				return inboxItemContentExtractionResult{
					extractorName:    resolved.extractorName,
					extractorVersion: resolved.extractorVersion,
					status:           inboxExtractionStatusFailed,
					extractionError:  err.Error(),
				}
			}
			defer cleanup()
			inputPath = tmpPNGPath
		}
		args := make([]string, 0, len(resolved.baseArguments)+1)
		args = append(args, resolved.baseArguments...)
		args = append(args, inputPath)
		return runResolvedExtractorBinary(ctx, resolved.executablePath, args, resolved.extractorName, resolved.extractorVersion)
	}

	if isPDF {
		if pdftotextPath, ok := lookupLaunchdSafeExtractorExecutable("pdftotext", "pdftotext"); ok {
			return runResolvedExtractorBinary(ctx, pdftotextPath, []string{"-layout", originalPath, "-"}, extractorNamePDFToTextFallback, "")
		}
	}

	return inboxItemContentExtractionResult{
		extractorName:   extractorNameLiteParseOCRia,
		status:          inboxExtractionStatusPendingExtractor,
		extractionError: "local OCR extractor (~/.local/share/opentrawl/extractors/liteparse-ocria/run or OPENTRAWL_INBOX_OCR_CMD) is not installed",
	}
}

func extractOfficeDocumentFile(ctx context.Context, originalPath string) inboxItemContentExtractionResult {
	resolved, found, failure := resolveLocalExtractorCommand(
		inboxOfficeExtractorEnvVar,
		extractorNameMarkItDown,
		extractorNameMarkItDown,
		extractorNameMarkItDown,
	)
	if failure != nil {
		return *failure
	}
	if found {
		args := make([]string, 0, len(resolved.baseArguments)+1)
		args = append(args, resolved.baseArguments...)
		args = append(args, originalPath)
		return runResolvedExtractorBinary(ctx, resolved.executablePath, args, resolved.extractorName, resolved.extractorVersion)
	}

	return inboxItemContentExtractionResult{
		extractorName:   extractorNameMarkItDown,
		status:          inboxExtractionStatusPendingExtractor,
		extractionError: "markitdown is not installed",
	}
}

func extractAudioFile(ctx context.Context, originalPath string) inboxItemContentExtractionResult {
	resolved, found, failure := resolveLocalExtractorCommand(
		inboxASRExtractorEnvVar,
		extractorNameWhisperCLI,
		extractorNameWhisperCLI,
		extractorNameWhisperCLI,
	)
	if failure != nil {
		return *failure
	}
	if !found {
		return inboxItemContentExtractionResult{
			extractorName:   extractorNameWhisperCLI,
			status:          inboxExtractionStatusPendingExtractor,
			extractionError: "local speech transcription extractor (whisper-cli or OPENTRAWL_INBOX_ASR_CMD) is not installed",
		}
	}
	if resolved.fromEnvOverride {
		args := make([]string, 0, len(resolved.baseArguments)+1)
		args = append(args, resolved.baseArguments...)
		args = append(args, originalPath)
		return runResolvedExtractorBinary(ctx, resolved.executablePath, args, resolved.extractorName, resolved.extractorVersion)
	}

	modelPath, missingReason := resolveConfiguredWhisperModelPath()
	if modelPath == "" {
		return inboxItemContentExtractionResult{
			extractorName:   resolved.extractorName,
			status:          inboxExtractionStatusPendingExtractor,
			extractionError: missingReason,
		}
	}
	args := []string{"-m", modelPath, "--no-timestamps", "-f", originalPath}
	return runResolvedExtractorBinary(ctx, resolved.executablePath, args, resolved.extractorName, resolved.extractorVersion)
}

func isHEICOrHEIFImage(filename, originalPath, mimeType string) bool {
	for _, candidate := range []string{filename, originalPath} {
		switch strings.ToLower(filepath.Ext(strings.TrimSpace(candidate))) {
		case ".heic", ".heif":
			return true
		}
	}
	mime := normalizedInboxMIMEType(mimeType)
	return mime == "image/heic" || mime == "image/heif"
}

// transcodeHEICImageToTemporaryPNG converts an immutable archived HEIC/HEIF
// image into a temporary PNG using macOS /usr/bin/sips so OCR tools that do
// not accept HEIC can read it without modifying the original file.
func transcodeHEICImageToTemporaryPNG(ctx context.Context, originalPath string) (string, func(), error) {
	sipsBinary := "/usr/bin/sips"
	if !isExecutableRegularFile(sipsBinary) {
		resolved, ok := lookupLaunchdSafeExtractorExecutable("", "sips")
		if !ok {
			return "", nil, errors.New("transcode HEIC/HEIF image: /usr/bin/sips is not available")
		}
		sipsBinary = resolved
	}

	tmpDir, err := os.MkdirTemp("", "opentrawl-inbox-heic-*")
	if err != nil {
		return "", nil, fmt.Errorf("create temporary directory for HEIC/HEIF transcode: %w", err)
	}
	tmpPNGPath := filepath.Join(tmpDir, "transcoded.png")
	cleanup := func() {
		_ = os.Remove(tmpPNGPath)
		_ = os.Remove(tmpDir)
	}

	execCtx, cancel := context.WithTimeout(ctx, extractorExecutionTimeout)
	defer cancel()

	cmd := exec.CommandContext(execCtx, sipsBinary, "-s", "format", "png", originalPath, "--out", tmpPNGPath)
	stdoutBuf := &boundedMemoryBuffer{limit: maxExtractorStderrBytes}
	stderrBuf := &boundedMemoryBuffer{limit: maxExtractorStderrBytes}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	if err := cmd.Run(); err != nil {
		cleanup()
		errText := strings.TrimSpace(strings.ToValidUTF8(stderrBuf.buf.String(), ""))
		if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
			return "", nil, fmt.Errorf("HEIC/HEIF transcode timed out after %s", extractorExecutionTimeout)
		}
		if errText == "" {
			errText = strings.TrimSpace(strings.ToValidUTF8(stdoutBuf.buf.String(), ""))
		}
		if errText == "" {
			errText = err.Error()
		} else if len(errText) > 500 {
			errText = truncateUTF8StringToByteLimit(errText, 500)
		}
		return "", nil, fmt.Errorf("transcode HEIC/HEIF to PNG via sips: %s", errText)
	}

	info, statErr := os.Stat(tmpPNGPath)
	if statErr != nil || info.IsDir() || info.Size() == 0 {
		cleanup()
		return "", nil, errors.New("transcode HEIC/HEIF to PNG via sips produced no output image")
	}
	return tmpPNGPath, cleanup, nil
}

// resolveLocalExtractorCommand locates an external extractor in launchd-safe
// order: (a) explicit override env var, (b) ~/.local/share/opentrawl/extractors/<subpath>,
// (c) PATH via exec.LookPath, and (d) standard system/package bin directories.
func resolveLocalExtractorCommand(
	overrideEnvVar string,
	extractorsSubpath string,
	binaryName string,
	defaultExtractorName string,
) (resolvedLocalExtractorCommand, bool, *inboxItemContentExtractionResult) {
	if override := strings.TrimSpace(os.Getenv(overrideEnvVar)); override != "" {
		binary, baseArgs, err := parseExtractorCommandSpec(override)
		if err != nil {
			return resolvedLocalExtractorCommand{}, false, &inboxItemContentExtractionResult{
				extractorName:   defaultExtractorName,
				status:          inboxExtractionStatusFailed,
				extractionError: err.Error(),
			}
		}
		extractorName := filepath.Base(binary)
		if extractorName == "" || extractorName == "." || extractorName == string(filepath.Separator) {
			extractorName = defaultExtractorName
		}
		resolvedBinary, lookErr := resolveExtractorExecutable(binary)
		if lookErr != nil {
			return resolvedLocalExtractorCommand{}, false, &inboxItemContentExtractionResult{
				extractorName:   extractorName,
				status:          inboxExtractionStatusPendingExtractor,
				extractionError: fmt.Sprintf("configured extractor %q not found: %v", binary, lookErr),
			}
		}
		return resolvedLocalExtractorCommand{
			executablePath:   resolvedBinary,
			baseArguments:    baseArgs,
			extractorName:    extractorName,
			extractorVersion: readSiblingVersionFile(resolvedBinary),
			fromEnvOverride:  true,
		}, true, nil
	}

	if path, ok := lookupLaunchdSafeExtractorExecutable(extractorsSubpath, binaryName); ok {
		return resolvedLocalExtractorCommand{
			executablePath:   path,
			extractorName:    defaultExtractorName,
			extractorVersion: readSiblingVersionFile(path),
		}, true, nil
	}
	return resolvedLocalExtractorCommand{}, false, nil
}

func lookupLaunchdSafeExtractorExecutable(extractorsSubpath, binaryName string) (string, bool) {
	if extractorsSubpath != "" {
		if candidate, ok := opentrawlExtractorInstallPath(extractorsSubpath); ok && isExecutableRegularFile(candidate) {
			return candidate, true
		}
	}
	if binaryName != "" {
		if onPath, err := exec.LookPath(binaryName); err == nil {
			return onPath, true
		}
		for _, dir := range standardLaunchdSafeBinaryDirectories {
			candidate := filepath.Join(dir, binaryName)
			if isExecutableRegularFile(candidate) {
				return candidate, true
			}
		}
	}
	return "", false
}

func resolveConfiguredWhisperModelPath() (string, string) {
	if envModel := strings.TrimSpace(os.Getenv(inboxWhisperModelEnvVar)); envModel != "" {
		expanded := expandHomePrefix(envModel)
		if isRegularFile(expanded) {
			return expanded, ""
		}
		return "", fmt.Sprintf("configured whisper model (%s=%q) not found", inboxWhisperModelEnvVar, envModel)
	}
	if defaultModelPath, ok := opentrawlExtractorInstallPath(filepath.Join("whisper", "model.bin")); ok {
		if isRegularFile(defaultModelPath) {
			return defaultModelPath, ""
		}
	}
	return "", "whisper-cli requires a model file: set OPENTRAWL_INBOX_WHISPER_MODEL or place one at ~/.local/share/opentrawl/extractors/whisper/model.bin"
}

func opentrawlExtractorInstallPath(relativeSubpath string) (string, bool) {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", false
	}
	return filepath.Join(home, ".local", "share", "opentrawl", "extractors", relativeSubpath), true
}

func expandHomePrefix(path string) string {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
			return filepath.Join(home, rest)
		}
	}
	return path
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func isExecutableRegularFile(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0o111 != 0
}

func readSiblingVersionFile(binaryPath string) string {
	versionPath := filepath.Join(filepath.Dir(binaryPath), "VERSION")
	raw, err := os.ReadFile(versionPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func resolveExtractorExecutable(binary string) (string, error) {
	expanded := expandHomePrefix(binary)
	if strings.ContainsRune(expanded, filepath.Separator) {
		if !isExecutableRegularFile(expanded) {
			return "", os.ErrNotExist
		}
		return expanded, nil
	}
	if onPath, err := exec.LookPath(expanded); err == nil {
		return onPath, nil
	}
	for _, dir := range standardLaunchdSafeBinaryDirectories {
		candidate := filepath.Join(dir, expanded)
		if isExecutableRegularFile(candidate) {
			return candidate, nil
		}
	}
	return "", exec.ErrNotFound
}

// parseExtractorCommandSpec parses an environment-configured extractor command
// without invoking a shell. If rawCommand itself points to an existing
// executable file (even when its path contains spaces), it is used directly.
func parseExtractorCommandSpec(rawCommand string) (string, []string, error) {
	trimmed := strings.TrimSpace(rawCommand)
	if trimmed == "" {
		return "", nil, errors.New("extractor command is empty")
	}
	if expanded := expandHomePrefix(trimmed); isExecutableRegularFile(expanded) {
		return expanded, nil, nil
	}
	tokens, err := splitCommandArguments(trimmed)
	if err != nil {
		return "", nil, err
	}
	if len(tokens) == 0 {
		return "", nil, errors.New("extractor command is empty")
	}
	return tokens[0], tokens[1:], nil
}

func splitCommandArguments(raw string) ([]string, error) {
	var (
		tokens   []string
		current  strings.Builder
		inSingle bool
		inDouble bool
		escaped  bool
		hasToken bool
	)
	for _, r := range raw {
		switch {
		case escaped:
			current.WriteRune(r)
			escaped = false
			hasToken = true
		case r == '\\' && !inSingle:
			escaped = true
			hasToken = true
		case r == '\'' && !inDouble:
			inSingle = !inSingle
			hasToken = true
		case r == '"' && !inSingle:
			inDouble = !inDouble
			hasToken = true
		case (r == ' ' || r == '\t') && !inSingle && !inDouble:
			if hasToken {
				tokens = append(tokens, current.String())
				current.Reset()
				hasToken = false
			}
		default:
			current.WriteRune(r)
			hasToken = true
		}
	}
	if inSingle || inDouble || escaped {
		return nil, errors.New("extractor command has unterminated quote or escape")
	}
	if hasToken {
		tokens = append(tokens, current.String())
	}
	return tokens, nil
}

type boundedMemoryBuffer struct {
	limit int
	buf   bytes.Buffer
}

func (b *boundedMemoryBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - b.buf.Len()
	if remaining > 0 {
		if len(p) > remaining {
			_, _ = b.buf.Write(p[:remaining])
		} else {
			_, _ = b.buf.Write(p)
		}
	}
	// Report full write so the subprocess is not killed by EPIPE on long outputs.
	return len(p), nil
}

func runResolvedExtractorBinary(
	ctx context.Context,
	binaryPath string,
	args []string,
	extractorName string,
	extractorVersion string,
) inboxItemContentExtractionResult {
	execCtx, cancel := context.WithTimeout(ctx, extractorExecutionTimeout)
	defer cancel()

	cmd := exec.CommandContext(execCtx, binaryPath, args...)
	stdoutBuf := &boundedMemoryBuffer{limit: maxIndexedExtractedTextBytes + 64<<10}
	stderrBuf := &boundedMemoryBuffer{limit: maxExtractorStderrBytes}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	err := cmd.Run()
	if err != nil {
		errText := strings.TrimSpace(strings.ToValidUTF8(stderrBuf.buf.String(), ""))
		if errors.Is(execCtx.Err(), context.DeadlineExceeded) {
			errText = fmt.Sprintf("extractor timed out after %s", extractorExecutionTimeout)
		} else if errText == "" {
			errText = err.Error()
		} else if len(errText) > 500 {
			errText = truncateUTF8StringToByteLimit(errText, 500)
		}
		return inboxItemContentExtractionResult{
			extractorName:    extractorName,
			extractorVersion: extractorVersion,
			status:           inboxExtractionStatusFailed,
			extractionError:  errText,
		}
	}

	extracted := strings.TrimSpace(strings.ToValidUTF8(stdoutBuf.buf.String(), ""))
	return inboxItemContentExtractionResult{
		extractedText:    truncateUTF8StringToByteLimit(extracted, maxIndexedExtractedTextBytes),
		extractorName:    extractorName,
		extractorVersion: extractorVersion,
		status:           inboxExtractionStatusExtracted,
	}
}

func truncateUTF8StringToByteLimit(text string, maxBytes int) string {
	if maxBytes <= 0 || len(text) <= maxBytes {
		return text
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(text[end]) {
		end--
	}
	return text[:end]
}
