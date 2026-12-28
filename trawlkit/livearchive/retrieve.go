//go:build cgo && sqlite_fts5

package livearchive

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit"
	"github.com/opentrawl/opentrawl/trawlkit/openrecord"
	"github.com/opentrawl/opentrawl/trawlkit/pluginruntime"
	"github.com/opentrawl/opentrawl/trawlkit/proto/trawl/index"
	"github.com/opentrawl/opentrawl/trawlkit/proto/trawl/open"
	"github.com/opentrawl/opentrawl/trawlkit/proto/trawl/presentation"
	"github.com/opentrawl/opentrawl/trawlkit/proto/trawl/search"
	"github.com/opentrawl/opentrawl/trawlkit/render"
	"github.com/opentrawl/opentrawl/trawlkit/store"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Keep the implementation that requires FTS5 behind the build constraint.
// The public declarations remain visible to go doc without custom build tags.
func serveWithCGOAndSQLiteFTS5(plugin pluginruntime.StandalonePlugin) int {
	return pluginruntime.ServePluginExecutable(plugin)
}

func (r *readerPlugin[ID, Page, Checkpoint]) OpenCanonicalRecord(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest, ref *trawlkit.CanonicalArchiveRecordReference) (*open.OpenRecord, error) {
	var encoded []byte
	var link RecordURL
	err := req.OpenedTrawlerArchiveStore.DB().QueryRowContext(ctx, "SELECT projection,locator FROM reader_records WHERE reference=?", trawlkit.CanonicalArchiveRecordReferenceText(ref)).Scan(&encoded, &link)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, render.NoRecordHasThatLink()
	}
	if err != nil {
		return nil, err
	}
	doc := new(index.IndexedArchiveRecordUpsert)
	if err = proto.Unmarshal(encoded, doc); err != nil {
		return nil, err
	}
	detail := &presentation.TrawlerSpecificCommandDetailPresentation{
		DetailDisplayName: doc.Title, DetailFooterText: string(link),
		Body: &presentation.TrawlerSpecificCommandDetailPresentation_BodyText{BodyText: doc.BodyText},
	}
	if doc.HasOccurredTime {
		at := time.Unix(doc.OccurredUnixSeconds, 0).In(time.FixedZone("", int(doc.UtcOffsetSeconds)))
		detail.DetailSubtitle = at.Format(time.RFC3339)
		if !doc.HasTimeOfDay {
			detail.DetailSubtitle = at.Format(time.DateOnly)
		}
	}
	if r.Detail != nil {
		key, ok := strings.CutPrefix(trawlkit.CanonicalArchiveRecordReferenceText(ref), string(r.ID)+":")
		if !ok {
			return nil, render.NoRecordHasThatLink()
		}
		native, err := r.Detail(ctx, req.OpenedTrawlerArchiveStore.DB(), ID(key))
		if err != nil {
			return nil, err
		}
		if native == nil {
			return nil, render.ExternalPluginOperationFailed("The reader did not return a record detail")
		}
		if native.DetailFooterText == "" {
			native.DetailFooterText = detail.DetailFooterText
		}
		if native.DetailSubtitle == "" {
			native.DetailSubtitle = detail.DetailSubtitle
		}
		detail = native
	}
	record := &open.OpenRecord{
		RecordTrawler: r.RegisteredTrawlerDeclaration().RegisteredTrawler, CanonicalRecordReference: ref,
		TypedOpenedRecord: &open.OpenRecord_TrawlerSpecificOpenedRecordPresentation{
			TrawlerSpecificOpenedRecordPresentation: &open.TrawlerSpecificOpenedRecordPresentation{DetailPresentation: detail},
		},
	}
	return record, openrecord.Validate(record)
}

// Search runs only when the host cannot use its unified index.
func (r *readerPlugin[ID, Page, Checkpoint]) Search(ctx context.Context, req *trawlkit.TrawlerCommandExecutionRequest, q trawlkit.Query) (*search.TrawlerSearchResponse, error) {
	response := new(search.TrawlerSearchResponse)
	if q.PersonFilter.ResolvedPersonFilter() != nil || q.PersonFilter.UnresolvedPersonFilterText() != "" {
		return response, nil
	}
	db := req.OpenedTrawlerArchiveStore.DB()
	const records = " FROM reader_records JOIN reader_search ON row_id=reader_search.rowid WHERE "
	const order = " ORDER BY occurred DESC,reference LIMIT ?"
	var rows *sql.Rows
	var err error
	if q.Text == "" {
		const dates = "(? OR occurred>=?) AND (? OR occurred<?)"
		rows, err = db.QueryContext(ctx, "SELECT reference,title,occurred,substr(body,1,240),count(*) OVER()"+records+dates+order, q.After.IsZero(), q.After.Unix(), q.Before.IsZero(), q.Before.Unix(), q.Limit)
	} else {
		words := store.FTS5QueryFromSearchWords(q.Text)
		if words == "" {
			return response, nil
		}
		// FTS5 cannot evaluate snippet() inside a window query.
		const matching = records + "reader_search MATCH ?1 AND (?2 OR occurred>=?3) AND (?4 OR occurred<?5)"
		snippet := store.FTS5MarkedSearchResultSnippetSQLExpression("reader_search", -1)
		rows, err = db.QueryContext(ctx, "SELECT reference,title,occurred,"+snippet+",(SELECT count(*)"+matching+")"+matching+order, words, q.After.IsZero(), q.After.Unix(), q.Before.IsZero(), q.Before.Unix(), q.Limit)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var ref, title, excerpt string
		var occurred sql.NullInt64
		if err = rows.Scan(&ref, &title, &occurred, &excerpt, &response.TotalSearchMatches); err != nil {
			return nil, err
		}
		display := &search.SearchMatchPresentation{MatchingRecordKindDisplayName: string(r.Singular), MatchingRecordDisplayName: title}
		if occurred.Valid {
			display.MatchingRecordAssociatedTime = &presentation.ArchiveRecordAssociatedTimeForDisplay{
				ArchiveRecordAssociatedTime: &presentation.ArchiveRecordAssociatedTimeForDisplay_ExactTime{ExactTime: timestamppb.New(time.Unix(occurred.Int64, 0))},
			}
		}
		field := trawlkit.NewSearchMatchTextFieldFromFTS5TextRuns("Text", store.ParseFTS5MarkedText(excerpt))
		if field == nil {
			field = trawlkit.NewSearchMatchTextFieldWithoutSearchQueryMatch("Text", excerpt)
		}
		if field != nil {
			display.SearchMatchTextFieldsInDisplayOrder = []*search.SearchMatchTextField{field}
		}
		response.TrawlerSearchMatchesInDisplayOrder = append(response.TrawlerSearchMatchesInDisplayOrder, &search.TrawlerSearchMatch{
			CanonicalRecordReference: trawlkit.NewCanonicalArchiveRecordReference(ref), SearchMatchPresentation: display,
		})
	}
	response.MoreSearchMatchesExist = response.TotalSearchMatches > uint64(len(response.TrawlerSearchMatchesInDisplayOrder))
	return response, rows.Err()
}
