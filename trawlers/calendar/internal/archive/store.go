package archive

import (
	"context"
	"errors"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit/state"
	"github.com/opentrawl/opentrawl/trawlkit/store"
)

const (
	updateSource     = "calendar"
	updateEntity     = "update"
	updateLastUpdate = "last_update_at"
)

type Store struct {
	store *store.Store
}

func Use(ctx context.Context, st *store.Store) (*Store, error) {
	if st == nil {
		return nil, errors.New("archive store is not open")
	}
	if err := ensureCurrentSchema(ctx, st); err != nil {
		return nil, err
	}
	return &Store{store: st}, nil
}

func ensureCurrentSchema(ctx context.Context, st *store.Store) error {
	_, err := st.DB().ExecContext(ctx, schema+state.Schema)
	return err
}

func UseExisting(st *store.Store) (*Store, error) {
	if st == nil {
		return nil, errors.New("archive store is not open")
	}
	return &Store{store: st}, nil
}

func NewRunID() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}
