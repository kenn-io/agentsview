package db

import (
	"database/sql"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/activity"
	pricingpkg "go.kenn.io/agentsview/internal/pricing"
)

// SortedCopy returns a sorted copy of values, or nil when values is empty.
func SortedCopy(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := append([]string(nil), values...)
	sort.Strings(out)
	return out
}

// TranscriptRevisionValue returns the stored transcript revision, or "0" when
// it is unset.
func TranscriptRevisionValue(value *string) string {
	if value == nil || *value == "" {
		return "0"
	}
	return *value
}

// MirroredSessionMachine replaces empty and "local" archive-only sentinels with the push machine.
func MirroredSessionMachine(sess Session, fallbackMachine string) string {
	if sess.Machine != "" && sess.Machine != "local" {
		return sess.Machine
	}
	return fallbackMachine
}

// ValueOrNever returns v, or "never" when v is empty.
func ValueOrNever(v string) string {
	if v == "" {
		return "never"
	}
	return v
}

// ActivityReportInstantBoundsUTC formats the report range as RFC 3339 UTC
// instants. It keeps the zone suffix because PostgreSQL compares parsed
// instants.
func ActivityReportInstantBoundsUTC(q activity.Query) (string, string) {
	return q.RangeStart.UTC().Format(time.RFC3339),
		q.RangeEnd.UTC().Format(time.RFC3339)
}

// MirrorPricingTime converts a pricing time the archive stores as text
// into the value a mirror's timestamp column takes. The archive stores an
// unknown time as "", which becomes NULL.
func MirrorPricingTime(stored string) (any, error) {
	if stored == "" {
		return nil, nil
	}
	t, ok := ParseStoredTimestamp(stored)
	if !ok {
		return nil, fmt.Errorf("pricing time %q in the local archive is not a valid date and time", stored)
	}
	return t.UTC(), nil
}

// FormatMirrorPricingTime formats a mirror's pricing timestamp the way the
// archive returns one, with "" for NULL.
func FormatMirrorPricingTime(t sql.NullTime) string {
	if !t.Valid {
		return ""
	}
	return t.Time.UTC().Format(time.RFC3339Nano)
}

// FallbackMirrorPricingRows converts the embedded fallback pricing into
// model_pricing rows stamped with updatedAt.
func FallbackMirrorPricingRows(updatedAt string) []ModelPricing {
	src := pricingpkg.FallbackPricing()
	out := make([]ModelPricing, len(src))
	for i, p := range src {
		bands := make([]PricingBand, len(p.Bands))
		for j, band := range p.Bands {
			bands[j] = PricingBand{
				AboveInputTokens:       band.AboveInputTokens,
				InputPerMTok:           band.InputPerMTok,
				OutputPerMTok:          band.OutputPerMTok,
				CacheCreationPerMTok:   band.CacheCreationPerMTok,
				CacheCreation1hPerMTok: band.CacheCreation1hPerMTok,
				CacheReadPerMTok:       band.CacheReadPerMTok,
				UpdatedAt:              updatedAt,
			}
		}
		out[i] = ModelPricing{
			ModelPattern:           p.ModelPattern,
			InputPerMTok:           p.InputPerMTok,
			OutputPerMTok:          p.OutputPerMTok,
			CacheCreationPerMTok:   p.CacheCreationPerMTok,
			CacheCreation1hPerMTok: p.CacheCreation1hPerMTok,
			CacheReadPerMTok:       p.CacheReadPerMTok,
			UpdatedAt:              updatedAt,
			Bands:                  bands,
		}
	}
	return out
}

// FilterWorktreeMappingsForScope keeps mappings whose project is in the push
// scope and clears OriginalProject when that project is out of scope.
func FilterWorktreeMappingsForScope(
	mappings []WorktreeProjectMapping,
	projects, excludeProjects []string,
) []WorktreeProjectMapping {
	out := make([]WorktreeProjectMapping, 0, len(mappings))
	for _, mapping := range mappings {
		if mapping.Project == "" ||
			!ProjectMatchesPushScope(
				mapping.Project, projects, excludeProjects,
			) {
			continue
		}
		if mapping.OriginalProject == "" ||
			!ProjectMatchesPushScope(
				mapping.OriginalProject, projects, excludeProjects,
			) {
			mapping.OriginalProject = ""
		}
		out = append(out, mapping)
	}
	return out
}

// Common timestamp formats found in SQLite data.
var sqliteFormats = []string{
	time.RFC3339Nano,
	"2006-01-02T15:04:05.000Z",
	"2006-01-02T15:04:05Z",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999Z07",
	"2006-01-02 15:04:05",
}

// ParseSQLiteTimestamp parses an ISO-8601 text timestamp from
// SQLite into a time.Time. Returns zero time and false for
// empty strings or unparseable values.
func ParseSQLiteTimestamp(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	for _, f := range sqliteFormats {
		if t, err := time.Parse(f, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func PGPushTimestampFingerprintText(value string) string {
	t, ok := ParseSQLiteTimestamp(value)
	if !ok {
		return ""
	}
	return t.Truncate(time.Microsecond).UTC().Format(time.RFC3339Nano)
}

func SourceToken(kind, archiveID, generation, value string) string {
	data, _ := json.Marshal([]string{"v1", kind, archiveID, generation, value})
	return base64.RawURLEncoding.EncodeToString(data)
}

// ParseSourceRevision accepts only the versioned revision emitted by this archive.
func ParseSourceRevision(token, archiveID, generation string) (string, bool) {
	data, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return "", false
	}
	var fields []string
	if json.Unmarshal(data, &fields) != nil || len(fields) != 5 || fields[0] != "v1" || fields[1] != "revision" || archiveID == "" || generation == "" || fields[2] != archiveID || fields[3] != generation {
		return "", false
	}
	parts := strings.Split(fields[4], ":")
	if len(parts) != 2 || len(parts[1]) != 32 {
		return "", false
	}
	if _, err := strconv.ParseUint(parts[0], 10, 64); err != nil {
		return "", false
	}
	for _, c := range parts[1] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return "", false
		}
	}
	return parts[0], true
}
