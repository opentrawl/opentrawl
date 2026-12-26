package trawlkit

import (
	"context"
	"database/sql"
	"strconv"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit/mobilelog"
	indexcontract "github.com/opentrawl/opentrawl/trawlkit/proto/trawl/index"
)

// Keep just the last change per reference. Replacing a row allocates a new
// revision, so any lagging index can catch up from the current source rows.
// A rebuilt archive gets its own origin even if the revision number matches.
const ArchiveIndexOriginSchema = `
CREATE TABLE IF NOT EXISTS archive_index_origin AS SELECT hex(randomblob(16)) AS identifier;
`

const ArchiveIndexChangesSchema = ArchiveIndexOriginSchema + `
CREATE TABLE IF NOT EXISTS archive_index_changes (
  revision INTEGER PRIMARY KEY,
  reference TEXT NOT NULL UNIQUE,
  deleted INTEGER NOT NULL
);
`

type ArchiveIndexRevision int64

func RecordArchiveIndexChange(ctx context.Context, tx *sql.Tx, reference *CanonicalArchiveRecordReference, deleted bool) error {
	_, err := tx.ExecContext(ctx, "INSERT OR REPLACE INTO archive_index_changes(reference, deleted) VALUES(?, ?)", CanonicalArchiveRecordReferenceText(reference), deleted)
	return err
}

// ChangedArchiveReferencesSQL selects live keys after the supplied revision.
// Use it only for incremental reads in the same transaction as the cursor.
const ChangedArchiveReferencesSQL = "SELECT reference FROM archive_index_changes WHERE revision > ? AND deleted = 0"

// StartArchiveIndexBatch reads both source revisions and log positions in
// the same snapshot as the documents. A batch that repeats a source fact
// still advances delivery even when there are no document changes.
func StartArchiveIndexBatch(ctx context.Context, tx *sql.Tx, cursor string, revision ArchiveIndexRevision) (*indexcontract.ArchiveIndexChangeBatch, ArchiveIndexRevision, error) {
	var origin string
	if err := tx.QueryRowContext(ctx, "SELECT identifier FROM archive_index_origin").Scan(&origin); err != nil {
		return nil, 0, err
	}
	heads, err := mobilelog.AppliedPositions(ctx, tx)
	if err != nil {
		return nil, 0, err
	}
	var total uint64
	for _, p := range heads {
		total += p.SequenceNumber
	}
	next := origin + ":" + strconv.FormatInt(int64(revision), 10) + ":" + strconv.FormatUint(total, 10)
	if cursor == next {
		return nil, revision, nil
	}
	batch := &indexcontract.ArchiveIndexChangeBatch{NextOpaqueCursor: next, AppliedMobileLogPositions: heads}
	previousOrigin, rest, _ := strings.Cut(cursor, ":")
	number, _, _ := strings.Cut(rest, ":")
	previous, err := strconv.ParseInt(number, 10, 64)
	if previousOrigin != origin || err != nil || previous < 0 || previous > int64(revision) {
		batch.CompleteSnapshotReplacement = true
		return batch, 0, nil
	}
	return batch, ArchiveIndexRevision(previous), nil
}

func ReadArchiveIndexChanges(ctx context.Context, tx *sql.Tx, cursor string) (*indexcontract.ArchiveIndexChangeBatch, ArchiveIndexRevision, error) {
	var revision ArchiveIndexRevision
	if err := tx.QueryRowContext(ctx, "SELECT coalesce(max(revision),0) FROM archive_index_changes").Scan(&revision); err != nil {
		return nil, 0, err
	}
	batch, previous, err := StartArchiveIndexBatch(ctx, tx, cursor, revision)
	if err != nil || batch == nil || batch.CompleteSnapshotReplacement {
		return batch, previous, err
	}
	rows, err := tx.QueryContext(ctx, "SELECT reference FROM archive_index_changes WHERE revision > ? AND deleted = 1", previous)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var reference string
		if err := rows.Scan(&reference); err != nil {
			return nil, 0, err
		}
		batch.DeletedRecordReferences = append(batch.DeletedRecordReferences, NewCanonicalArchiveRecordReference(reference))
	}
	return batch, ArchiveIndexRevision(previous), rows.Err()
}

// ReadAppliedArchiveImportNames lets retained log discovery skip committed
// segments with one query, including during an interrupted archive rebuild.
func ReadAppliedArchiveImportNames(rows *sql.Rows, queryErr error) (map[string]bool, error) {
	if queryErr != nil {
		return nil, queryErr
	}
	defer func() { _ = rows.Close() }()
	applied := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		applied[name] = true
	}
	return applied, rows.Err()
}
