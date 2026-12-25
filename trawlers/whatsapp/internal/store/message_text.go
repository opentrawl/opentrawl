package store

import (
	"encoding/json"
	"strings"
)

// WhatsApp keeps records of its own under these message types: 6 a system
// message, 10 a group event and 14 a deleted message.
const providerNativeSystemMetadataMessageSQLPredicate = `m.raw_type in (6, 10, 14) and json_valid(m.text)`

// MessageTextIsProviderNativeSystemMetadata reports whether WhatsApp stored a
// provider-owned structured system record in the message text field.
func MessageTextIsProviderNativeSystemMetadata(message Message) bool {
	switch message.RawType {
	case 6, 10, 14:
		return json.Valid([]byte(strings.TrimSpace(message.Text)))
	default:
		return false
	}
}

func messageTextForFullTextSearchIndex(message Message) string {
	if MessageTextIsProviderNativeSystemMetadata(message) {
		return ""
	}
	return message.Text
}
