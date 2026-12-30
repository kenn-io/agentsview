package db

import (
	"time"
)

// ParseTimestamp accepts RFC3339 and RFC3339Nano — the two forms
// the session table writes via timeutil.Format / Ptr.
func ParseTimestamp(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, s)
}

// ExtractTimeLayout matches the strftime('%Y-%m-%dT%H:%M:%fZ') format the
// schema stamps into session and progress timestamps, so cutoffs formatted
// with it compare correctly as strings.
const ExtractTimeLayout = "2006-01-02T15:04:05.000Z"
