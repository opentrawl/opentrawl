package archive

import (
	"context"
	"fmt"

	"github.com/opentrawl/opentrawl/trawlkit/store"
)

type Store struct {
	store *store.Store
}

func Use(ctx context.Context, openedStore *store.Store) (*Store, error) {
	if _, err := openedStore.DB().ExecContext(ctx, schema); err != nil {
		return nil, fmt.Errorf("apply current Notes archive schema: %w", err)
	}
	return UseExisting(openedStore), nil
}

func UseExisting(openedStore *store.Store) *Store {
	return &Store{store: openedStore}
}
