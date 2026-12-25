package telegramdesktop

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlers/telegram/internal/store"
	postboxpkg "github.com/opentrawl/opentrawl/trawlers/telegram/internal/telegramdesktop/postbox"
)

type ImportOptions struct {
	HTTPClient              *http.Client
	Path                    string
	DialogsLimit            int
	MessagesLimit           int
	ChatID                  string
	FetchMedia              bool
	Progress                ProgressReporter
	ExistingMediaSourcePath string
	ExistingMediaRefs       []ExistingMediaRef
}

type ProgressReporter interface {
	Report(done int64, message string) error
}

type ExistingMediaRef struct {
	SourcePK   int64
	MediaType  string
	MediaTitle string
	MediaPath  string
	MediaSize  int64
}

type ImportResult struct {
	Stats        store.ImportStats
	Contacts     []store.Contact
	Chats        []store.Chat
	Participants []store.GroupParticipant
	Messages     []store.Message
}

func Import(ctx context.Context, opts ImportOptions, dbPath string) (ImportResult, error) {
	source := resolveImportSource(ctx, strings.TrimSpace(opts.Path))
	if source.unavailable != nil {
		return ImportResult{}, source.unavailable
	}
	var mediaTempDir string
	if opts.FetchMedia {
		var err error
		mediaTempDir, err = os.MkdirTemp("", "telegram-telegram-media-*")
		if err != nil {
			return ImportResult{}, err
		}
		defer func() { _ = os.RemoveAll(mediaTempDir) }()
	}
	result, err := importPostboxGo(ctx, source.path, opts, dbPath, mediaTempDir)
	if err != nil {
		return ImportResult{}, err
	}
	archiveDir := mediaArchiveDir(dbPath)
	if err := copyImportedMedia(result.Messages, archiveDir, &result.Stats); err != nil {
		return ImportResult{}, err
	}
	return result, nil
}

func importPostboxGo(ctx context.Context, sourcePath string, opts ImportOptions, dbPath, mediaTempDir string) (ImportResult, error) {
	started := time.Now().UTC()
	sources, err := postboxpkg.DiscoverSources(sourcePath)
	if err != nil {
		return ImportResult{}, err
	}
	if len(sources) == 0 {
		return ImportResult{}, errors.New("no Telegram for macOS Postbox account databases found")
	}
	multiAccount := len(sources) > 1
	allPeers := make(map[string]string)
	allContacts := make(map[string]store.Contact)
	byIdentity := make(map[string]postboxpkg.MessageRecord)
	for _, source := range sources {
		key, err := postboxpkg.ReadTempKey(source.KeyPath, postboxpkg.DefaultPasscodes)
		if err != nil {
			return ImportResult{}, fmt.Errorf("read postbox tempkey %s: %w", source.KeyPath, err)
		}
		records, err := postboxpkg.ReadSourceRecordsWithOptions(ctx, source, key, multiAccount, postboxpkg.ReadOptions{
			DialogsLimit:  opts.DialogsLimit,
			MessagesLimit: opts.MessagesLimit,
			ChatID:        opts.ChatID,
		})
		if err != nil {
			return ImportResult{}, fmt.Errorf("read postbox records %s: %w", source.DBPath, err)
		}
		for id, display := range records.Peers {
			allPeers[id] = display
		}
		for _, contact := range records.Contacts {
			allContacts[contact.ID] = store.Contact{
				JID:       contact.ID,
				PeerType:  contact.PeerType,
				Phone:     contact.Phone,
				FullName:  contact.FullName,
				FirstName: contact.FirstName,
				LastName:  contact.LastName,
				Username:  contact.Username,
			}
		}
		for _, msg := range records.Messages {
			byIdentity[postboxMessageIdentity(msg)] = msg
		}
	}
	messages := make([]postboxpkg.MessageRecord, 0, len(byIdentity))
	for _, msg := range byIdentity {
		messages = append(messages, msg)
	}
	messages = filterPostboxChat(messages, opts.ChatID)
	if opts.ChatID != "" && len(messages) == 0 {
		return ImportResult{}, fmt.Errorf("could not find conversation in Postbox cache: %s", opts.ChatID)
	}
	messages = applyPostboxLimits(messages, opts.DialogsLimit, opts.MessagesLimit)
	sharePostboxResourceMedia(messages)
	if applyPostboxExistingMediaRefs(messages, opts, sourcePath) > 0 {
		sharePostboxResourceMedia(messages)
	}
	remoteMedia := postboxRemoteMediaStats{Downloaded: 0, Missing: 0}
	if opts.FetchMedia {
		remoteMedia = downloadPostboxRemoteMedia(ctx, messages, sources, mediaTempDir, opts.HTTPClient, opts.Progress)
	}
	sharePostboxResourceMedia(messages)
	clearPostboxPlaceholderMedia(messages)
	postboxpkg.AttachMessageMetadata(messages)

	contacts := make([]store.Contact, 0, len(allContacts))
	if opts.ChatID != "" {
		contacts = filterPostboxContactsForMessages(allContacts, messages)
	} else {
		for _, contact := range allContacts {
			contacts = append(contacts, contact)
		}
	}
	sort.Slice(contacts, func(i, j int) bool {
		return contacts[i].JID < contacts[j].JID
	})

	result := ImportResult{Contacts: contacts}
	chats := make(map[string]*store.Chat)
	for _, msg := range messages {
		if msg.MediaType != "" {
			result.Stats.MediaMessages++
		}
		result.Messages = append(result.Messages, store.Message{
			SourcePK:      msg.SourcePK,
			ChatJID:       msg.ChatID,
			ChatName:      msg.ChatName,
			MessageID:     msg.MessageID,
			SenderJID:     msg.SenderID,
			SenderName:    msg.SenderName,
			Timestamp:     parseTime(msg.Timestamp),
			FromMe:        msg.FromMe,
			Text:          msg.Text,
			MessageType:   msg.MessageType,
			MediaType:     msg.MediaType,
			MediaTitle:    msg.MediaTitle,
			MediaPath:     msg.MediaPath,
			MediaSize:     msg.MediaSize,
			MetadataType:  msg.MetadataType,
			MetadataTitle: msg.MetadataTitle,
			MetadataURL:   msg.MetadataURL,
			MetadataJSON:  msg.MetadataJSON,
			Pinned:        msg.Pinned,
		})
		chat := chats[msg.ChatID]
		if chat == nil {
			chat = &store.Chat{
				JID:           msg.ChatID,
				Kind:          msg.ChatKind,
				Name:          firstNonEmpty(msg.ChatName, allPeers[msg.ChatID]),
				LastMessageAt: parseTime(msg.Timestamp),
			}
			chats[msg.ChatID] = chat
		}
		if ts := parseTime(msg.Timestamp); ts.After(chat.LastMessageAt) {
			chat.LastMessageAt = ts
		}
	}
	for _, chat := range chats {
		result.Chats = append(result.Chats, *chat)
	}
	sort.Slice(result.Chats, func(i, j int) bool {
		return result.Chats[i].LastMessageAt.After(result.Chats[j].LastMessageAt)
	})
	result.Participants = groupParticipantsFromMessages(result.Chats, result.Contacts, result.Messages)
	finished := time.Now().UTC()
	result.Stats.SourcePath = sourcePath
	result.Stats.Chats = len(result.Chats)
	result.Stats.Messages = len(result.Messages)
	result.Stats.RemoteMediaCandidates = remoteMedia.Candidates
	result.Stats.RemoteMediaAttempted = remoteMedia.Attempted
	result.Stats.RemoteMediaDownloads = remoteMedia.Downloaded
	result.Stats.RemoteMediaMissing = remoteMedia.Missing
	result.Stats.RemoteMediaUnavailable = remoteMedia.Unavailable
	result.Stats.RemoteMediaTimeouts = remoteMedia.Timeouts
	result.Stats.RemoteMediaErrors = remoteMedia.Errors
	result.Stats.StartedAt = started
	result.Stats.FinishedAt = finished
	return result, nil
}

func postboxMessageIdentity(msg postboxpkg.MessageRecord) string {
	return strings.Join([]string{msg.AccountID, msg.ChatID, msg.MessageID}, "\x00")
}

func filterPostboxChat(messages []postboxpkg.MessageRecord, chatID string) []postboxpkg.MessageRecord {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" {
		return messages
	}
	out := make([]postboxpkg.MessageRecord, 0, len(messages))
	for _, msg := range messages {
		if msg.ChatID == chatID || strconv.FormatInt(msg.RawChatID, 10) == chatID {
			out = append(out, msg)
		}
	}
	return out
}

func applyPostboxLimits(messages []postboxpkg.MessageRecord, dialogsLimit, messagesLimit int) []postboxpkg.MessageRecord {
	byChat := make(map[string][]postboxpkg.MessageRecord)
	for _, msg := range messages {
		byChat[msg.ChatID] = append(byChat[msg.ChatID], msg)
	}
	type rankedChat struct {
		chatID string
		rows   []postboxpkg.MessageRecord
		maxTS  int64
	}
	ranked := make([]rankedChat, 0, len(byChat))
	for chatID, rows := range byChat {
		var maxTS int64
		for _, row := range rows {
			if row.TS > maxTS {
				maxTS = row.TS
			}
		}
		ranked = append(ranked, rankedChat{chatID: chatID, rows: rows, maxTS: maxTS})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].maxTS == ranked[j].maxTS {
			return ranked[i].chatID < ranked[j].chatID
		}
		return ranked[i].maxTS > ranked[j].maxTS
	})
	if dialogsLimit > 0 && dialogsLimit < len(ranked) {
		ranked = ranked[:dialogsLimit]
	}
	var out []postboxpkg.MessageRecord
	for _, chat := range ranked {
		rows := append([]postboxpkg.MessageRecord(nil), chat.rows...)
		sortPostboxMessages(rows)
		if messagesLimit > 0 && messagesLimit < len(rows) {
			rows = rows[len(rows)-messagesLimit:]
		}
		out = append(out, rows...)
	}
	sortPostboxMessages(out)
	return out
}

func sortPostboxMessages(messages []postboxpkg.MessageRecord) {
	sort.Slice(messages, func(i, j int) bool {
		if messages[i].TS == messages[j].TS {
			return messages[i].SourcePK < messages[j].SourcePK
		}
		return messages[i].TS < messages[j].TS
	})
}

func filterPostboxContactsForMessages(contacts map[string]store.Contact, messages []postboxpkg.MessageRecord) []store.Contact {
	peerIDs := make(map[string]struct{})
	for _, msg := range messages {
		if msg.ChatID != "" {
			peerIDs[msg.ChatID] = struct{}{}
		}
		if msg.SenderID != "" {
			peerIDs[msg.SenderID] = struct{}{}
		}
	}
	out := make([]store.Contact, 0, len(peerIDs))
	for id := range peerIDs {
		if contact, ok := contacts[id]; ok {
			out = append(out, contact)
		}
	}
	return out
}

func groupParticipantsFromMessages(chats []store.Chat, contacts []store.Contact, messages []store.Message) []store.GroupParticipant {
	groupChats := map[string]struct{}{}
	for _, chat := range chats {
		switch strings.TrimSpace(chat.Kind) {
		case "group", "channel":
			if strings.TrimSpace(chat.JID) != "" {
				groupChats[chat.JID] = struct{}{}
			}
		}
	}
	if len(groupChats) == 0 {
		return nil
	}
	contactsByID := make(map[string]store.Contact, len(contacts))
	for _, contact := range contacts {
		if strings.TrimSpace(contact.JID) != "" {
			contactsByID[contact.JID] = contact
		}
	}
	byKey := map[string]store.GroupParticipant{}
	for _, message := range messages {
		if _, ok := groupChats[message.ChatJID]; !ok {
			continue
		}
		if strings.TrimSpace(message.SenderJID) == "" || message.SenderJID == message.ChatJID {
			continue
		}
		contact := contactsByID[message.SenderJID]
		participant := store.GroupParticipant{
			GroupJID:    message.ChatJID,
			UserJID:     message.SenderJID,
			ContactName: firstNonEmpty(store.ContactDisplayName(contact), message.SenderName),
			FirstName:   contact.FirstName,
		}
		key := participant.GroupJID + "\x00" + participant.UserJID
		current := byKey[key]
		if current.ContactName == "" {
			current.ContactName = participant.ContactName
		}
		if current.FirstName == "" {
			current.FirstName = participant.FirstName
		}
		current.GroupJID = participant.GroupJID
		current.UserJID = participant.UserJID
		byKey[key] = current
	}
	out := make([]store.GroupParticipant, 0, len(byKey))
	for _, participant := range byKey {
		out = append(out, participant)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].GroupJID != out[j].GroupJID {
			return out[i].GroupJID < out[j].GroupJID
		}
		return out[i].UserJID < out[j].UserJID
	})
	return out
}

func applyPostboxExistingMediaRefs(messages []postboxpkg.MessageRecord, opts ImportOptions, sourcePath string) int {
	if !opts.FetchMedia || len(opts.ExistingMediaRefs) == 0 || !sameImportSourcePath(opts.ExistingMediaSourcePath, sourcePath) {
		return 0
	}
	refs := make(map[int64]ExistingMediaRef, len(opts.ExistingMediaRefs))
	for _, ref := range opts.ExistingMediaRefs {
		if strings.TrimSpace(ref.MediaPath) != "" {
			refs[ref.SourcePK] = ref
		}
	}
	restored := 0
	for i := range messages {
		if messages[i].MediaPath != "" {
			continue
		}
		ref, ok := refs[messages[i].SourcePK]
		if !ok || strings.TrimSpace(ref.MediaPath) == "" {
			continue
		}
		messages[i].MediaPath = ref.MediaPath
		messages[i].MediaSize = ref.MediaSize
		if messages[i].MediaType == "" {
			messages[i].MediaType = ref.MediaType
		}
		if messages[i].MediaTitle == "" {
			messages[i].MediaTitle = ref.MediaTitle
		}
		restored++
	}
	return restored
}

type postboxRemoteMediaStats struct {
	Candidates  int
	Attempted   int
	Downloaded  int
	Missing     int
	Unavailable int
	Timeouts    int
	Errors      int
}

func postboxHasRemoteMediaIdentity(msg postboxpkg.MessageRecord) bool {
	return len(postboxMessageResourceIDs(msg)) > 0 || len(msg.ReferencedMediaIDs) > 0
}

func postboxMessageResourceIDs(msg postboxpkg.MessageRecord) []string {
	var ids []string
	seen := make(map[string]struct{})
	for _, item := range msg.EmbeddedMedia {
		for _, id := range postboxpkg.MediaResourceIDs(item) {
			if _, ok := seen[id]; !ok {
				ids = append(ids, id)
				seen[id] = struct{}{}
			}
		}
	}
	return ids
}

type postboxCloudKey struct {
	PeerID    int64
	MessageID int
}

func postboxCloudMediaKey(msg postboxpkg.MessageRecord) *postboxCloudKey {
	parts := strings.SplitN(msg.MessageID, ":", 2)
	if len(parts) != 2 || parts[0] != "0" {
		return nil
	}
	messageID64, err := strconv.ParseInt(parts[1], 10, strconv.IntSize)
	if err != nil || messageID64 <= 0 {
		return nil
	}
	peerID, ok := postboxpkg.PostboxPeerToTelegramID(msg.RawChatID)
	if !ok {
		return nil
	}
	return &postboxCloudKey{PeerID: peerID, MessageID: int(messageID64)}
}

func sharePostboxResourceMedia(messages []postboxpkg.MessageRecord) {
	known := make(map[string]ExistingMediaRef)
	for _, msg := range messages {
		if msg.MediaPath == "" {
			continue
		}
		for _, resourceID := range postboxMessageResourceIDs(msg) {
			previous, ok := known[resourceID]
			if !ok || msg.MediaSize > previous.MediaSize {
				known[resourceID] = ExistingMediaRef{MediaPath: msg.MediaPath, MediaSize: msg.MediaSize}
			}
		}
	}
	for i := range messages {
		if messages[i].MediaPath != "" || messages[i].MediaType == "" {
			continue
		}
		var best ExistingMediaRef
		for _, resourceID := range postboxMessageResourceIDs(messages[i]) {
			ref, ok := known[resourceID]
			if ok && ref.MediaSize > best.MediaSize {
				best = ref
			}
		}
		if best.MediaPath == "" {
			continue
		}
		messages[i].MediaPath = best.MediaPath
		messages[i].MediaSize = best.MediaSize
	}
}

func clearPostboxPlaceholderMedia(messages []postboxpkg.MessageRecord) {
	for i := range messages {
		if messages[i].MediaPath != "" || (messages[i].MediaType != "web_page" && messages[i].MediaType != "media") {
			continue
		}
		messages[i].MediaType = ""
		messages[i].MediaTitle = ""
		messages[i].MediaSize = 0
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

type importSource struct {
	path        string
	product     sourceProduct
	explicit    bool
	unavailable error
}

type sourceProduct string

const (
	sourceProductNative sourceProduct = "telegram-macos"
)

// SourceUnavailableError means Telegram for macOS has no usable local store.
// It intentionally does not include a local filesystem path.
type SourceUnavailableError struct {
	Product       string
	State         string
	AccessRefused bool
}

func (e *SourceUnavailableError) Error() string {
	return "Telegram for macOS local data store is " + e.State
}

// Is reports a refusal by macOS as fs.ErrPermission, so that the output
// library can say so.
func (e *SourceUnavailableError) Is(target error) bool {
	return target == fs.ErrPermission && e.AccessRefused
}

func resolveImportSource(ctx context.Context, path string) importSource {
	return resolveImportSourcePath(ctx, path, DefaultPostboxPath())
}

func resolveImportSourcePath(ctx context.Context, path, defaultPostbox string) importSource {
	explicit := path != ""
	if !explicit {
		path = defaultPostbox
	} else if LooksLikePostbox(path) {
		return importSource{path: path, product: sourceProductNative, explicit: true}
	}
	report := probePath(ctx, path)
	return importSource{
		path:        path,
		product:     sourceProductNative,
		explicit:    explicit,
		unavailable: nativeSourceUnavailable(report),
	}
}

func nativeSourceUnavailable(report Report) error {
	if report.Exists && report.Accessible && report.Error == "" && report.Store == "telegram-macos-postbox" {
		return nil
	}
	state := "unreadable"
	if !report.accessRefused && (!report.Exists || report.Store == "empty") {
		state = "missing"
	}
	return &SourceUnavailableError{Product: string(sourceProductNative), State: state, AccessRefused: report.accessRefused}
}

func sameImportSourcePath(left, right string) bool {
	left = strings.TrimSpace(left)
	right = strings.TrimSpace(right)
	if left == "" || right == "" {
		return false
	}
	leftAbs, err := filepath.Abs(filepath.Clean(left))
	if err != nil {
		return false
	}
	rightAbs, err := filepath.Abs(filepath.Clean(right))
	if err != nil {
		return false
	}
	return leftAbs == rightAbs
}

func mediaArchiveDir(dbPath string) string {
	return filepath.Join(filepath.Dir(dbPath), "media")
}

func copyImportedMedia(messages []store.Message, archiveDir string, stats *store.ImportStats) error {
	type archivedMedia struct {
		path string
		size int64
	}
	copiedSources := make(map[string]archivedMedia)
	archivedFiles := make(map[string]int64)
	for i := range messages {
		sourcePath := strings.TrimSpace(messages[i].MediaPath)
		if sourcePath == "" {
			continue
		}
		archived, ok := copiedSources[sourcePath]
		if !ok {
			archivedPath, size, alreadyArchived, err := existingArchivedMedia(sourcePath, archiveDir)
			if err != nil {
				return err
			}
			if !alreadyArchived {
				archivedPath, size, err = copyMediaFile(sourcePath, archiveDir)
			}
			if err != nil {
				if isMediaSourceUnavailable(err) {
					copiedSources[sourcePath] = archivedMedia{}
					messages[i].MediaPath = ""
					messages[i].MediaSize = 0
					continue
				}
				return err
			}
			archived = archivedMedia{path: archivedPath, size: size}
			copiedSources[sourcePath] = archived
		}
		messages[i].MediaPath = archived.path
		messages[i].MediaSize = archived.size
		if archived.path == "" {
			continue
		}
		if _, ok := archivedFiles[archived.path]; !ok {
			archivedFiles[archived.path] = archived.size
		}
	}
	if stats != nil {
		for _, size := range archivedFiles {
			stats.MediaFiles++
			stats.MediaBytes += size
		}
	}
	return nil
}

func existingArchivedMedia(sourcePath, archiveDir string) (string, int64, bool, error) {
	sourceAbs, err := filepath.Abs(filepath.Clean(sourcePath))
	if err != nil {
		return "", 0, false, fmt.Errorf("resolve media source: %w", err)
	}
	archiveAbs, err := filepath.Abs(filepath.Clean(archiveDir))
	if err != nil {
		return "", 0, false, fmt.Errorf("resolve media archive: %w", err)
	}
	rel, err := filepath.Rel(archiveAbs, sourceAbs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || filepath.IsAbs(rel) {
		return "", 0, false, nil
	}
	info, err := os.Stat(sourceAbs)
	if err != nil {
		return "", 0, false, nil
	}
	if info.IsDir() {
		return "", 0, false, mediaSourceUnavailableError{path: sourcePath, err: errors.New("is a directory")}
	}
	return sourceAbs, info.Size(), true, nil
}

type mediaSourceUnavailableError struct {
	path string
	err  error
}

func (e mediaSourceUnavailableError) Error() string {
	return fmt.Sprintf("read media %s: %v", e.path, e.err)
}

func (e mediaSourceUnavailableError) Unwrap() error {
	return e.err
}

func isMediaSourceUnavailable(err error) bool {
	var sourceErr mediaSourceUnavailableError
	return errors.As(err, &sourceErr)
}

// copyMediaFile archives a file under the digest of its content. A file that is
// already there is only read, because every update sees Telegram's whole cache.
func copyMediaFile(sourcePath, archiveDir string) (string, int64, error) {
	source, err := os.Open(sourcePath)
	if err != nil {
		return "", 0, mediaSourceUnavailableError{path: sourcePath, err: err}
	}
	defer func() { _ = source.Close() }()

	hash := sha256.New()
	size, err := io.Copy(hash, source)
	if err != nil {
		return "", 0, fmt.Errorf("read media %s: %w", sourcePath, err)
	}
	digest := fmt.Sprintf("%x", hash.Sum(nil))
	finalDir := filepath.Join(archiveDir, digest[:2])
	finalPath := filepath.Join(finalDir, digest)
	if _, err := os.Stat(finalPath); err == nil {
		return finalPath, size, nil
	} else if !os.IsNotExist(err) {
		return "", 0, fmt.Errorf("stat media archive: %w", err)
	}

	if err := os.MkdirAll(finalDir, 0o700); err != nil {
		return "", 0, fmt.Errorf("mkdir media shard: %w", err)
	}
	tmp, err := os.CreateTemp(archiveDir, ".media-*")
	if err != nil {
		return "", 0, fmt.Errorf("create media temp: %w", err)
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = source.Seek(0, io.SeekStart)
	if err == nil {
		_, err = io.Copy(tmp, source)
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return "", 0, fmt.Errorf("copy media %s: %w", sourcePath, err)
	}
	if err := os.Rename(tmp.Name(), finalPath); err != nil {
		return "", 0, fmt.Errorf("archive media %s: %w", sourcePath, err)
	}
	return finalPath, size, nil
}

func parseTime(value string) time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}
	if t, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return t.UTC()
	}
	return time.Time{}
}
