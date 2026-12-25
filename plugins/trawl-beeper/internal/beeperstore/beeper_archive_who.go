package beeperstore

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/opentrawl/opentrawl/trawlkit/whomatch"
)

type rawBeeperPersonAggregate struct {
	userID       string
	displayName  string
	usernames    []string
	phoneNumbers []string
	emails       []string
	networks     []string
	messageCount int
	lastSeen     time.Time
}

// ResolveWho matches a human query against archived Beeper participants and senders.
func (s *BeeperArchiveStore) ResolveWho(ctx context.Context, query string) ([]BeeperWhoCandidate, error) {
	allPeople, err := s.loadAllObservedPeople(ctx)
	if err != nil {
		return nil, err
	}
	matches := whomatch.RankAndSortMatches(query, allPeople, func(candidate BeeperWhoCandidate) whomatch.Candidate {
		return whomatch.Candidate{
			Who:         candidate.DisplayName,
			Identifiers: candidate.Identifiers,
			LastSeen:    candidate.LastSeen,
			Messages:    int64(candidate.MessageCount),
		}
	})
	candidates := make([]BeeperWhoCandidate, 0, len(matches))
	for _, match := range matches {
		candidates = append(candidates, match.Item)
	}
	return candidates, nil
}

// PeopleSnapshotCandidates returns all observed non-self Beeper people for
// OpenTrawl's cross-source People reconciliation.
func (s *BeeperArchiveStore) PeopleSnapshotCandidates(ctx context.Context) ([]BeeperWhoCandidate, error) {
	allPeople, err := s.loadAllObservedPeople(ctx)
	if err != nil {
		return nil, err
	}
	sort.Slice(allPeople, func(i, j int) bool {
		if allPeople[i].MessageCount != allPeople[j].MessageCount {
			return allPeople[i].MessageCount > allPeople[j].MessageCount
		}
		if !allPeople[i].LastSeen.Equal(allPeople[j].LastSeen) {
			return allPeople[i].LastSeen.After(allPeople[j].LastSeen)
		}
		return strings.ToLower(allPeople[i].DisplayName) < strings.ToLower(allPeople[j].DisplayName)
	})
	return allPeople, nil
}

// loadAllObservedPeople counts for each person what they wrote and what was
// written to them in one-to-one conversations. For a group member who wrote
// nothing that is zero.
func (s *BeeperArchiveStore) loadAllObservedPeople(ctx context.Context) ([]BeeperWhoCandidate, error) {
	byUser := make(map[string]*rawBeeperPersonAggregate)

	partRows, err := s.db.QueryContext(ctx, `
select
	p.user_id,
	p.full_name,
	p.username,
	p.phone_number,
	p.email,
	coalesce(c.network, ''),
	(select count(*) from beeper_messages m where c.chat_type = 'single' and m.chat_id = p.chat_id and m.is_hidden = 0 and lower(m.sender_id) <> lower(p.user_id)),
	coalesce((select max(m.timestamp_unix) from beeper_messages m where c.chat_type = 'single' and m.chat_id = p.chat_id and m.is_hidden = 0), 0)
from beeper_chat_participants p
left join beeper_chats c on c.chat_id = p.chat_id
where p.is_self = 0 and trim(p.user_id) <> ''
`)
	if err != nil {
		if isMissingTableError(err) {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = partRows.Close() }()

	for partRows.Next() {
		var userID, fullName, username, phone, email, network string
		var msgCount int
		var lastSeenUnix int64
		if err := partRows.Scan(&userID, &fullName, &username, &phone, &email, &network, &msgCount, &lastSeenUnix); err != nil {
			return nil, err
		}
		key := strings.ToLower(strings.TrimSpace(userID))
		agg := byUser[key]
		if agg == nil {
			agg = &rawBeeperPersonAggregate{userID: strings.TrimSpace(userID)}
			byUser[key] = agg
		}
		if agg.displayName == "" && strings.TrimSpace(fullName) != "" {
			agg.displayName = strings.TrimSpace(fullName)
		}
		if trimmed := strings.TrimSpace(username); trimmed != "" {
			agg.usernames = append(agg.usernames, trimmed)
		}
		if trimmed := strings.TrimSpace(phone); trimmed != "" {
			agg.phoneNumbers = append(agg.phoneNumbers, trimmed)
		}
		if trimmed := strings.TrimSpace(email); trimmed != "" {
			agg.emails = append(agg.emails, trimmed)
		}
		if trimmed := strings.TrimSpace(network); trimmed != "" {
			agg.networks = append(agg.networks, trimmed)
		}
		agg.messageCount += msgCount
		if ts := timeFromUnix(lastSeenUnix); ts.After(agg.lastSeen) {
			agg.lastSeen = ts
		}
	}
	if err := partRows.Err(); err != nil {
		return nil, err
	}

	// What each person wrote. Some senders are in no participant list.
	senderRows, err := s.db.QueryContext(ctx, `
select
	m.sender_id,
	max(m.sender_name),
	coalesce(max(nullif(m.network, '')), ''),
	count(*),
	max(m.timestamp_unix)
from beeper_messages m
where m.is_sender = 0 and m.is_hidden = 0 and trim(m.sender_id) <> ''
group by m.sender_id
`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = senderRows.Close() }()

	for senderRows.Next() {
		var senderID, senderName, network string
		var msgCount int
		var lastSeenUnix int64
		if err := senderRows.Scan(&senderID, &senderName, &network, &msgCount, &lastSeenUnix); err != nil {
			return nil, err
		}
		key := strings.ToLower(strings.TrimSpace(senderID))
		agg := byUser[key]
		if agg == nil {
			agg = &rawBeeperPersonAggregate{userID: strings.TrimSpace(senderID)}
			if trimmed := strings.TrimSpace(network); trimmed != "" {
				agg.networks = append(agg.networks, trimmed)
			}
			byUser[key] = agg
		}
		if agg.displayName == "" && strings.TrimSpace(senderName) != "" {
			agg.displayName = strings.TrimSpace(senderName)
		}
		agg.messageCount += msgCount
		if ts := timeFromUnix(lastSeenUnix); ts.After(agg.lastSeen) {
			agg.lastSeen = ts
		}
	}
	if err := senderRows.Err(); err != nil {
		return nil, err
	}

	out := make([]BeeperWhoCandidate, 0, len(byUser))
	for _, agg := range byUser {
		usernames := uniqueLowerStrings(agg.usernames)
		phones := uniqueLowerStrings(agg.phoneNumbers)
		emails := uniqueLowerStrings(agg.emails)
		networks := uniqueLowerStrings(agg.networks)

		display := agg.displayName
		if display == "" && len(usernames) > 0 {
			display = usernames[0]
		}
		if display == "" && len(phones) > 0 {
			display = phones[0]
		}
		if display == "" && len(emails) > 0 {
			display = emails[0]
		}
		if display == "" {
			display = agg.userID
		}

		var identifiers []string
		identifiers = append(identifiers, agg.userID)
		identifiers = append(identifiers, usernames...)
		identifiers = append(identifiers, phones...)
		identifiers = append(identifiers, emails...)
		identifiers = uniqueLowerStrings(identifiers)

		out = append(out, BeeperWhoCandidate{
			DisplayName:  display,
			Identifiers:  identifiers,
			UserIDs:      []string{agg.userID},
			Networks:     networks,
			PhoneNumbers: phones,
			Emails:       emails,
			LastSeen:     agg.lastSeen,
			MessageCount: agg.messageCount,
		})
	}
	return out, nil
}
