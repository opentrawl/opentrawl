package livearchive

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/proto/trawl/status"
	"github.com/opentrawl/opentrawl/trawlkit/proto/trawl/update"
	"github.com/opentrawl/opentrawl/trawlkit/render"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const syncSchema = `
CREATE TABLE IF NOT EXISTS reader_sync (
 singleton INTEGER PRIMARY KEY CHECK(singleton=1), account TEXT NOT NULL,
 started INTEGER, resume TEXT NOT NULL DEFAULT '', checkpoint TEXT NOT NULL DEFAULT '',
 completed INTEGER, completed_count INTEGER NOT NULL DEFAULT 0, newest INTEGER
);
CREATE TABLE IF NOT EXISTS reader_pages (position TEXT PRIMARY KEY);
`

type syncProgress struct {
	account                    AccountID
	started, completed, newest sql.NullInt64
	count                      uint64
	resume, checkpoint         string
}

func readProgress(ctx context.Context, db *sql.DB) (syncProgress, error) {
	var p syncProgress
	var exists bool
	if err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='reader_sync')").Scan(&exists); err != nil || !exists {
		return p, err
	}
	err := db.QueryRowContext(ctx, `SELECT account,started,completed,newest,completed_count,resume,checkpoint FROM reader_sync`).
		Scan(&p.account, &p.started, &p.completed, &p.newest, &p.count, &p.resume, &p.checkpoint)
	if errors.Is(err, sql.ErrNoRows) {
		return p, nil
	}
	return p, err
}

func (p syncProgress) checkAccount(id AccountID) error {
	if p.account != "" && p.account != id {
		return render.ExternalPluginOperationFailed("This archive belongs to another account. Connect the original account")
	}
	return nil
}

// Update commits one provider page. The host indexes it before asking for
// another. A crash between those steps is recovered by the index change log.
func (r *readerPlugin[ID, Page, Checkpoint]) Update(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*update.TrawlerArchiveUpdateReport, error) {
	db := req.OpenedTrawlerArchiveStore.DB()
	progress, err := readProgress(ctx, db)
	if err != nil {
		return nil, err
	}
	// Only connect can rotate the key. It checks the stored account before
	// saving it. Reuse that binding on continuation pages.
	key := req.BrokeredSecrets[credentialKey]
	site := Client{host: r.Host, http: req.PluginHTTPClient, authorize: r.Credential, key: key}
	account := progress.account
	if !progress.started.Valid {
		site, account, err = r.session(ctx, req, key)
		if err != nil {
			return nil, err
		}
		if err = progress.checkAccount(account); err != nil {
			return nil, err
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err = tx.ExecContext(ctx, syncSchema+recordSchema+string(r.Schema)); err != nil {
		return nil, err
	}
	started := time.Now().UTC().Truncate(time.Second)
	if progress.started.Valid {
		started = time.Unix(progress.started.Int64, 0).UTC()
	}
	position := Position[Page, Checkpoint]{Started: started, Resume: Page(progress.resume), LastCompleted: Checkpoint(progress.checkpoint)}
	changes := &Changes[ID]{ctx: ctx, tx: tx, source: r.ID}
	next, err := r.ReadPage(ctx, site, position, changes)
	if err != nil {
		return nil, err
	}
	if changes.failure != nil {
		return nil, changes.failure
	}
	if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO reader_sync(singleton,account) VALUES(1,?)", account); err != nil {
		return nil, err
	}
	switch {
	case next.page != "":
		inserted, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO reader_pages VALUES(?)", next.page)
		if err != nil {
			return nil, err
		}
		count, err := inserted.RowsAffected()
		if err != nil {
			return nil, err
		}
		if count == 0 {
			return nil, render.ExternalPluginOperationFailed("Repeated page position. Check the source pagination")
		}
		if _, err = tx.ExecContext(ctx, "UPDATE reader_sync SET started=?,resume=?", started.Unix(), next.page); err != nil {
			return nil, err
		}
	case next.checkpoint != "":
		if _, err = tx.ExecContext(ctx, `DELETE FROM reader_pages;
 UPDATE reader_sync SET started=NULL,resume='',checkpoint=?,completed=unixepoch(),
 completed_count=(SELECT count(*) FROM reader_records),newest=(SELECT max(occurred) FROM reader_records)`, next.checkpoint); err != nil {
			return nil, err
		}
	default:
		return nil, render.ExternalPluginOperationFailed("Return the next page or a nonempty completion checkpoint")
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	if req.ReportTrawlerCommandProgress != nil {
		req.ReportTrawlerCommandProgress(trawlkit.Progress{Phase: "page committed", Done: int64(changes.added + changes.changed + changes.removed), Message: string(r.Plural) + " changed"})
	}
	return &update.TrawlerArchiveUpdateReport{
		ArchiveRecordCountAddedByThisUpdate:   &changes.added,
		ArchiveRecordCountUpdatedByThisUpdate: &changes.changed,
		ArchiveRecordCountRemovedByThisUpdate: &changes.removed,
		HasPendingArchivePages:                next.page != "",
	}, nil
}

func (r *readerPlugin[ID, Page, Checkpoint]) Status(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest) (*status.TrawlerStatusResponse, error) {
	archive := &status.TrawlerArchiveStatus{}
	response := &status.TrawlerStatusResponse{TrawlerArchiveStatus: archive}
	if req.OpenedTrawlerArchiveStore == nil {
		return response, nil
	}
	p, err := readProgress(ctx, req.OpenedTrawlerArchiveStore.DB())
	if err != nil {
		return nil, err
	}
	if p.completed.Valid {
		archive.LastSuccessfullyCompletedArchiveUpdateTime = timestamppb.New(time.Unix(p.completed.Int64, 0))
		archive.TrawlerArchiveCanAnswerCurrentCommands = true
	}
	if p.newest.Valid {
		archive.NewestArchivedRecordTime = timestamppb.New(time.Unix(p.newest.Int64, 0))
	}
	name := string(r.Plural)
	if p.count == 1 {
		name = string(r.Singular)
	}
	if p.started.Valid {
		var current uint64
		var newest sql.NullInt64
		if err = req.OpenedTrawlerArchiveStore.DB().QueryRowContext(ctx, "SELECT count(*),max(occurred) FROM reader_records").Scan(&current, &newest); err != nil {
			return nil, err
		}
		archive.TrawlerArchiveCanAnswerCurrentCommands = current > 0 || p.completed.Valid
		archive.ArchivedRecordCountDuringIncompleteSync = &current
		if newest.Valid {
			archive.NewestArchivedRecordTime = timestamppb.New(time.Unix(newest.Int64, 0))
		}
	}
	if r.Coverage != "" {
		name += " (" + r.Coverage + ")"
	}
	archive.ArchiveContentCountsAfterLastSuccessfullyCompletedUpdate = []*status.ArchiveContentCountAfterLastSuccessfullyCompletedUpdate{{
		ArchiveContentKindName: string(r.Plural), ArchiveContentKindDisplayName: name, ArchiveContentCount: p.count,
	}}
	return response, nil
}
