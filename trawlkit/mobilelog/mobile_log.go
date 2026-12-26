// Package mobilelog ships one source's immutable protobuf batches. Each writer
// owns two independent contiguous sequences: current changes and history.
package mobilelog

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sync"

	"github.com/opentrawl/opentrawl/trawlkit/proto/trawl/identity"
	"google.golang.org/protobuf/proto"
)

var (
	ErrInvalidPosition    = errors.New("invalid mobile log position or batch identifier")
	ErrSequenceConflict   = errors.New("mobile log position already contains different data")
	ErrMissingPredecessor = errors.New("previous mobile log entry has not arrived")
	writerIDPattern       = regexp.MustCompile("^[0-9a-f]{32}$")
	batchIDPattern        = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$")
)

type Batch interface {
	proto.Message
	GetLogPosition() *identity.MobileLogPosition
	GetClientBatchIdentifier() string
}

type Stream struct {
	WriterID   string
	Historical bool
}

func (s Stream) Valid() bool { return writerIDPattern.MatchString(s.WriterID) }

func (s Stream) entryName(sequence uint64) string {
	return fmt.Sprintf("log-%s-%t-%020d", s.WriterID, s.Historical, sequence)
}

func entryStream(p *identity.MobileLogPosition) Stream {
	return Stream{WriterID: p.GetWriterId(), Historical: p.GetHistorical()}
}

// Never acknowledge a retry of the same sequence with different contents.
// A rename moves a segment from pending to applied, so look in that order.
func readSegment(dir, name string) ([]byte, error) {
	encoded, err := os.ReadFile(filepath.Join(dir, name, "import.pb"))
	if errors.Is(err, os.ErrNotExist) {
		return os.ReadFile(filepath.Join(dir, "applied", name, "import.pb"))
	}
	return encoded, err
}

func segmentExists(dir, name string) (bool, error) {
	_, err := os.Stat(filepath.Join(dir, name, "import.pb"))
	if errors.Is(err, os.ErrNotExist) {
		_, err = os.Stat(filepath.Join(dir, "applied", name, "import.pb"))
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = dir.Close() }()
	return dir.Sync()
}

func writeSegment(path string, encoded []byte) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err = file.Write(encoded); err == nil {
		err = file.Sync()
	}
	return errors.Join(err, file.Close())
}

var appendLock sync.Mutex

// Append publishes a complete segment before replying. The stable filename
// contains the log position, while the response echoes the caller's batch ID.
func Append(dir string, batch Batch) (string, bool, error) {
	p := batch.GetLogPosition()
	stream := entryStream(p)
	id := batch.GetClientBatchIdentifier()
	n := p.GetSequenceNumber()
	if !stream.Valid() || n == 0 || n > math.MaxInt64 || !batchIDPattern.MatchString(id) {
		return "", false, ErrInvalidPosition
	}
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(batch)
	if err != nil {
		return "", false, err
	}
	name := stream.entryName(n)
	appendLock.Lock()
	defer appendLock.Unlock()
	if previous, readErr := readSegment(dir, name); readErr == nil {
		if !bytes.Equal(previous, encoded) {
			return "", false, ErrSequenceConflict
		}
		return id, true, syncDirectory(dir)
	} else if !errors.Is(readErr, os.ErrNotExist) {
		return "", false, readErr
	}
	if n > 1 {
		ok, err := segmentExists(dir, stream.entryName(n-1))
		if err != nil {
			return "", false, err
		}
		if !ok {
			return "", false, ErrMissingPredecessor
		}
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", false, err
	}
	tmp, err := os.MkdirTemp(dir, ".incoming-")
	if err != nil {
		return "", false, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := writeSegment(filepath.Join(tmp, "import.pb"), encoded); err != nil {
		return "", false, err
	}
	if err := syncDirectory(tmp); err != nil {
		return "", false, err
	}
	if err := os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		return "", false, err
	}
	return id, false, syncDirectory(dir)
}

// Before orders positions within a stream irrespective of phone clock changes.
// Explicit local imports have no position and keep their native ordering.
func Before(left, right *identity.MobileLogPosition) bool {
	if left == nil || right == nil {
		return left == nil && right != nil
	}
	if left.Historical != right.Historical {
		return !left.Historical
	}
	if left.WriterId != right.WriterId {
		return left.WriterId < right.WriterId
	}
	return left.SequenceNumber < right.SequenceNumber
}

const appliedTable = `
CREATE TABLE IF NOT EXISTS applied_mobile_logs (
 writer_id TEXT NOT NULL, historical INTEGER NOT NULL, sequence_number INTEGER NOT NULL,
 PRIMARY KEY (writer_id,historical)
) WITHOUT ROWID`

// Advance only inside the same transaction that applies the source mutations.
// A failed batch blocks its successors, never another writer or lane.
func Advance(ctx context.Context, tx *sql.Tx, p *identity.MobileLogPosition) error {
	if p == nil {
		return nil
	}
	if !entryStream(p).Valid() || p.SequenceNumber == 0 || p.SequenceNumber > math.MaxInt64 {
		return ErrInvalidPosition
	}
	if _, err := tx.ExecContext(ctx, appliedTable); err != nil {
		return err
	}
	var result sql.Result
	var err error
	if p.SequenceNumber == 1 {
		result, err = tx.ExecContext(ctx, `INSERT OR IGNORE INTO applied_mobile_logs VALUES (?,?,1)`, p.WriterId, p.Historical)
	} else {
		result, err = tx.ExecContext(ctx, `UPDATE applied_mobile_logs SET sequence_number=? WHERE writer_id=? AND historical=? AND sequence_number=?`, p.SequenceNumber, p.WriterId, p.Historical, p.SequenceNumber-1)
	}
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed != 1 {
		return ErrMissingPredecessor
	}
	return nil
}

type positionReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func AppliedPositions(ctx context.Context, db positionReader) ([]*identity.MobileLogPosition, error) {
	var hasTable bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM sqlite_schema WHERE name='applied_mobile_logs')").Scan(&hasTable); err != nil || !hasTable {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, "SELECT writer_id,historical,sequence_number FROM applied_mobile_logs")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var positions []*identity.MobileLogPosition
	for rows.Next() {
		p := &identity.MobileLogPosition{}
		if err := rows.Scan(&p.WriterId, &p.Historical, &p.SequenceNumber); err != nil {
			return nil, err
		}
		positions = append(positions, p)
	}
	return positions, rows.Err()
}

// ReceivedThrough finds the end of the contiguous on-disk log. Most requests
// need one lookup; a large outstanding backfill takes logarithmic probes.
func (s Stream) ReceivedThrough(dir string, applied uint64) (uint64, error) {
	lo := applied
	step := uint64(1)
	for {
		ok, err := segmentExists(dir, s.entryName(lo+step))
		if err != nil {
			return 0, err
		}
		if !ok {
			break
		}
		lo += step
		step *= 2
	}
	for step > 1 {
		step /= 2
		ok, err := segmentExists(dir, s.entryName(lo+step))
		if err != nil {
			return 0, err
		}
		if ok {
			lo += step
		}
	}
	return lo, nil
}
