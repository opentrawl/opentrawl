package cache

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	_ "github.com/mattn/go-sqlite3"
)

// mergeCopiedSQLiteFamilyIntoOneFile leaves path as one file that no reader
// needs a write-ahead log for.
func mergeCopiedSQLiteFamilyIntoOneFile(ctx context.Context, path string) error {
	return withCopiedSQLiteDatabase(path, []sqliteParam{{"mode", "rw"}}, func(db *sql.DB) error {
		if err := checkpointSQLite(ctx, db); err != nil {
			return err
		}
		if err := useRollbackJournal(ctx, db); err != nil {
			return err
		}
		return checkSQLiteIntegrity(ctx, db)
	})
}

// checkCopiedSQLiteFamily opens the copy read-only, because a writer that
// closes the database would merge its write-ahead log.
func checkCopiedSQLiteFamily(ctx context.Context, path string) error {
	return withCopiedSQLiteDatabase(path, []sqliteParam{{"mode", "ro"}, {"_query_only", "1"}}, func(db *sql.DB) error {
		return checkSQLiteIntegrity(ctx, db)
	})
}

func withCopiedSQLiteDatabase(path string, params []sqliteParam, use func(*sql.DB) error) error {
	db, err := sql.Open("sqlite3", sqliteSnapshotDSN(path, append(params, sqliteParam{"_busy_timeout", "5000"})...))
	if err != nil {
		return fmt.Errorf("open sqlite snapshot copy: %w", err)
	}
	db.SetMaxOpenConns(1)
	return errors.Join(use(db), db.Close())
}

func checkpointSQLite(ctx context.Context, db *sql.DB) error {
	var busy, logFrames, checkpointed int
	if err := db.QueryRowContext(ctx, "pragma wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &checkpointed); err != nil {
		return fmt.Errorf("checkpoint sqlite snapshot copy: %w", err)
	}
	if busy != 0 {
		return fmt.Errorf("checkpoint sqlite snapshot copy: busy")
	}
	return nil
}

func useRollbackJournal(ctx context.Context, db *sql.DB) error {
	var mode string
	if err := db.QueryRowContext(ctx, "pragma journal_mode=DELETE").Scan(&mode); err != nil {
		return fmt.Errorf("set sqlite snapshot journal mode: %w", err)
	}
	if !strings.EqualFold(mode, "delete") {
		return fmt.Errorf("set sqlite snapshot journal mode: got %s", mode)
	}
	return nil
}

func checkSQLiteIntegrity(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, "pragma integrity_check")
	if err != nil {
		return fmt.Errorf("check sqlite snapshot integrity: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var failures []string
	for rows.Next() {
		var result string
		if err := rows.Scan(&result); err != nil {
			return fmt.Errorf("read sqlite snapshot integrity check: %w", err)
		}
		if result != "ok" {
			failures = append(failures, result)
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read sqlite snapshot integrity check: %w", err)
	}
	if len(failures) > 0 {
		return fmt.Errorf("sqlite snapshot integrity_check failed: %s", strings.Join(failures, "; "))
	}
	return nil
}

type sqliteParam struct {
	key   string
	value string
}

func sqliteSnapshotDSN(path string, params ...sqliteParam) string {
	if runtime.GOOS == "windows" {
		path = filepath.ToSlash(path)
		if filepath.VolumeName(path) != "" && !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
	}
	u := url.URL{Scheme: "file", Path: path}
	query := url.Values{}
	for _, param := range params {
		query.Set(param.key, param.value)
	}
	u.RawQuery = query.Encode()
	return u.String()
}

func removeSQLiteSnapshotFiles(path string) error {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}
