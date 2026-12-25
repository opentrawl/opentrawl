package store

import (
	"context"
	"errors"
	"strings"

	ckstore "github.com/opentrawl/opentrawl/trawlkit/store"
)

func (s *Store) CountSearch(ctx context.Context, filter MessageFilter) (int, error) {
	if strings.TrimSpace(filter.Query) == "" {
		if !filter.AllowsFilterOnlySearch() {
			return 0, errors.New("search query required")
		}
		return s.CountMessages(ctx, filter)
	}
	var err error
	filter, err = s.resolveWhoFilter(ctx, filter)
	if err != nil {
		return 0, err
	}
	ftsQuery, err := ckstore.FTS5TermsInTextAndMediaColumns(filter.Query)
	if err != nil {
		return 0, err
	}
	query := `select count(*) from messages_fts f join messages m on m.rowid=f.rowid where messages_fts match ?`
	args := []any{ftsQuery}
	query, args = appendMessageConditions(query, args, filter)
	var total int
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&total); err != nil {
		return 0, err
	}
	return total, nil
}

func (s *Store) CountMessages(ctx context.Context, filter MessageFilter) (int, error) {
	var err error
	filter, err = s.resolveWhoFilter(ctx, filter)
	if err != nil {
		return 0, err
	}
	query, args := appendMessageConditions(`select count(*) from messages m where 1=1`, nil, filter)
	var total int
	if err := s.db.QueryRowContext(ctx, query, args...).Scan(&total); err != nil {
		return 0, err
	}
	return total, nil
}
