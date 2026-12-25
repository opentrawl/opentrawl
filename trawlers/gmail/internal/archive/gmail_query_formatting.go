package archive

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/gmail/internal/gmailapi"
	ckstore "github.com/opentrawl/opentrawl/trawlkit/store"
)

const RefPrefix = "gmail:msg/"

func labelsJSON(labels []gmailapi.GmailLabelIdentifier) string {
	if labels == nil {
		labels = []gmailapi.GmailLabelIdentifier{}
	}
	data, err := json.Marshal(labels)
	if err != nil {
		return "[]"
	}
	return string(data)
}

func parseLabels(value string) []string {
	var labels []string
	if err := json.Unmarshal([]byte(value), &labels); err != nil {
		return nil
	}
	return labels
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func formatArchiveTime(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.Local().Format(time.RFC3339)
}

func parseRef(ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	id, ok := strings.CutPrefix(ref, RefPrefix)
	if !ok || strings.TrimSpace(id) == "" {
		return "", fmt.Errorf("ref must look like %s<gmail-message-id>", RefPrefix)
	}
	return strings.TrimSpace(id), nil
}

func displaySender(name, address string, ownerEmails map[string]struct{}) string {
	if isOwnerEmail(address, ownerEmails) {
		if email := normalizeEmail(address); email != "" {
			return "me (" + email + ")"
		}
		return "me"
	}
	if strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name)
	}
	if strings.TrimSpace(address) != "" {
		return strings.TrimSpace(address)
	}
	return "unknown sender"
}

func searchMatches(subject, body, participants string) []SearchMatch {
	values := []struct {
		field string
		value string
	}{
		{field: "subject", value: subject},
		{field: "body", value: body},
		{field: "participants", value: participants},
	}
	matches := make([]SearchMatch, 0, len(values))
	for _, value := range values {
		runs := ckstore.ParseFTS5MarkedText(value.value)
		if len(runs) > 0 {
			matches = append(matches, SearchMatch{Field: value.field, Runs: runs})
		}
	}
	return matches
}
