package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"hash"
	"strconv"
)

// QueryRowsFingerprint hashes the rows of the queries added to it, in order.
// Its text can be read between two queries: an export first compares the rows
// it sent before, and then adds only the new ones for its next cursor.
type QueryRowsFingerprint struct {
	hash hash.Hash
}

func NewQueryRowsFingerprint() QueryRowsFingerprint {
	return QueryRowsFingerprint{hash: sha256.New()}
}

// FingerprintQueryRows hashes every value the queries return, in order. An
// index cursor carries it so that a change to rows the cursor does not count,
// such as a contact name, still triggers a full re-export.
func FingerprintQueryRows(ctx context.Context, db *sql.DB, queries ...string) (string, error) {
	fingerprint := NewQueryRowsFingerprint()
	for _, query := range queries {
		if err := fingerprint.AddQueryRows(ctx, db, query); err != nil {
			return "", err
		}
	}
	return fingerprint.String(), nil
}

func (fingerprint QueryRowsFingerprint) String() string {
	return hex.EncodeToString(fingerprint.hash.Sum(nil)[:8])
}

func (fingerprint QueryRowsFingerprint) AddQueryRows(ctx context.Context, db *sql.DB, query string, args ...any) error {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		return err
	}
	values := make([]sql.NullString, len(columns))
	destinations := make([]any, len(columns))
	for i := range values {
		destinations[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(destinations...); err != nil {
			return err
		}
		for _, value := range values {
			valueLength := strconv.Itoa(len(value.String))
			if !value.Valid {
				valueLength = "null"
			}
			fingerprint.hash.Write([]byte(valueLength + ":" + value.String))
		}
	}
	return rows.Err()
}
