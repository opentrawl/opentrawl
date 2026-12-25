package shortref

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

const sqliteParameterChunkSize = 900

type SQLiteDB interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type SQLiteIndex struct {
	db SQLiteDB
}

func NewSQLiteIndex(db SQLiteDB) *SQLiteIndex {
	return &SQLiteIndex{db: db}
}

func (i *SQLiteIndex) Lookup(ctx context.Context, alias string) ([]string, error) {
	return i.lookup(ctx, alias)
}

func (i *SQLiteIndex) lookup(ctx context.Context, alias string) ([]string, error) {
	rows, err := i.db.QueryContext(ctx, `
select distinct canonical_ref
from short_refs
where alias = ?
  and tombstoned = 0
order by canonical_ref
`, alias)
	if err != nil {
		return nil, fmt.Errorf("lookup short ref: %w", err)
	}
	defer func() { _ = rows.Close() }()

	fullRefs := make([]string, 0)
	for rows.Next() {
		var fullRef string
		if err := rows.Scan(&fullRef); err != nil {
			return nil, fmt.Errorf("scan short ref lookup: %w", err)
		}
		fullRefs = append(fullRefs, fullRef)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read short ref lookup: %w", err)
	}
	return fullRefs, nil
}

// Aliases returns the display alias for each of fullRefs that has index
// entries. A ref can hold several rows (a shorter prefix plus collision
// extensions); the longest stored alias is the unambiguous display form.
func (i *SQLiteIndex) Aliases(ctx context.Context, fullRefs []string) (map[string]string, error) {
	return i.aliasesChunked(ctx, fullRefs)
}

func (i *SQLiteIndex) aliasesChunked(ctx context.Context, fullRefs []string) (map[string]string, error) {
	if len(fullRefs) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(fullRefs))
	for start := 0; start < len(fullRefs); start += sqliteParameterChunkSize {
		end := start + sqliteParameterChunkSize
		if end > len(fullRefs) {
			end = len(fullRefs)
		}
		aliases, err := i.aliases(ctx, fullRefs[start:end])
		if err != nil {
			return nil, err
		}
		for ref, alias := range aliases {
			out[ref] = alias
		}
	}
	return out, nil
}

func (i *SQLiteIndex) aliases(ctx context.Context, fullRefs []string) (map[string]string, error) {
	if len(fullRefs) == 0 {
		return nil, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(fullRefs)), ",")
	args := make([]any, 0, len(fullRefs))
	for _, ref := range fullRefs {
		args = append(args, ref)
	}
	rows, err := i.db.QueryContext(ctx, `
select canonical_ref, alias
from short_refs
where canonical_ref in (`+placeholders+`)
  and tombstoned = 0
order by canonical_ref, length(alias) desc
`, args...)
	if err != nil {
		return nil, fmt.Errorf("read short ref aliases: %w", err)
	}
	defer func() { _ = rows.Close() }()

	aliases := make(map[string]string, len(fullRefs))
	for rows.Next() {
		var fullRef, alias string
		if err := rows.Scan(&fullRef, &alias); err != nil {
			return nil, fmt.Errorf("scan short ref alias: %w", err)
		}
		if aliases[fullRef] == "" {
			aliases[fullRef] = alias
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read short ref aliases: %w", err)
	}
	return aliases, nil
}
