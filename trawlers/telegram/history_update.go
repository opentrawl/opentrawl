package telegram

import (
	"context"
	"time"

	"github.com/opentrawl/opentrawl/trawlers/telegram/internal/historystate"
	"github.com/opentrawl/opentrawl/trawlers/telegram/internal/store"
	"github.com/opentrawl/opentrawl/trawlers/telegram/internal/telegramdesktop"
	postboxpkg "github.com/opentrawl/opentrawl/trawlers/telegram/internal/telegramdesktop/postbox"
)

func (c *Crawler) updateFullTelegramHistory(ctx context.Context, r *runtime, st *store.Store, sourcePath string, progress telegramdesktop.ProgressReporter) (store.UpdateStats, error) {
	state, err := historystate.LoadTelegramHistoryState(st.Path())
	if err != nil {
		return store.UpdateStats{}, err
	}
	// A durable public opt-in can only be written after an initial download
	// completes. If its restart checkpoint was removed, the archive itself is
	// still sufficient for incremental acquisition.
	if c.cfg.FullHistory {
		state.Complete = true
	}
	if progress != nil {
		_ = progress.Report(0, "preparing the existing Telegram archive")
	}
	existingChats, err := st.ListChats(ctx, -1, false)
	if err != nil {
		return store.UpdateStats{}, err
	}
	chatLatest := make(map[string]time.Time, len(existingChats))
	for _, chat := range existingChats {
		chatLatest[chat.JID] = chat.LastMessageAt
	}
	contactsByJID, err := st.ContactsByJID(ctx)
	if err != nil {
		return store.UpdateStats{}, err
	}
	if progress != nil {
		_ = progress.Report(0, "connecting to Telegram for older messages")
	}
	sources, err := postboxpkg.DiscoverSources(sourcePath)
	if err != nil {
		return store.UpdateStats{}, err
	}
	multiAccount := len(sources) > 1
	completed := state.CompletedDialogSet()
	var total store.UpdateStats
	err = telegramdesktop.DownloadPostboxMessageHistory(ctx, sources, multiAccount, telegramdesktop.PostboxHistoryOptions{
		HTTPClient:       r.req.PluginHTTPClient,
		CompletedDialogs: completed,
		ResumeOffsets:    state.DialogOffsets,
		MessageExists:    st.MessageExists,
		Incremental:      state.Complete,
		Progress:         progress,
		DialogBatch: func(checkpoint telegramdesktop.CloudHistoryCheckpoint, result telegramdesktop.ImportResult) error {
			if err := telegramdesktop.KeepArchivedDetails(ctx, st, contactsByJID, &result); err != nil {
				return err
			}
			for _, message := range result.Messages {
				if message.Timestamp.After(chatLatest[message.ChatJID]) {
					chatLatest[message.ChatJID] = message.Timestamp
				}
			}
			for index := range result.Chats {
				result.Chats[index].LastMessageAt = chatLatest[result.Chats[index].JID]
			}
			if len(result.Messages) > 0 || !state.Complete {
				counts, err := storeImportResult(ctx, st, &result, "")
				if err != nil {
					return err
				}
				total.Added += counts.Added
				total.Updated += counts.Updated
				total.Removed += counts.Removed
			}
			state.RecordHistoryBatch(completed, checkpoint.Dialog, checkpoint.OldestMessageID, checkpoint.Complete)
			if err := historystate.SaveTelegramHistoryState(st.Path(), state); err != nil {
				return err
			}
			return nil
		},
	})
	if err != nil {
		return total, err
	}
	if err := ctx.Err(); err != nil {
		return total, err
	}
	state.Complete = true
	state.DialogOffsets = nil
	if err := historystate.SaveTelegramHistoryState(st.Path(), state); err != nil {
		return total, err
	}
	if !c.cfg.FullHistory {
		c.cfg.FullHistory = true
		if err := writeTelegramConfig(r.configPath, c.cfg); err != nil {
			return total, err
		}
	}
	return total, nil
}
