package livearchive

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/proto/trawl/index"
	"github.com/opentrawl/opentrawl/trawlkit/render"
	"google.golang.org/protobuf/proto"
)

const recordSchema = trawlkit.ArchiveIndexChangesSchema + `
CREATE TABLE IF NOT EXISTS reader_records (
 row_id INTEGER PRIMARY KEY, reference TEXT NOT NULL UNIQUE,
 original BLOB NOT NULL, locator TEXT NOT NULL, projection BLOB NOT NULL, occurred INTEGER
);
CREATE VIRTUAL TABLE IF NOT EXISTS reader_search USING fts5(title, body, metadata);
`

// Changes is valid only inside ReadPage. A failed operation aborts the page,
// even if the caller accidentally ignores the error.
type Changes[ID ~string] struct {
	ctx                     context.Context
	tx                      *sql.Tx
	source                  SourceID
	added, changed, removed uint64
	failure                 error
}

func (c *Changes[ID]) Upsert(record Record[ID]) error {
	if c.failure == nil {
		c.failure = c.save(record)
	}
	return c.failure
}

func (c *Changes[ID]) reference(id ID) (*trawlkit.CanonicalArchiveRecordReference, error) {
	raw := string(id)
	if raw == "" || strings.TrimSpace(raw) != raw || !utf8.ValidString(raw) || strings.ContainsAny(raw, "\x00\r\n") {
		return nil, render.ExternalPluginOperationFailed("Missing or invalid source record ID")
	}
	return trawlkit.NewCanonicalArchiveRecordReference(string(c.source) + ":" + raw), nil
}

func (c *Changes[ID]) save(record Record[ID]) error {
	ref, err := c.reference(record.ID)
	if err != nil {
		return err
	}
	if record.Index == nil || len(record.Original) == 0 {
		return render.ExternalPluginOperationFailed("Supply the original record and a search projection")
	}
	if record.URL != "" {
		locator, err := url.Parse(string(record.URL))
		if err != nil || locator.Scheme != "https" || locator.Hostname() == "" || locator.User != nil || locator.RawQuery != "" || locator.Fragment != "" {
			return render.ExternalPluginOperationFailed("Use a permanent HTTPS link without credentials, query or fragment")
		}
	}
	doc := proto.CloneOf(record.Index)
	if strings.TrimSpace(doc.Title) == "" && strings.TrimSpace(doc.BodyText) == "" {
		return render.ExternalPluginOperationFailed("A searchable record needs a title or text")
	}
	doc.StableRecordReference = ref
	doc.ResolvedRecordReference = ref
	encoded, err := proto.MarshalOptions{Deterministic: true}.Marshal(doc)
	if err != nil {
		return err
	}
	key := trawlkit.CanonicalArchiveRecordReferenceText(ref)
	var unchanged bool
	err = c.tx.QueryRowContext(c.ctx, "SELECT original=? AND locator=? AND projection=? FROM reader_records WHERE reference=?", record.Original, record.URL, encoded, key).Scan(&unchanged)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		c.added++
	case err != nil:
		return err
	case unchanged:
		return nil
	default:
		c.changed++
	}
	if record.Store != nil {
		if err = record.Store(c.ctx, c.tx); err != nil {
			return err
		}
	}
	occurred := sql.NullInt64{Int64: doc.OccurredUnixSeconds, Valid: doc.HasOccurredTime}
	var row int64
	err = c.tx.QueryRowContext(c.ctx, `INSERT INTO reader_records(reference,original,locator,projection,occurred) VALUES(?,?,?,?,?)
 ON CONFLICT(reference) DO UPDATE SET original=excluded.original,locator=excluded.locator,projection=excluded.projection,occurred=excluded.occurred RETURNING row_id`, key, record.Original, record.URL, encoded, occurred).Scan(&row)
	if err != nil {
		return err
	}
	metadata := strings.Join([]string{doc.DisplayContextTitle, doc.MetadataText, strings.Join(doc.ObservedSourceLabels, " ")}, " ")
	if _, err = c.tx.ExecContext(c.ctx, "INSERT OR REPLACE INTO reader_search(rowid,title,body,metadata) VALUES(?,?,?,?)", row, doc.Title, doc.BodyText, metadata); err != nil {
		return err
	}
	return trawlkit.RecordArchiveIndexChange(c.ctx, c.tx, ref, false)
}

// Delete is for an explicit source tombstone. Missing pages or changed
// permissions do not prove a record was deleted.
func (c *Changes[ID]) Delete(id ID, removeNative func(context.Context, *sql.Tx) error) error {
	if c.failure == nil {
		c.failure = c.remove(id, removeNative)
	}
	return c.failure
}

func (c *Changes[ID]) remove(id ID, removeNative func(context.Context, *sql.Tx) error) error {
	ref, err := c.reference(id)
	if err != nil {
		return err
	}
	var row int64
	err = c.tx.QueryRowContext(c.ctx, "DELETE FROM reader_records WHERE reference=? RETURNING row_id", trawlkit.CanonicalArchiveRecordReferenceText(ref)).Scan(&row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if removeNative != nil {
		if err = removeNative(c.ctx, c.tx); err != nil {
			return err
		}
	}
	if _, err = c.tx.ExecContext(c.ctx, "DELETE FROM reader_search WHERE rowid=?", row); err != nil {
		return err
	}
	c.removed++
	return trawlkit.RecordArchiveIndexChange(c.ctx, c.tx, ref, true)
}

func (r *readerPlugin[ID, Page, Checkpoint]) ExportArchiveIndexChanges(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest, cursor string, emit func(*index.ArchiveIndexChangeBatch) error) error {
	db := req.OpenedTrawlerArchiveStore.DB()
	p, err := readProgress(ctx, db)
	if err != nil || p.account == "" {
		return err
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	batch, after, err := trawlkit.ReadArchiveIndexChanges(ctx, tx, cursor)
	if err != nil || batch == nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, "SELECT projection FROM reader_records WHERE reference IN ("+trawlkit.ChangedArchiveReferencesSQL+")", after)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	const targetFrameBytes = 1 << 20
	size := 0
	end := batch.NextOpaqueCursor
	batch.NextOpaqueCursor = ""
	for rows.Next() {
		var encoded []byte
		if err = rows.Scan(&encoded); err != nil {
			return err
		}
		if size > 0 && size+len(encoded) > targetFrameBytes {
			if err = emit(batch); err != nil {
				return err
			}
			batch = &index.ArchiveIndexChangeBatch{}
			size = 0
		}
		doc := new(index.IndexedArchiveRecordUpsert)
		if err = proto.Unmarshal(encoded, doc); err != nil {
			return err
		}
		batch.Upserts = append(batch.Upserts, doc)
		size += len(encoded)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	batch.NextOpaqueCursor = end
	return emit(batch)
}
