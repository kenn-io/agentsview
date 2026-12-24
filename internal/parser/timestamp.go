package parser

import (
	"log"
	"math"
	"time"

	_ "github.com/mattn/go-sqlite3"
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

// ParseTimestamp parses a raw timestamp string into a time.Time.
// Returns zero time if the string is empty or unparseable.
func ParseTimestamp(ts string) time.Time {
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

func LogParseError(ts string) {
	const maxLen = 100
	if len(ts) > maxLen {
		ts = stringutil.SafeTruncate(ts, maxLen) + "..."
	}
	log.Printf(
		"unparseable timestamp %q: no matching layout", ts,
	)
}

// EarlierTime returns the earlier of two times, ignoring zero values.
func EarlierTime(a, b time.Time) time.Time {
	if a.IsZero() {
		return b
	}
	if b.IsZero() {
		return a
	}
	if a.Before(b) {
		return a
	}
	return b
}

// LaterTime returns the later of two times, ignoring zero values.
func LaterTime(a, b time.Time) time.Time {
	if a.IsZero() {
		return b
	}
	if b.IsZero() {
		return a
	}
	if a.After(b) {
		return a
	}
	return b
}

func CursorSessionBounds(messages []ParsedMessage, fallback time.Time) (time.Time, time.Time) {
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

// CursorIDETime converts an epoch-milliseconds stamp (composerData
// createdAt/lastUpdatedAt) to UTC. Zero stays zero. Bubble timestamps use a
// different encoding (ISO-8601 strings) and go through ParseTimestamp
// instead.
func CursorIDETime(epochMS int64) time.Time {
	if epochMS == 0 {
		return time.Time{}
	}
	return time.UnixMilli(epochMS).UTC()
}

func HermesUnixTime(v float64) time.Time {
	if v <= 0 {
		return time.Time{}
	}
	sec, frac := math.Modf(v)
	return time.Unix(int64(sec), int64(frac*1_000_000_000)).UTC()
}

func TimeString(primary, fallback time.Time) string {
	if !primary.IsZero() {
		return primary.Format(time.RFC3339Nano)
	}
	if !fallback.IsZero() {
		return fallback.Format(time.RFC3339Nano)
	}
	return ""
}

// ParseHermesTimestamp parses timestamps in Hermes format.
// Hermes uses ISO 8601 format: "2026-04-03T15:27:21.014566"
// Timestamps without an explicit timezone are interpreted as local time
// (the server's timezone), since Hermes records wall-clock time without
// a UTC offset.
func ParseHermesTimestamp(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	// Try parsing with microseconds (Hermes default).
	// Use ParseInLocation so naive timestamps are interpreted as local
	// time rather than UTC — Hermes records local wall-clock time.
	t, err := time.ParseInLocation("2006-01-02T15:04:05.999999", s, time.Local) //nolint:forbidigo // Hermes source timestamps omit the offset and represent local wall-clock time.
	if err == nil {
		return t
	}
	// Fallback to standard ISO format (has explicit timezone — Parse is fine).
	t, err = time.Parse(time.RFC3339, s)
	if err == nil {
		return t
	}
	// Try without fractional seconds.
	t, err = time.ParseInLocation("2006-01-02T15:04:05", s, time.Local) //nolint:forbidigo // Hermes source timestamps omit the offset and represent local wall-clock time.
	if err == nil {
		return t
	}
	return time.Time{}
}

func MillisToTime(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}
