package model

import "time"

type ContactValue struct {
	Value   string `json:"value"`
	Label   string `json:"label,omitempty"`
	Source  string `json:"source,omitempty"`
	Primary bool   `json:"primary,omitempty"`
}

type PersonSource struct {
	Names                                                 []string            `json:"names,omitempty"`
	Tags                                                  []string            `json:"tags,omitempty"`
	Emails                                                []string            `json:"emails,omitempty"`
	Phones                                                []string            `json:"phones,omitempty"`
	Addresses                                             []string            `json:"addresses,omitempty"`
	Accounts                                              map[string][]string `json:"accounts,omitempty"`
	LastSeenAt                                            time.Time           `json:"last_seen_at,omitzero"`
	LatestArchiveRecordTimeInvolvingPersonInSourceArchive time.Time           `json:"latest_archive_record_time_involving_person_in_source_archive,omitzero"`
	MessageCountInvolvingPersonInSourceArchive            uint64              `json:"message_count_involving_person_in_source_archive,omitempty"`
}

type PersonRelationshipOrContextDescriptionStatedDate struct {
	CalendarYear        int32
	CalendarMonthNumber int32
	CalendarDayOfMonth  int32
}

type PersonRelationshipOrContextDescription string

func (date PersonRelationshipOrContextDescriptionStatedDate) IsZero() bool {
	return date.CalendarYear == 0 && date.CalendarMonthNumber == 0 && date.CalendarDayOfMonth == 0
}

type Person struct {
	ID                                               string
	Name                                             string
	SortName                                         string
	AKA                                              []string
	Tags                                             []string
	Emails                                           []ContactValue
	Phones                                           []ContactValue
	Addresses                                        []ContactValue
	Accounts                                         map[string][]string
	Sources                                          map[string]PersonSource
	PersonRelationshipOrContextDescription           PersonRelationshipOrContextDescription
	PersonRelationshipOrContextDescriptionStatedDate PersonRelationshipOrContextDescriptionStatedDate
	CreatedAt                                        time.Time
	UpdatedAt                                        time.Time
	Body                                             string
}
