package archive

import (
	"context"
	"strings"

	"github.com/opentrawl/opentrawl/trawlers/contacts/internal/model"
)

func (s *Store) Notes(ctx context.Context, personID string) ([]model.Note, error) {
	rows, err := s.database().QueryContext(ctx, `
select id, person_id, occurred_at, captured_at, kind, source, account,
       external_id, direction, confidence, topics_json, follow_up_at,
       privacy, body
from notes
where person_id = ?
order by occurred_at, id`, strings.TrimSpace(personID))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	notes := []model.Note{}
	for rows.Next() {
		note, err := scanNote(rows)
		if err != nil {
			return nil, err
		}
		notes = append(notes, note)
	}
	return notes, rows.Err()
}

func scanNote(row interface{ Scan(dest ...any) error }) (model.Note, error) {
	var note model.Note
	var occurredAt, capturedAt, topicsJSON, followUpAt string
	if err := row.Scan(&note.ID, &note.PersonID, &occurredAt, &capturedAt, &note.Kind, &note.Source,
		&note.Account, &note.ExternalID, &note.Direction, &note.Confidence, &topicsJSON,
		&followUpAt, &note.Privacy, &note.Body); err != nil {
		return model.Note{}, err
	}
	if err := decodeJSONList(topicsJSON, &note.Topics); err != nil {
		return model.Note{}, err
	}
	note.OccurredAt = parseTime(occurredAt)
	note.CapturedAt = parseTime(capturedAt)
	note.FollowUpAt = parseTime(followUpAt)
	return note, nil
}
