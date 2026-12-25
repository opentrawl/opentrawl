package model

import (
	"strings"
	"time"

	"github.com/google/uuid"
)

func NewPerson(name string, now time.Time) Person {
	return Person{
		ID:        "person_" + uuid.NewString(),
		Name:      strings.TrimSpace(name),
		CreatedAt: now.UTC(),
		UpdatedAt: now.UTC(),
	}
}
