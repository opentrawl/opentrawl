package unifiedindex

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// UnifiedIndexChangeOrigin uniquely identifies one live index.db instance so
// derived indexes detect a freshly rebuilt database even if revision numbers repeat.
type UnifiedIndexChangeOrigin string

// UnifiedIndexChangeRevision is a strictly monotonic change sequence number in index.db.
type UnifiedIndexChangeRevision int64

// UnifiedIndexTrawlerChangeState reports the latest incremental and complete-snapshot
// change revisions committed for one trawler inside index.db.
type UnifiedIndexTrawlerChangeState struct {
	TrawlerIdentity              string
	LatestChangeRevision         UnifiedIndexChangeRevision
	LastCompleteSnapshotRevision UnifiedIndexChangeRevision
}

// UnifiedIndexRecordedRecordChange describes one record mutated or deleted in index.db.
type UnifiedIndexRecordedRecordChange struct {
	ChangeRevision           UnifiedIndexChangeRevision
	TrawlerIdentity          string
	CanonicalRecordReference string
	RecordKind               string
	ConversationKey          string
}

// UnifiedIndexSQLQuerier accepts either *sql.DB or *sql.Tx so callers can read
// change metadata and records within the same read-only snapshot transaction.
type UnifiedIndexSQLQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

type recordedArchiveRecordChangeKey struct {
	canonicalRef    string
	recordKind      string
	conversationKey string
}

// ReadUnifiedIndexChangeOrigin returns the stable origin identifier of index.db,
// or empty when the database has not recorded an origin yet.
func ReadUnifiedIndexChangeOrigin(
	ctx context.Context,
	querier UnifiedIndexSQLQuerier,
) (UnifiedIndexChangeOrigin, error) {
	var origin string
	err := querier.QueryRowContext(
		ctx,
		`select value from indexed_archive_metadata where key = 'index_origin'`,
	).Scan(&origin)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read unified index origin: %w", err)
	}
	return UnifiedIndexChangeOrigin(strings.TrimSpace(origin)), nil
}

// ReadUnifiedIndexTrawlerChangeStates reads per-trawler change revisions from index.db.
func ReadUnifiedIndexTrawlerChangeStates(
	ctx context.Context,
	querier UnifiedIndexSQLQuerier,
	trawlerIdentities []string,
) (map[string]UnifiedIndexTrawlerChangeState, error) {
	var exists bool
	if err := querier.QueryRowContext(
		ctx,
		`select exists (select 1 from sqlite_schema where name = 'indexed_trawler_change_state')`,
	).Scan(&exists); err != nil {
		return nil, fmt.Errorf("check trawler change state table: %w", err)
	}
	out := make(map[string]UnifiedIndexTrawlerChangeState, len(trawlerIdentities))
	if !exists {
		return out, nil
	}

	query := `select trawler, latest_change_revision, last_full_snapshot_revision from indexed_trawler_change_state`
	var args []any
	if len(trawlerIdentities) > 0 {
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(trawlerIdentities)), ",")
		query += ` where trawler in (` + placeholders + `)`
		for _, trawlerIdentity := range trawlerIdentities {
			args = append(args, strings.ToLower(strings.TrimSpace(trawlerIdentity)))
		}
	}
	rows, err := querier.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("read trawler change states: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var row UnifiedIndexTrawlerChangeState
		if err := rows.Scan(
			&row.TrawlerIdentity,
			&row.LatestChangeRevision,
			&row.LastCompleteSnapshotRevision,
		); err != nil {
			return nil, fmt.Errorf("scan trawler change state: %w", err)
		}
		out[row.TrawlerIdentity] = row
	}
	return out, rows.Err()
}

// ReadUnifiedIndexRecordChangesAfterRevision returns all incremental record changes
// for one trawler strictly after afterRevision and at or before throughRevision.
func ReadUnifiedIndexRecordChangesAfterRevision(
	ctx context.Context,
	querier UnifiedIndexSQLQuerier,
	trawlerIdentity string,
	afterRevision UnifiedIndexChangeRevision,
	throughRevision UnifiedIndexChangeRevision,
) ([]UnifiedIndexRecordedRecordChange, error) {
	if throughRevision <= afterRevision {
		return nil, nil
	}
	var exists bool
	if err := querier.QueryRowContext(
		ctx,
		`select exists (select 1 from sqlite_schema where name = 'indexed_archive_record_changes')`,
	).Scan(&exists); err != nil {
		return nil, fmt.Errorf("check archive record changes table: %w", err)
	}
	if !exists {
		return nil, nil
	}

	rows, err := querier.QueryContext(ctx, `
select change_revision, trawler, canonical_ref, record_kind, conversation_key
from indexed_archive_record_changes
where trawler = ?
  and change_revision > ?
  and change_revision <= ?
order by change_revision asc
`, strings.ToLower(strings.TrimSpace(trawlerIdentity)), afterRevision, throughRevision)
	if err != nil {
		return nil, fmt.Errorf("read archive record changes for %s: %w", trawlerIdentity, err)
	}
	defer func() { _ = rows.Close() }()

	var changes []UnifiedIndexRecordedRecordChange
	for rows.Next() {
		var row UnifiedIndexRecordedRecordChange
		if err := rows.Scan(
			&row.ChangeRevision,
			&row.TrawlerIdentity,
			&row.CanonicalRecordReference,
			&row.RecordKind,
			&row.ConversationKey,
		); err != nil {
			return nil, fmt.Errorf("scan archive record change for %s: %w", trawlerIdentity, err)
		}
		changes = append(changes, row)
	}
	return changes, rows.Err()
}

func recordCompleteSnapshotChangeInsideTx(ctx context.Context, tx *sql.Tx, trawler string) error {
	if _, err := tx.ExecContext(
		ctx,
		`delete from indexed_archive_record_changes where trawler = ?`,
		trawler,
	); err != nil {
		return fmt.Errorf("clear incremental record changes for %s: %w", trawler, err)
	}
	// Allocate one strictly monotonic revision from the AUTOINCREMENT sequence
	// without leaving a sentinel row behind.
	result, err := tx.ExecContext(
		ctx,
		`insert into indexed_archive_record_changes(trawler, canonical_ref, record_kind, conversation_key) values (?, '', '', '')`,
		trawler,
	)
	if err != nil {
		return fmt.Errorf("allocate snapshot change revision for %s: %w", trawler, err)
	}
	snapshotRevision, err := result.LastInsertId()
	if err != nil {
		return fmt.Errorf("read snapshot change revision for %s: %w", trawler, err)
	}
	if _, err := tx.ExecContext(
		ctx,
		`delete from indexed_archive_record_changes where change_revision = ?`,
		snapshotRevision,
	); err != nil {
		return fmt.Errorf("remove snapshot change revision sentinel for %s: %w", trawler, err)
	}
	if _, err := tx.ExecContext(ctx, `
insert into indexed_trawler_change_state(trawler, latest_change_revision, last_full_snapshot_revision)
values (?, ?, ?)
on conflict(trawler) do update set
  latest_change_revision = excluded.latest_change_revision,
  last_full_snapshot_revision = excluded.last_full_snapshot_revision
`, trawler, snapshotRevision, snapshotRevision); err != nil {
		return fmt.Errorf("update snapshot change state for %s: %w", trawler, err)
	}
	return nil
}

func recordIncrementalRecordChangesInsideTx(
	ctx context.Context,
	tx *sql.Tx,
	trawler string,
	changes []recordedArchiveRecordChangeKey,
) error {
	if len(changes) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, `
insert or replace into indexed_archive_record_changes(trawler, canonical_ref, record_kind, conversation_key)
values (?, ?, ?, ?)
`)
	if err != nil {
		return fmt.Errorf("prepare incremental record change insert for %s: %w", trawler, err)
	}
	defer func() { _ = stmt.Close() }()

	seen := make(map[recordedArchiveRecordChangeKey]struct{}, len(changes))
	var latestRevision int64
	for _, change := range changes {
		if change.canonicalRef == "" {
			continue
		}
		if _, duplicate := seen[change]; duplicate {
			continue
		}
		seen[change] = struct{}{}
		res, execErr := stmt.ExecContext(ctx, trawler, change.canonicalRef, change.recordKind, change.conversationKey)
		if execErr != nil {
			return fmt.Errorf("record incremental archive change %s/%s: %w", trawler, change.canonicalRef, execErr)
		}
		revision, idErr := res.LastInsertId()
		if idErr != nil {
			return fmt.Errorf("read incremental archive change revision for %s: %w", trawler, idErr)
		}
		if revision > latestRevision {
			latestRevision = revision
		}
	}
	if latestRevision == 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
insert into indexed_trawler_change_state(trawler, latest_change_revision, last_full_snapshot_revision)
values (?, ?, 0)
on conflict(trawler) do update set
  latest_change_revision = max(indexed_trawler_change_state.latest_change_revision, excluded.latest_change_revision)
`, trawler, latestRevision); err != nil {
		return fmt.Errorf("update incremental change state for %s: %w", trawler, err)
	}
	return nil
}
