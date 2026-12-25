package store

import (
	"context"
	"strings"

	"github.com/opentrawl/opentrawl/trawlkit/whomatch"
)

func (r WhoResolution) OnlyCloseSpellingMatch() bool {
	return len(r.Candidates) == 1 && r.matchRank == whomatch.RankCloseSpelling
}

func (s *Store) ResolveWho(ctx context.Context, identity string) (WhoResolution, error) {
	query := normalizeWhoIdentity(identity)
	if query == "" {
		return WhoResolution{}, nil
	}
	records, err := s.whoCandidateRecords(ctx)
	if err != nil {
		return WhoResolution{}, err
	}
	return resolveWhoFromCandidateRecords(records, query), nil
}

func resolveWhoFromCandidateRecords(records []whoCandidateRecord, identity string) WhoResolution {
	query := normalizeWhoIdentity(identity)
	if query == "" {
		return WhoResolution{}
	}
	if strings.EqualFold(query, "me") {
		return ownerWhoResolution(records)
	}
	matches := whomatch.RankAndSortMatches(query, records, func(record whoCandidateRecord) whomatch.Candidate {
		return record.matchCandidate()
	})
	resolution := WhoResolution{
		ParticipantKeys: make([]string, 0, len(matches)),
		Candidates:      make([]WhoCandidate, 0, len(matches)),
	}
	if len(matches) > 0 {
		resolution.matchRank = matches[0].Rank
	}
	for _, match := range matches {
		candidate := match.Item.WhoCandidate
		resolution.ParticipantKeys = append(resolution.ParticipantKeys, candidate.ParticipantKeys...)
		resolution.Candidates = append(resolution.Candidates, candidate)
	}
	return resolution
}

func ownerWhoResolution(records []whoCandidateRecord) WhoResolution {
	for _, record := range records {
		if !record.hasParticipantKey(ownerWhoKey) {
			continue
		}
		candidate := record.WhoCandidate
		return WhoResolution{
			ParticipantKeys: append([]string(nil), candidate.ParticipantKeys...),
			Candidates:      []WhoCandidate{candidate},
			matchRank:       whomatch.RankExact,
		}
	}
	return WhoResolution{}
}

type whoCandidateRecord struct {
	WhoCandidate
	aliases []string
}

func (r whoCandidateRecord) hasParticipantKey(value string) bool {
	for _, key := range r.ParticipantKeys {
		if key == value {
			return true
		}
	}
	return false
}

func (r whoCandidateRecord) matchCandidate() whomatch.Candidate {
	return whomatch.Candidate{
		Who:         r.Who,
		Identifiers: r.Identifiers,
		Aliases:     r.aliases,
		LastSeen:    r.LastSeen,
		Messages:    int64(r.Messages),
	}
}
