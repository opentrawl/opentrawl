package store

import "time"

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// unix stores a message without a date as 0, and fromUnix reads it back.
func unix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UTC().Unix()
}

func fromUnix(v int64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	return time.Unix(v, 0).UTC()
}
