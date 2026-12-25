package cache

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestSnapshotSQLiteValidation(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source.db")
	if err := os.WriteFile(source, []byte("database"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, opts := range []SQLiteSnapshotOptions{
		{},
		{SourcePath: source},
		{SourcePath: source, DestinationDir: filepath.Join(dir, "out"), Name: "../escape.db"},
		{SourcePath: source, DestinationDir: filepath.Join(dir, "out"), MaxFileBytes: 1},
	} {
		if _, err := SnapshotSQLite(context.Background(), opts); err == nil {
			t.Fatalf("expected validation error for %+v", opts)
		}
	}
}
