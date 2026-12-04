package log

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const reverseLogScanChunkBytes = 32 * 1024

var linePattern = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}) +(INFO|WARN|ERROR|DEBUG) +([^ ]+) +([^ ]+) +([a-z][a-z0-9_]*): (.*)$`)

type Line struct {
	Raw        string
	Timestamp  time.Time
	Level      Level
	RunID      string
	Command    string
	Event      string
	Message    string
	Visibility Visibility
}

type RunSummary struct {
	RunID      string
	Command    string
	StartedAt  time.Time
	FinishedAt time.Time
	Outcome    string
	LastEvent  string
	LineCount  int
	Error      *Line
	Version    string
	Commit     string
	Platform   string
}

type Reader struct {
	logPath string
}

func NewReader(
	stateRoot string,
	logOwner OpenTrawlLogOwner,
) (*Reader, error) {
	return NewReaderWithFileName(stateRoot, logOwner, currentLogName)
}

func NewReaderWithFileName(
	stateRoot string,
	logOwner OpenTrawlLogOwner,
	fileName string,
) (*Reader, error) {
	stateRoot = strings.TrimSpace(stateRoot)
	if stateRoot == "" {
		return nil, errors.New("state root is required")
	}
	logOwnerDirectoryName, err := logOwner.validatedLogDirectoryName()
	if err != nil {
		return nil, err
	}
	fileName = strings.TrimSpace(fileName)
	if fileName == "" {
		fileName = currentLogName
	}
	if !validLogFileName(fileName) {
		return nil, fmt.Errorf("invalid log file name %q", fileName)
	}
	return &Reader{
		logPath: filepath.Join(stateRoot, logOwnerDirectoryName, "logs", fileName),
	}, nil
}

func ParseLine(raw string) (Line, bool) {
	match := linePattern.FindStringSubmatch(raw)
	if match == nil {
		return Line{}, false
	}
	ts, err := time.ParseInLocation(logTimeLayout, match[1], time.Local)
	if err != nil {
		return Line{}, false
	}
	level, ok := parseLevel(match[2])
	if !ok {
		return Line{}, false
	}
	message := match[6]
	return Line{
		Raw:        raw,
		Timestamp:  ts,
		Level:      level,
		RunID:      match[3],
		Command:    match[4],
		Event:      match[5],
		Message:    message,
		Visibility: normalizeVisibility(Visibility(parseFields(message)["visibility"])),
	}, true
}

func (r *Reader) RecentLines(runID string, limit int) ([]Line, error) {
	if r == nil || limit <= 0 {
		return nil, nil
	}
	lines, err := r.lines(runID)
	if err != nil {
		return nil, err
	}
	if len(lines) <= limit {
		return lines, nil
	}
	return append([]Line(nil), lines[len(lines)-limit:]...), nil
}

// FirstConsecutiveArchiveUpdateFailureTime returns the timestamp of the first
// failed archive update in the current unbroken tail of completed update runs
// retained in this log. It returns the zero time when the latest completed
// update succeeded or no failed update is retained.
func (r *Reader) FirstConsecutiveArchiveUpdateFailureTime() (time.Time, error) {
	if r == nil {
		return time.Time{}, nil
	}
	file, err := os.Open(r.logPath)
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("open log reader: %w", err)
	}
	defer func() { _ = file.Close() }()

	info, err := file.Stat()
	if err != nil {
		return time.Time{}, fmt.Errorf("stat log reader: %w", err)
	}
	offset := info.Size()
	if offset == 0 {
		return time.Time{}, nil
	}

	var firstFailure time.Time
	var carry []byte
	chunk := make([]byte, reverseLogScanChunkBytes)
	for offset > 0 {
		readSize := min(int64(len(chunk)), offset)
		offset -= readSize
		n, readErr := file.ReadAt(chunk[:readSize], offset)
		if readErr != nil {
			return time.Time{}, fmt.Errorf("read log reader: %w", readErr)
		}
		block := make([]byte, n+len(carry))
		copy(block, chunk[:n])
		copy(block[n:], carry)

		var linesRegion []byte
		if offset > 0 {
			firstNewline := bytes.IndexByte(block, '\n')
			if firstNewline < 0 {
				carry = block
				continue
			}
			carry = append([]byte(nil), block[:firstNewline]...)
			linesRegion = block[firstNewline+1:]
		} else {
			carry = nil
			linesRegion = block
		}

		for len(linesRegion) > 0 {
			newlineIdx := bytes.LastIndexByte(linesRegion, '\n')
			var lineBytes []byte
			if newlineIdx >= 0 {
				lineBytes = linesRegion[newlineIdx+1:]
				linesRegion = linesRegion[:newlineIdx]
			} else {
				lineBytes = linesRegion
				linesRegion = nil
			}
			if len(lineBytes) == 0 {
				continue
			}
			if lineBytes[len(lineBytes)-1] == '\r' {
				lineBytes = lineBytes[:len(lineBytes)-1]
			}
			raw := string(lineBytes)
			if !strings.Contains(raw, " update finish: ") {
				continue
			}
			line, ok := ParseLine(raw)
			if !ok || line.Command != "update" || line.Event != "finish" {
				continue
			}
			switch finishOutcome(line) {
			case "success":
				return firstFailure, nil
			case "error":
				firstFailure = line.Timestamp
			}
		}
	}
	return firstFailure, nil
}

func (r *Reader) LastRun(runID string) (RunSummary, bool, error) {
	if r == nil {
		return RunSummary{}, false, nil
	}
	lines, err := r.lines("")
	if err != nil {
		return RunSummary{}, false, err
	}
	runID = strings.TrimSpace(runID)
	if runID == "" {
		for i := len(lines) - 1; i >= 0; i-- {
			if lines[i].RunID != "-" && lines[i].Event != "grammar" {
				runID = lines[i].RunID
				break
			}
		}
	}
	if runID == "" {
		return RunSummary{}, false, nil
	}
	var filtered []Line
	for _, line := range lines {
		if line.RunID == runID {
			filtered = append(filtered, line)
		}
	}
	if len(filtered) == 0 {
		return RunSummary{}, false, nil
	}
	return summarizeRun(runID, filtered), true, nil
}

func (r *Reader) MostRecentError(runID string) (Line, bool, error) {
	if r == nil {
		return Line{}, false, nil
	}
	lines, err := r.lines(runID)
	if err != nil {
		return Line{}, false, err
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if lines[i].Level == LevelError {
			return lines[i], true, nil
		}
	}
	return Line{}, false, nil
}

func IsUserFacingError(line Line) bool {
	if line.Level != "" && line.Level != LevelError {
		return false
	}
	return lineVisibility(line) == VisibilityUserFacing
}

// IsWorldStateError is kept for callers that used the old name. It now reads
// the explicit log visibility field only.
func IsWorldStateError(line Line) bool {
	return IsUserFacingError(line)
}

func lineVisibility(line Line) Visibility {
	if value := strings.TrimSpace(parseFields(line.Message)["visibility"]); value != "" {
		return normalizeVisibility(Visibility(value))
	}
	return normalizeVisibility(line.Visibility)
}

func (r *Reader) lines(runID string) ([]Line, error) {
	file, err := os.Open(r.logPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open log reader: %w", err)
	}
	defer func() { _ = file.Close() }()

	var lines []Line
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line, ok := ParseLine(scanner.Text())
		if !ok {
			continue
		}
		if runID != "" && line.RunID != runID {
			continue
		}
		lines = append(lines, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("scan log: %w", err)
	}
	return lines, nil
}

func summarizeRun(runID string, lines []Line) RunSummary {
	summary := RunSummary{
		RunID:   runID,
		Outcome: "running",
	}
	for _, line := range lines {
		if line.Event == "grammar" {
			continue
		}
		if summary.Command == "" {
			summary.Command = line.Command
		}
		summary.LastEvent = line.Event
		summary.LineCount++
		if summary.StartedAt.IsZero() || line.Event == "start" {
			summary.StartedAt = line.Timestamp
		}
		if line.Event == "start" {
			fields := parseFields(line.Message)
			summary.Version = fields["version"]
			summary.Commit = fields["commit"]
			summary.Platform = fields["platform"]
		}
		if line.Level == LevelError {
			copied := line
			summary.Error = &copied
			if summary.Outcome == "running" {
				summary.Outcome = "error"
			}
		}
		if line.Event == "finish" {
			summary.FinishedAt = line.Timestamp
			summary.Outcome = finishOutcome(line)
		}
	}
	if summary.LineCount == 0 {
		summary.Outcome = ""
	}
	return summary
}

func finishOutcome(line Line) string {
	outcome := strings.ToLower(strings.TrimSpace(parseFields(line.Message)["outcome"]))
	switch outcome {
	case "success", "succeeded":
		return "success"
	case "error", "failed", "failure":
		return "error"
	case "rejected":
		return "rejected"
	case "cancelled", "canceled":
		return "cancelled"
	}
	if line.Level == LevelError {
		return "error"
	}
	return "success"
}

func parseFields(message string) map[string]string {
	fields := make(map[string]string)
	for _, match := range valuePattern.FindAllStringSubmatch(message, -1) {
		if len(match) < 3 {
			continue
		}
		value := match[2]
		if strings.HasPrefix(value, `"`) {
			if unquoted, err := strconv.Unquote(value); err == nil {
				value = unquoted
			}
		}
		fields[match[1]] = value
	}
	return fields
}

func parseLevel(value string) (Level, bool) {
	switch value {
	case "INFO":
		return LevelInfo, true
	case "WARN":
		return LevelWarn, true
	case "ERROR":
		return LevelError, true
	case "DEBUG":
		return LevelDebug, true
	default:
		return "", false
	}
}
