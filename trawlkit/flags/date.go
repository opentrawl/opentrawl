package flags

import (
	"errors"
	"strings"
	"time"
)

// ErrDateFormat is returned when a value matches none of the fleet's accepted
// date layouts. Only the caller knows which option held the value, so it
// reports render.DateOptionNeedsTime for that option.
var ErrDateFormat = errors.New("value matches no accepted date or time layout")

// Date parses the value of an --after or --before option: an RFC 3339
// timestamp, a date and time as trawl prints it, or a bare YYYY-MM-DD date. A
// value without a UTC offset is read in the machine's local timezone, because
// a person typing "2026-07-04" means their own day. A zone name other than UTC
// is refused: the same letters stand for different offsets. The returned time
// is always UTC.
func Date(value string) (time.Time, error) {
	value = dateTextWithNumericUTCOffset(value)
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04 -07:00",
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-01-02",
	} {
		if t, err := time.ParseInLocation(layout, value, time.Local); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, ErrDateFormat
}

// ParseDateOrTimeThroughEndOfEnteredPrecision includes the complete local day,
// minute or second named by value. RFC3339 timestamps remain exact.
func ParseDateOrTimeThroughEndOfEnteredPrecision(value string) (time.Time, error) {
	value = dateTextWithNumericUTCOffset(value)
	parsedTime, err := Date(value)
	if err != nil {
		return time.Time{}, err
	}
	if _, err := time.ParseInLocation("2006-01-02 15:04:05", value, time.Local); err == nil {
		return parsedTime.Add(time.Second - time.Nanosecond), nil
	}
	for _, minuteLayout := range []string{"2006-01-02 15:04", "2006-01-02 15:04 -07:00"} {
		if _, err := time.ParseInLocation(minuteLayout, value, time.Local); err == nil {
			return parsedTime.Add(time.Minute - time.Nanosecond), nil
		}
	}
	if _, err := time.ParseInLocation("2006-01-02", value, time.Local); err == nil {
		return parsedTime.In(time.Local).AddDate(0, 0, 1).Add(-time.Nanosecond).UTC(), nil
	}
	return parsedTime, nil
}

// dateTextWithNumericUTCOffset lets a time that trawl printed paste back. It
// drops the bracketed UTC part of "2026-10-11 11:05 +02:00 (09:05 UTC)" and
// writes the zone of "2026-10-11 09:05 UTC" as an offset.
func dateTextWithNumericUTCOffset(value string) string {
	localPart, _, _ := strings.Cut(value, " (")
	localPart = strings.TrimSpace(localPart)
	if utcTime, isUTC := strings.CutSuffix(localPart, " UTC"); isUTC {
		return utcTime + " +00:00"
	}
	return localPart
}
