package cache

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

type sqliteSourceState map[string]sqliteFileState

type sqliteFileState struct {
	mode    os.FileMode
	size    int64
	modTime time.Time
	sum     [32]byte
}

func TestSnapshotSQLiteLeavesQuiescentWALSourceByteIdentical(t *testing.T) {
	source := quiescentWALSource(t)
	before := readSQLiteSourceState(t, filepath.Dir(source))

	destination := filepath.Join(t.TempDir(), "snapshot")
	snap, err := SnapshotSQLite(context.Background(), SQLiteSnapshotOptions{
		SourcePath:     source,
		DestinationDir: destination,
		Name:           "archive.sqlite",
	})
	if err != nil {
		t.Fatal(err)
	}
	after := readSQLiteSourceState(t, filepath.Dir(source))
	if err := diffSQLiteSourceState(before, after); err != nil {
		t.Fatal(err)
	}
	assertNoSQLiteSnapshotSidecars(t, source)
	assertNoSQLiteSnapshotSidecars(t, snap.Path)
	if got := readThingCount(t, snap.Path); got != 1 {
		t.Fatalf("snapshot thing count = %d, want 1", got)
	}
	if snap.Path != filepath.Join(destination, "archive.sqlite") {
		t.Fatalf("snapshot = %+v", snap)
	}
	t.Log("snapshot_source_unchanged=true wal_exists=false shm_exists=false")
}

func TestSnapshotSQLiteHonorsContextDeadline(t *testing.T) {
	source := quiescentWALSource(t)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	_, err := SnapshotSQLite(ctx, SQLiteSnapshotOptions{
		SourcePath:     source,
		DestinationDir: filepath.Join(t.TempDir(), "snapshot"),
		Name:           "archive.sqlite",
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context deadline exceeded", err)
	}
}

func TestSnapshotOfADatabaseThatIsBeingWrittenIsWhole(t *testing.T) {
	source := filepath.Join(t.TempDir(), "source.sqlite")
	db, err := sql.Open("sqlite3", source)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	// Every transaction moves one between the two halves, so their sum is
	// constant in any state that was ever committed.
	if _, err := db.Exec(`pragma journal_mode=WAL; pragma wal_autocheckpoint=20;
create table halves(half integer primary key, amount integer not null, padding blob not null);
with recursive numbers(n) as (select 1 union all select n+1 from numbers where n < 2000)
insert into halves select n, 100, randomblob(20000) from numbers`); err != nil {
		t.Fatal(err)
	}
	stopWriting := make(chan struct{})
	writerStopped := make(chan error, 1)
	go func() {
		for n := 0; ; n++ {
			select {
			case <-stopWriting:
				writerStopped <- nil
				return
			case <-time.After(5 * time.Millisecond):
			}
			if _, err := db.Exec(`update halves set amount = amount + case when half <= 1000 then 1 else -1 end, padding = randomblob(20000) where half in (?, ?)`, n%1000+1, n%1000+1001); err != nil {
				writerStopped <- err
				return
			}
		}
	}()

	wholeSnapshots := 0
	for range 5 {
		snapshot, err := SnapshotSQLite(context.Background(), SQLiteSnapshotOptions{SourcePath: source, DestinationDir: t.TempDir()})
		if errors.Is(err, errSQLiteSourceChanged) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		copied, err := sql.Open("sqlite3", snapshot.Path)
		if err != nil {
			t.Fatal(err)
		}
		var total int
		err = copied.QueryRow(`select sum(amount) from halves`).Scan(&total)
		_ = copied.Close()
		if err != nil || total != 200_000 {
			t.Fatalf("total = %d, err = %v, want 200000", total, err)
		}
		wholeSnapshots++
	}
	if wholeSnapshots == 0 {
		t.Fatal("every snapshot was refused")
	}
	close(stopWriting)
	if err := <-writerStopped; err != nil {
		t.Fatal(err)
	}
}

func TestCancelledSnapshotLeavesNothingBehind(t *testing.T) {
	source := quiescentWALSource(t)
	destination := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := SnapshotSQLite(ctx, SQLiteSnapshotOptions{SourcePath: source, DestinationDir: destination}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context canceled", err)
	}
	if left, err := os.ReadDir(destination); err != nil || len(left) != 0 {
		t.Fatalf("left behind = %v, err = %v", left, err)
	}
}

func quiescentWALSource(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "source.sqlite")
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`pragma journal_mode=WAL`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`pragma wal_autocheckpoint=0`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`create table things(id text primary key, value text not null); insert into things(id, value) values('one', 'synthetic');`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if _, err := db.Exec(`pragma wal_checkpoint(TRUNCATE)`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	removeSQLiteSnapshotSidecars(t, path)
	assertNoSQLiteSnapshotSidecars(t, path)
	return path
}

func readThingCount(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite3", sqliteSnapshotDSN(path,
		sqliteParam{"mode", "ro"},
		sqliteParam{"_query_only", "1"},
		sqliteParam{"_busy_timeout", "5000"},
	))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var count int
	if err := db.QueryRow("select count(*) from things").Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func readSQLiteSourceState(t *testing.T, dir string) sqliteSourceState {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	state := sqliteSourceState{}
	for _, entry := range entries {
		if entry.IsDir() {
			t.Fatalf("unexpected directory in sqlite source: %s", entry.Name())
		}
		path := filepath.Join(dir, entry.Name())
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path) // #nosec G304 -- test reads its own temp fixture.
		if err != nil {
			t.Fatal(err)
		}
		state[entry.Name()] = sqliteFileState{
			mode:    info.Mode().Perm(),
			size:    info.Size(),
			modTime: info.ModTime(),
			sum:     sha256.Sum256(data),
		}
	}
	return state
}

func diffSQLiteSourceState(before, after sqliteSourceState) error {
	for name, want := range before {
		got, ok := after[name]
		if !ok {
			return fmt.Errorf("missing source file %s", name)
		}
		if got.mode != want.mode || got.size != want.size || !got.modTime.Equal(want.modTime) || got.sum != want.sum {
			return fmt.Errorf("source file changed: %s", name)
		}
	}
	for name := range after {
		if _, ok := before[name]; !ok {
			return fmt.Errorf("new source file: %s", name)
		}
	}
	return nil
}

func assertNoSQLiteSnapshotSidecars(t *testing.T, path string) {
	t.Helper()
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Stat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("sidecar %s stat err = %v, want not exist", path+suffix, err)
		}
	}
}

func removeSQLiteSnapshotSidecars(t *testing.T, path string) {
	t.Helper()
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
}
