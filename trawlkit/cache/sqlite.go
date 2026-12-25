package cache

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type SQLiteSnapshotOptions struct {
	SourcePath     string
	DestinationDir string
	Name           string
	// PreserveWAL keeps copied WAL frames beside the snapshot. It is only for
	// callers whose data contract reads WAL frames as source data, such as the
	// Notes version extractor. Other callers use the default checkpointed
	// single-file snapshot.
	PreserveWAL bool
}

type SQLiteSnapshot struct {
	Path string
}

// SnapshotSQLite writes one SQLite snapshot and returns a consistent
// point-in-time view. Under a concurrently writing source it may be a slightly
// earlier consistent view.
// The caller owns DestinationDir and decides whether snapshots are temporary
// or retained.
func SnapshotSQLite(ctx context.Context, opts SQLiteSnapshotOptions) (SQLiteSnapshot, error) {
	source := strings.TrimSpace(opts.SourcePath)
	if source == "" {
		return SQLiteSnapshot{}, errors.New("sqlite source path is required")
	}
	destination := strings.TrimSpace(opts.DestinationDir)
	if destination == "" {
		return SQLiteSnapshot{}, errors.New("sqlite destination dir is required")
	}
	info, err := os.Stat(source)
	if err != nil {
		return SQLiteSnapshot{}, fmt.Errorf("stat sqlite source: %w", err)
	}
	if !info.Mode().IsRegular() {
		return SQLiteSnapshot{}, fmt.Errorf("sqlite source is not a regular file: %s", source)
	}
	name := strings.TrimSpace(opts.Name)
	if name == "" {
		name = filepath.Base(source)
	}
	if filepath.Base(name) != name || name == "." || name == ".." {
		return SQLiteSnapshot{}, fmt.Errorf("sqlite snapshot name must be a file name: %q", name)
	}
	opts.SourcePath = source
	opts.DestinationDir = destination
	opts.Name = name
	if err := ctx.Err(); err != nil {
		return SQLiteSnapshot{}, err
	}
	if err := os.MkdirAll(destination, 0o700); err != nil {
		return SQLiteSnapshot{}, fmt.Errorf("create sqlite snapshot dir: %w", err)
	}

	var lastErr error
	for attempt := 1; attempt <= sqliteSnapshotAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return SQLiteSnapshot{}, err
		}
		snapshot, err := snapshotSQLiteAttempt(ctx, opts, attempt)
		if err == nil {
			return snapshot, nil
		}
		lastErr = err
	}
	return SQLiteSnapshot{}, fmt.Errorf("snapshot sqlite after %d attempts: %w", sqliteSnapshotAttempts, lastErr)
}

const sqliteSnapshotAttempts = 3

var errSQLiteSourceChanged = errors.New("sqlite source changed during copy")

const sqliteCopyChunkBytes = 1024 * 1024

type sqliteFamilyFingerprint map[string]sqliteFileFingerprint

type sqliteFileFingerprint struct {
	size    int64
	modTime time.Time
}

func snapshotSQLiteAttempt(ctx context.Context, opts SQLiteSnapshotOptions, attempt int) (SQLiteSnapshot, error) {
	workDir, err := os.MkdirTemp(opts.DestinationDir, "."+opts.Name+".work-")
	if err != nil {
		return SQLiteSnapshot{}, fmt.Errorf("create sqlite snapshot work dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(workDir) }()

	workPath := filepath.Join(workDir, opts.Name)
	before, err := fingerprintSQLiteFamily(opts.SourcePath)
	if err != nil {
		return SQLiteSnapshot{}, err
	}
	copiedSuffixes, err := copySQLiteFamily(ctx, opts.SourcePath, workPath)
	if err != nil {
		return SQLiteSnapshot{}, err
	}
	after, err := fingerprintSQLiteFamily(opts.SourcePath)
	if err != nil {
		return SQLiteSnapshot{}, err
	}
	if !before.Equal(after) && attempt < sqliteSnapshotAttempts {
		return SQLiteSnapshot{}, errSQLiteSourceChanged
	}

	snapshotSuffixes := copiedSuffixes
	if opts.PreserveWAL {
		err = checkCopiedSQLiteFamily(ctx, workPath)
	} else {
		err = mergeCopiedSQLiteFamilyIntoOneFile(ctx, workPath)
		snapshotSuffixes = []string{""}
	}
	if err != nil {
		return SQLiteSnapshot{}, err
	}

	target := filepath.Join(opts.DestinationDir, opts.Name)
	if err := removeSQLiteSnapshotFiles(target); err != nil {
		return SQLiteSnapshot{}, err
	}
	for _, suffix := range snapshotSuffixes {
		if err := os.Rename(workPath+suffix, target+suffix); err != nil {
			return SQLiteSnapshot{}, fmt.Errorf("commit sqlite snapshot: %w", err)
		}
	}
	return SQLiteSnapshot{Path: target}, nil
}

// copySQLiteFamily copies the database and the files SQLite keeps beside it.
// It returns the suffixes of the files that exist.
func copySQLiteFamily(ctx context.Context, source, target string) ([]string, error) {
	var copiedSuffixes []string
	for _, suffix := range []string{"", "-wal", "-shm"} {
		err := copySQLiteFile(ctx, source+suffix, target+suffix)
		if suffix != "" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		copiedSuffixes = append(copiedSuffixes, suffix)
	}
	return copiedSuffixes, nil
}

func fingerprintSQLiteFamily(source string) (sqliteFamilyFingerprint, error) {
	fingerprint := sqliteFamilyFingerprint{}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		path := source + suffix
		info, err := os.Stat(path)
		if err != nil {
			if suffix != "" && errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("stat sqlite snapshot source: %w", err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("sqlite snapshot source is not a regular file: %s", path)
		}
		fingerprint[suffix] = sqliteFileFingerprint{
			size:    info.Size(),
			modTime: info.ModTime(),
		}
	}
	return fingerprint, nil
}

func (f sqliteFamilyFingerprint) Equal(other sqliteFamilyFingerprint) bool {
	if len(f) != len(other) {
		return false
	}
	for suffix, want := range f {
		got, ok := other[suffix]
		if !ok {
			return false
		}
		if got.size != want.size || !got.modTime.Equal(want.modTime) {
			return false
		}
	}
	return true
}

func copySQLiteFile(ctx context.Context, source, target string) error {
	if err := cloneFile(source, target); err == nil {
		return os.Chmod(target, 0o600)
	}
	in, err := os.Open(source) // #nosec G304 -- caller explicitly selects the local SQLite source.
	if err != nil {
		return fmt.Errorf("open sqlite snapshot source: %w", err)
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) // #nosec G304 -- caller owns the snapshot directory.
	if err != nil {
		return fmt.Errorf("create sqlite snapshot: %w", err)
	}
	if err := copySQLiteBytes(ctx, out, in); err != nil {
		_ = out.Close()
		return fmt.Errorf("copy sqlite snapshot source: %w", err)
	}
	return out.Close()
}

func copySQLiteBytes(ctx context.Context, dst io.Writer, src io.Reader) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := io.CopyN(dst, src, sqliteCopyChunkBytes); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
	}
}
