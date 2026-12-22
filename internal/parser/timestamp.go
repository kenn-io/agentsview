package parser

import (
	"log"
	"time"

	"go.kenn.io/agentsview/internal/stringutil"
)

// timestampLayouts lists accepted timestamp formats in priority
// order.
var timestampLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02T15:04:05.000000",
	"2006-01-02T15:04:05.000Z",
	"2006-01-02T15:04:05Z",
	"2006-01-02T15:04:05.000-07:00",
	"2006-01-02T15:04:05-07:00",
	"2006-01-02 15:04:05",
}

// parseTimestamp parses a raw timestamp string into a time.Time.
// Returns zero time if the string is empty or unparseable.
func parseTimestamp(ts string) time.Time {
	if ts == "" {
		return time.Time{}
	}
	for _, layout := range timestampLayouts {
		if t, err := time.Parse(layout, ts); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func logParseError(ts string) {
	const maxLen = 100
	if len(ts) > maxLen {
		ts = stringutil.SafeTruncate(ts, maxLen) + "..."
	}
	log.Printf(
		"unparseable timestamp %q: no matching layout", ts,
	)
}

func timeFromUnixMillis(epochMS int64) time.Time {
	if epochMS == 0 {
		return time.Time{}
	}
	return time.UnixMilli(epochMS).UTC()
}

func messageTimeBounds(messages []ParsedMessage, fallback time.Time) (time.Time, time.Time) {
	startedAt, endedAt := fallback, fallback
	found := false
	for _, message := range messages {
		if message.Timestamp.IsZero() {
			continue
		}
		if !found || message.Timestamp.Before(startedAt) {
			startedAt = message.Timestamp
		}
		if !found || message.Timestamp.After(endedAt) {
			endedAt = message.Timestamp
		}
		found = true
	}
	return startedAt, endedAt
}
