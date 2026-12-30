package trawlkit

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit/output"
)

const runLockRetryDelay = 50 * time.Millisecond

type runLock struct {
	file *os.File
	path string
}

func acquireRunLock(base string) (*runLock, error) {
	if err := os.MkdirAll(base, 0o755); err != nil {
		return nil, fmt.Errorf("create state dir: %w", err)
	}
	path := filepath.Join(base, "run.lock")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open run lock: %w", err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) {
			return nil, lockHeldError{path: path}
		}
		return nil, fmt.Errorf("lock archive: %w", err)
	}
	if err := file.Truncate(0); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("clear run lock: %w", err)
	}
	runLockHolder := "pid=" + strconv.Itoa(os.Getpid()) + " started_at=" + time.Now().UTC().Format(time.RFC3339) + "\n"
	if _, err := file.WriteString(runLockHolder); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("write run lock: %w", err)
	}
	return &runLock{file: file, path: path}, nil
}

func acquireRunLockWait(ctx context.Context, base string) (*runLock, error) {
	for {
		lock, err := acquireRunLock(base)
		if err == nil {
			return lock, nil
		}
		if !IsArchiveBusyError(err) {
			return nil, err
		}
		timer := time.NewTimer(runLockRetryDelay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// IsArchiveBusyError reports whether err indicates that another process
// currently holds the target trawler's run.lock.
func IsArchiveBusyError(err error) bool {
	if err == nil {
		return false
	}
	var held lockHeldError
	if errors.As(err, &held) {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(TrawlerOperationErrorDescription(err).Code), "archive_busy")
}

// IsTrawlerRunLockHeld probes whether another process currently holds
// <stateRoot>/<trawler>/run.lock without creating files or waiting.
func IsTrawlerRunLockHeld(stateRoot string, trawler *RegisteredTrawlerIdentity) bool {
	paths, err := resolveTrawlerArchivePaths(stateRoot, trawler)
	if err != nil {
		return false
	}
	path := filepath.Join(paths.Base, "run.lock")
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return false
	}
	defer func() { _ = file.Close() }()
	if lockErr := syscall.Flock(int(file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); lockErr != nil {
		return errors.Is(lockErr, syscall.EWOULDBLOCK) || errors.Is(lockErr, syscall.EAGAIN)
	}
	_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	return false
}

func (l *runLock) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	return l.file.Close()
}

type lockHeldError struct {
	path string
}

func (e lockHeldError) Error() string {
	return "another run is already using this archive"
}

func (e lockHeldError) ErrorDescription() output.ErrorDescription {
	return output.ErrorDescription{
		Code:     "archive_busy",
		Message:  e.Error(),
		LockPath: e.path,
	}
}
