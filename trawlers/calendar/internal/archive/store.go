package archive

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit/state"
	"github.com/opentrawl/opentrawl/trawlkit/store"
)

const (
	updateSource         = "calendar"
	updateEntity         = "update"
	updateStatus         = "status"
	updateRunID          = "run_id"
	updateLastUpdate     = "last_update_at"
	updateSourceModified = "source_modified_at"
	completeState        = "complete"
)

type Store struct {
	store *store.Store
	path  string
}

func Use(ctx context.Context, st *store.Store, path string) (*Store, error) {
	if st == nil {
		return nil, errors.New("archive store is not open")
	}
	if strings.TrimSpace(path) == "" {
		path = st.Path()
	}
	if err := ensureCurrentSchema(ctx, st); err != nil {
		return nil, err
	}
	return &Store{store: st, path: path}, nil
}

func ensureCurrentSchema(ctx context.Context, st *store.Store) error {
	_, err := st.DB().ExecContext(ctx, schema+state.Schema)
	return err
}

func UseExisting(ctx context.Context, st *store.Store, path string) (*Store, error) {
	if st == nil {
		return nil, errors.New("archive store is not open")
	}
	if strings.TrimSpace(path) == "" {
		path = st.Path()
	}
	return &Store{store: st, path: path}, nil
}

func NewRunID() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}
