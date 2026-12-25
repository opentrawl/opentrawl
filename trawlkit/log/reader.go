package log

import (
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
