package whatsappdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlers/whatsapp/internal/store"
	"github.com/opentrawl/opentrawl/trawlkit/cache"
	ckstore "github.com/opentrawl/opentrawl/trawlkit/store"
)

const (
	chatDBName                  = "ChatStorage.sqlite"
	contactsDBName              = "ContactsV2.sqlite"
	appleEpoch                  = 978307200
	maxJSONUnixSecond           = 253402300799
	maxJSONAppleSecondExclusive = maxJSONUnixSecond - appleEpoch + 1
)

type Snapshot struct {
	Root       string
	SourcePath string
}

type WhatsAppDesktopSnapshot struct {
	Contacts     []store.Contact
	Chats        []store.Chat
	Participants []store.GroupParticipant
	Messages     []store.Message
	MediaCount   int
}

type ImportOptions struct {
	SourcePath string
	CopyMedia  bool
	Progress   func(ImportProgress)
}

type ImportProgress struct {
	Done    int64
	Total   int64
	Message string
}

func DefaultPath() string {
	home, _ := os.UserHomeDir()
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Group Containers", "group.net.whatsapp.WhatsApp.shared")
	}
	return ""
}

func SnapshotPath(ctx context.Context, path string) (Snapshot, error) {
	path = defaultedPath(path)
	if path == "" {
		return Snapshot{}, errors.New("desktop path is required")
	}
	root, err := os.MkdirTemp("", "whatsapp-desktop-*")
	if err != nil {
		return Snapshot{}, err
	}
	if _, err := cache.SnapshotSQLite(ctx, cache.SQLiteSnapshotOptions{SourcePath: filepath.Join(path, chatDBName), DestinationDir: root, Name: chatDBName}); err != nil {
		_ = os.RemoveAll(root)
		return Snapshot{}, err
	}
	if _, err := cache.SnapshotSQLite(ctx, cache.SQLiteSnapshotOptions{SourcePath: filepath.Join(path, contactsDBName), DestinationDir: root, Name: contactsDBName}); err != nil && !errors.Is(err, os.ErrNotExist) {
		_ = os.RemoveAll(root)
		return Snapshot{}, err
	}
	return Snapshot{Root: root, SourcePath: path}, nil
}

func Extract(ctx context.Context, snap Snapshot) (WhatsAppDesktopSnapshot, error) {
	contacts, names, err := readContacts(ctx, filepath.Join(snap.Root, contactsDBName))
	if err != nil {
		return WhatsAppDesktopSnapshot{}, err
	}
	chats, participants, messages, mediaCount, err := readChats(ctx, filepath.Join(snap.Root, chatDBName), snap.SourcePath, names)
	if err != nil {
		return WhatsAppDesktopSnapshot{}, err
	}
	return WhatsAppDesktopSnapshot{Contacts: contacts, Chats: chats, Participants: participants, Messages: messages, MediaCount: mediaCount}, nil
}

func ImportWithOptions(ctx context.Context, st *store.Store, opts ImportOptions) (store.ImportStats, error) {
	sourcePath := defaultedPath(opts.SourcePath)
	started := time.Now()
	var stats store.ImportStats
	reportImportProgress(opts.Progress, 0, 5, "starting update")
	reportImportProgress(opts.Progress, 1, 5, "snapshotting WhatsApp databases")
	snapshotStarted := time.Now()
	snap, err := SnapshotPath(ctx, sourcePath)
	stats.SnapshotElapsed = time.Since(snapshotStarted)
	if err != nil {
		return stats, err
	}
	defer func() { _ = os.RemoveAll(snap.Root) }()
	reportImportProgress(opts.Progress, 2, 5, "reading WhatsApp databases")
	extractStarted := time.Now()
	data, err := Extract(ctx, snap)
	stats.ExtractElapsed = time.Since(extractStarted)
	if err != nil {
		return stats, err
	}
	if opts.CopyMedia {
		reportImportProgress(opts.Progress, 3, 5, "copying media")
		mediaStarted := time.Now()
		err := copyArchiveMedia(data.Messages, sourcePath, filepath.Join(filepath.Dir(st.Path()), "media"))
		stats.MediaElapsed = time.Since(mediaStarted)
		if err != nil {
			return stats, err
		}
	}
	stats.Chats = len(data.Chats)
	stats.Participants = len(data.Participants)
	stats.Messages = len(data.Messages)
	stats.MediaMessages = data.MediaCount
	reportImportProgress(opts.Progress, 4, 5, "writing archive indexes")
	writeStarted := time.Now()
	if err := st.ReplaceAll(ctx, time.Now().UTC(), data.Contacts, data.Chats, data.Participants, data.Messages); err != nil {
		return stats, err
	}
	stats.WriteElapsed = time.Since(writeStarted)
	stats.TotalElapsed = time.Since(started)
	reportImportProgress(opts.Progress, 5, 5, "update complete")
	return stats, nil
}

func reportImportProgress(progress func(ImportProgress), done, total int64, message string) {
	if progress != nil {
		progress(ImportProgress{Done: done, Total: total, Message: message})
	}
}

func copyArchiveMedia(messages []store.Message, sourceRoot, mediaRoot string) error {
	type result struct {
		path    string
		missing bool
	}
	seen := map[string]result{}
	for i := range messages {
		src := strings.TrimSpace(messages[i].MediaPath)
		if src == "" {
			continue
		}
		if r, ok := seen[src]; ok {
			if !r.missing {
				messages[i].MediaPath = r.path
			}
			continue
		}
		dest, err := archiveMediaPath(sourceRoot, mediaRoot, src)
		if err != nil {
			return err
		}
		if err := copyMediaFile(src, dest); err != nil {
			if os.IsNotExist(err) {
				seen[src] = result{missing: true}
				continue
			}
			return err
		}
		seen[src] = result{path: dest}
		messages[i].MediaPath = dest
	}
	return nil
}

func archiveMediaPath(sourceRoot, mediaRoot, src string) (string, error) {
	rel, err := filepath.Rel(sourceRoot, src)
	if err != nil || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || rel == ".." || filepath.IsAbs(rel) {
		rel = filepath.Base(src)
	}
	rel = filepath.Clean(rel)
	if rel == "." || rel == string(os.PathSeparator) || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || rel == ".." {
		return "", fmt.Errorf("invalid media path: %s", src)
	}
	dest := filepath.Join(mediaRoot, rel)
	cleanRoot := filepath.Clean(mediaRoot)
	cleanDest := filepath.Clean(dest)
	if cleanDest != cleanRoot && !strings.HasPrefix(cleanDest, cleanRoot+string(os.PathSeparator)) {
		return "", fmt.Errorf("media path escapes archive root: %s", src)
	}
	return cleanDest, nil
}

func copyMediaFile(src, dest string) error {
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("media source is not a regular file: %s", src)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src) // #nosec G304 -- media path comes from the local WhatsApp DB and is copied only on explicit request.
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) // #nosec G304 -- destination is confined under the archive media root.
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func readContacts(ctx context.Context, path string) ([]store.Contact, map[string]string, error) {
	contactsDatabase, err := ckstore.OpenForeignReadOnly(ctx, path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, map[string]string{}, nil
	}
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = contactsDatabase.Close() }()
	rows, err := contactsDatabase.DB().QueryContext(ctx, `select coalesce(ZWHATSAPPID,''), coalesce(ZPHONENUMBER,''), coalesce(ZFULLNAME,''), coalesce(ZGIVENNAME,''), coalesce(ZLASTNAME,''), coalesce(ZBUSINESSNAME,''), coalesce(ZUSERNAME,''), coalesce(ZLID,'') from ZWAADDRESSBOOKCONTACT`)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	var contacts []store.Contact
	names := map[string]string{}
	for rows.Next() {
		var c store.Contact
		if err := rows.Scan(&c.JID, &c.Phone, &c.FullName, &c.FirstName, &c.LastName, &c.BusinessName, &c.Username, &c.LID); err != nil {
			return nil, nil, err
		}
		if c.JID == "" {
			continue
		}
		if c.LID != "" {
			// Messages and group members name the same person with the suffix.
			c.LID = strings.TrimSuffix(c.LID, "@lid") + "@lid"
		}
		contacts = append(contacts, c)
		name := bestName(c.FullName, c.BusinessName, c.Username, c.FirstName, c.Phone, c.JID)
		names[c.JID] = name
		if c.LID != "" {
			names[c.LID] = name
		}
	}
	sort.Slice(contacts, func(i, j int) bool { return contacts[i].JID < contacts[j].JID })
	return contacts, names, rows.Err()
}

func readChats(ctx context.Context, path, sourceRoot string, names map[string]string) ([]store.Chat, []store.GroupParticipant, []store.Message, int, error) {
	chatDatabase, err := ckstore.OpenForeignReadOnly(ctx, path)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	defer func() { _ = chatDatabase.Close() }()
	db := chatDatabase.DB()
	profileNames, err := readProfilePushNameRows(ctx, db)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	mergeMissingNames(names, profileNames)
	chats, err := readChatRows(ctx, db)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	participants, err := readParticipantRows(ctx, db)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	messages, mediaCount, err := readMessageRows(ctx, db, sourceRoot, names)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	return chats, participants, messages, mediaCount, nil
}

func readProfilePushNameRows(ctx context.Context, db *sql.DB) (map[string]string, error) {
	rows, err := db.QueryContext(ctx, `select coalesce(ZJID,''), coalesce(ZPUSHNAME,'') from ZWAPROFILEPUSHNAME`)
	if err != nil {
		if strings.Contains(err.Error(), "no such table: ZWAPROFILEPUSHNAME") {
			return map[string]string{}, nil
		}
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	names := map[string]string{}
	for rows.Next() {
		var jid, name string
		if err := rows.Scan(&jid, &name); err != nil {
			return nil, err
		}
		if jid != "" && name != "" {
			names[jid] = name
		}
	}
	return names, rows.Err()
}

func mergeMissingNames(dst, src map[string]string) {
	for jid, name := range src {
		if strings.TrimSpace(dst[jid]) == "" {
			dst[jid] = name
		}
	}
}

func readChatRows(ctx context.Context, db *sql.DB) ([]store.Chat, error) {
	rows, err := db.QueryContext(ctx, `select coalesce(c.ZCONTACTJID,''), coalesce(c.ZPARTNERNAME,''), cast(c.ZLASTMESSAGEDATE as real), coalesce(c.ZUNREADCOUNT,0), coalesce(c.ZSESSIONTYPE,0) from ZWACHATSESSION c order by c.Z_PK`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	merged := map[string]store.Chat{}
	for rows.Next() {
		var c store.Chat
		var last sql.NullFloat64
		if err := rows.Scan(&c.JID, &c.Name, &last, &c.UnreadCount, &c.RawSessionType); err != nil {
			return nil, err
		}
		if c.JID == "" {
			continue
		}
		c.Kind = chatKind(c.JID, c.RawSessionType)
		c.LastMessageAt = appleNullTime(last)
		if existing, ok := merged[c.JID]; ok {
			merged[c.JID] = mergeChatRows(existing, c)
			continue
		}
		merged[c.JID] = c
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]store.Chat, 0, len(merged))
	for _, chat := range merged {
		out = append(out, chat)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastMessageAt.After(out[j].LastMessageAt) })
	return out, nil
}

func mergeChatRows(existing, candidate store.Chat) store.Chat {
	merged := existing
	older := candidate
	if merged.LastMessageAt.Before(candidate.LastMessageAt) {
		merged = candidate
		older = existing
	}
	if merged.Name == "" {
		merged.Name = older.Name
	}
	if merged.RawSessionType == 0 && older.RawSessionType != 0 {
		merged.RawSessionType = older.RawSessionType
		merged.Kind = chatKind(merged.JID, merged.RawSessionType)
	}
	return merged
}

func readParticipantRows(ctx context.Context, db *sql.DB) ([]store.GroupParticipant, error) {
	rows, err := db.QueryContext(ctx, `select coalesce(c.ZCONTACTJID,''), coalesce(gm.ZMEMBERJID,''), coalesce(gm.ZCONTACTNAME,''), coalesce(gm.ZISACTIVE,0) from ZWAGROUPMEMBER gm join ZWACHATSESSION c on c.Z_PK=gm.ZCHATSESSION`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	merged := map[string]store.GroupParticipant{}
	for rows.Next() {
		var p store.GroupParticipant
		var active int
		if err := rows.Scan(&p.GroupJID, &p.UserJID, &p.ContactName, &active); err != nil {
			return nil, err
		}
		if p.GroupJID == "" || p.UserJID == "" {
			continue
		}
		p.IsActive = active != 0
		key := p.GroupJID + "\x00" + p.UserJID
		if existing, ok := merged[key]; ok {
			merged[key] = mergeParticipantRows(existing, p)
			continue
		}
		merged[key] = p
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]store.GroupParticipant, 0, len(merged))
	for _, participant := range merged {
		out = append(out, participant)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].GroupJID == out[j].GroupJID {
			return out[i].UserJID < out[j].UserJID
		}
		return out[i].GroupJID < out[j].GroupJID
	})
	return out, nil
}

func mergeParticipantRows(existing, candidate store.GroupParticipant) store.GroupParticipant {
	merged := existing
	if merged.ContactName == "" {
		merged.ContactName = candidate.ContactName
	}
	merged.IsActive = merged.IsActive || candidate.IsActive
	return merged
}

func readMessageRows(ctx context.Context, db *sql.DB, sourceRoot string, names map[string]string) ([]store.Message, int, error) {
	// ZWAMESSAGE.ZPUSHNAME and ZWAGROUPMEMBER.ZFIRSTNAME hold base64-encoded
	// protobuf metadata, not names. Push names are in ZWAPROFILEPUSHNAME.
	rows, err := db.QueryContext(ctx, `
select m.Z_PK, coalesce(c.ZCONTACTJID,''), coalesce(c.ZPARTNERNAME,''), coalesce(m.ZSTANZAID,''), coalesce(m.ZISFROMME,0), cast(m.ZMESSAGEDATE as real),
       coalesce(m.ZTEXT,''), coalesce(m.ZMESSAGETYPE,0), coalesce(m.ZFROMJID,''),
       coalesce(gm.ZMEMBERJID,''), coalesce(gm.ZCONTACTNAME,''),
       coalesce(mi.ZMEDIALOCALPATH,''), coalesce(mi.ZMEDIAURL,''), coalesce(mi.ZTITLE,''), coalesce(mi.ZVCARDNAME,''), coalesce(mi.ZFILESIZE,0)
from ZWAMESSAGE m
left join ZWACHATSESSION c on c.Z_PK=m.ZCHATSESSION
left join ZWAGROUPMEMBER gm on gm.Z_PK=m.ZGROUPMEMBER
left join ZWAMEDIAITEM mi on mi.Z_PK=coalesce(nullif(m.ZMEDIAITEM, 0), (select mi2.Z_PK from ZWAMEDIAITEM mi2 where mi2.ZMESSAGE=m.Z_PK order by mi2.Z_PK limit 1))
order by m.ZMESSAGEDATE asc, m.Z_PK asc`)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	var out []store.Message
	mediaCount := 0
	for rows.Next() {
		var m store.Message
		var msgDate sql.NullFloat64
		var fromMe int
		var fromJID, memberJID, memberName, mediaPath, mediaURL, mediaTitle, vcardName string
		if err := rows.Scan(&m.SourcePK, &m.ChatJID, &m.ChatName, &m.MessageID, &fromMe, &msgDate, &m.Text, &m.RawType, &fromJID, &memberJID, &memberName, &mediaPath, &mediaURL, &mediaTitle, &vcardName, &m.MediaSize); err != nil {
			return nil, 0, err
		}
		if m.ChatJID == "" || m.MessageID == "" {
			continue
		}
		m.Timestamp = appleNullTime(msgDate)
		m.FromMe = fromMe != 0
		m.MessageType = messageType(m.RawType)
		m.MediaType = mediaType(m.RawType)
		m.MediaTitle = firstNonEmpty(mediaTitle, vcardName)
		if mediaPath != "" {
			m.MediaPath = resolveDesktopMediaPath(sourceRoot, mediaPath)
		}
		m.MediaURL = mediaURL
		m.SenderJID, m.SenderName = sender(m.FromMe, m.ChatJID, fromJID, memberJID, memberName, names)
		if m.Text == "" && m.MediaTitle != "" {
			m.Text = m.MediaTitle
		}
		if m.MediaType != "" || m.MediaPath != "" || m.MediaURL != "" {
			mediaCount++
		}
		out = append(out, m)
	}
	return out, mediaCount, rows.Err()
}

func resolveDesktopMediaPath(sourceRoot, dbPath string) string {
	dbPath = strings.TrimSpace(dbPath)
	if dbPath == "" {
		return ""
	}
	rel := cleanDesktopMediaRel(filepath.FromSlash(dbPath))
	if rel == "" {
		return ""
	}
	primary := filepath.Join(sourceRoot, rel)
	if firstPathElement(rel) != "Media" {
		return primary
	}
	messageMedia := filepath.Join(sourceRoot, "Message", rel)
	if _, err := os.Stat(messageMedia); err == nil {
		return messageMedia
	}
	if _, err := os.Stat(primary); err == nil {
		return primary
	}
	return messageMedia
}

func cleanDesktopMediaRel(path string) string {
	rel := filepath.Clean(path)
	if filepath.IsAbs(rel) {
		rel = strings.TrimLeft(rel, string(os.PathSeparator))
		rel = filepath.Clean(rel)
	}
	if rel == "." || rel == ".." {
		return ""
	}
	if strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		rel = filepath.Base(rel)
		if rel == "." || rel == ".." {
			return ""
		}
	}
	return rel
}

func firstPathElement(path string) string {
	if path == "." || path == "" {
		return ""
	}
	if i := strings.IndexRune(path, os.PathSeparator); i >= 0 {
		return path[:i]
	}
	return path
}

func sender(fromMe bool, chatJID, fromJID, memberJID, memberName string, names map[string]string) (string, string) {
	if fromMe {
		// WhatsApp Desktop never records the account owner's JID on
		// outbound rows (ZFROMJID is null, ZTOJID is the destination).
		// Leave the JID empty rather than storing the recipient's JID
		// under a field named "sender"; from_me plus "me" carry identity.
		return "", "me"
	}
	jid := firstNonEmpty(memberJID, fromJID, chatJID)
	name := firstNonEmpty(memberName, resolvedName(jid, names), jid)
	return jid, name
}

func resolvedName(jid string, names map[string]string) string {
	for _, key := range []string{jid, strings.TrimSuffix(jid, "@lid")} {
		if name := strings.TrimSpace(names[key]); name != "" && name != key && name != jid {
			return name
		}
	}
	return ""
}

func chatKind(jid string, raw int) string {
	switch {
	case strings.HasSuffix(jid, "@g.us"):
		return "group"
	case strings.Contains(jid, "@newsletter"):
		return "newsletter"
	case strings.Contains(jid, "@status") || jid == "status@broadcast":
		return "status"
	case raw == 3:
		return "status"
	default:
		return "dm"
	}
}

func messageType(raw int) string {
	switch raw {
	case 0:
		return "text"
	case 1:
		return "image"
	case 2:
		return "video"
	case 3:
		return "audio"
	case 4:
		return "contact"
	case 5:
		return "location"
	case 6:
		return "system"
	case 7:
		return "link"
	case 8:
		return "document"
	case 10:
		return "group_event"
	case 11:
		return "gif"
	case 14:
		return "deleted_message"
	case 15:
		return "sticker"
	case 59:
		return "status_update"
	default:
		return ""
	}
}

func mediaType(raw int) string {
	switch raw {
	case 1:
		return "image"
	case 2:
		return "video"
	case 3:
		return "audio"
	case 7:
		return "link"
	case 8:
		return "document"
	case 11:
		return "gif"
	case 15:
		return "sticker"
	default:
		return ""
	}
}

func defaultedPath(path string) string {
	if strings.TrimSpace(path) != "" {
		return path
	}
	return DefaultPath()
}

func appleNullTime(v sql.NullFloat64) time.Time {
	seconds := v.Float64
	if !v.Valid || seconds <= 0 || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds >= maxJSONAppleSecondExclusive {
		return time.Time{}
	}
	return appleTime(seconds)
}

func appleTime(seconds float64) time.Time {
	whole := int64(seconds)
	nano := int64((seconds - float64(whole)) * 1e9)
	return time.Unix(whole+appleEpoch, nano).UTC()
}

func bestName(values ...string) string {
	return firstNonEmpty(values...)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
