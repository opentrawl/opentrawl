package archive

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit/store"
)

type Store struct {
	store *store.Store
	path  string
}

func Use(ctx context.Context, openedStore *store.Store, path string) (*Store, error) {
	if openedStore == nil {
		return nil, errors.New("archive store is not open")
	}
	if strings.TrimSpace(path) == "" {
		path = openedStore.Path()
	}
	if _, err := openedStore.DB().ExecContext(ctx, schema); err != nil {
		return nil, fmt.Errorf("apply current Notes archive schema: %w", err)
	}
	return &Store{store: openedStore, path: path}, nil
}

func UseExisting(ctx context.Context, openedStore *store.Store, path string) (*Store, error) {
	if openedStore == nil {
		return nil, errors.New("archive store is not open")
	}
	if strings.TrimSpace(path) == "" {
		path = openedStore.Path()
	}
	return &Store{store: openedStore, path: path}, nil
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}
