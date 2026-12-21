package db

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"hash"
	"sort"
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

func PGProofTimestampText(value string) string {
	if _, ok := ParseSQLiteTimestamp(value); value != "" && !ok {
		return value
	}
	return PGPushTimestampFingerprintText(value)
}
func SourceToken(kind, archiveID, generation, value string) string {
	data, _ := json.Marshal([]string{kind, archiveID, generation, value})
	return base64.RawURLEncoding.EncodeToString(data)
}
func ClaudeIDComparisonRow(m Message) string {
	id, request := SanitizeUTF8(m.ClaudeMessageID), SanitizeUTF8(m.ClaudeRequestID)
	return fmt.Sprintf("%d|%d:%s|%d:%s;", m.Ordinal, len(id), id, len(request), request)
}

type SourceProofHasher struct{ streams [8]hash.Hash }

func NewSourceProofHasher() *SourceProofHasher {
	h := &SourceProofHasher{}
	for i := range h.streams {
		h.streams[i] = sha256.New()
	}
	return h
}
func (h *SourceProofHasher) Add(fields MessageComparisonFields, ids string) {
	for i, value := range []string{fields.ContentHash, fields.RoleTime, fields.Flags, fields.Dialogue, fields.Token, fields.ToolCalls, fields.ToolResults, ids} {
		h.streams[i].Write([]byte(value))
	}
}
func (h *SourceProofHasher) Sum() string {
	final := sha256.New()
	for _, stream := range h.streams {
		final.Write(stream.Sum(nil))
	}
	return base64.RawURLEncoding.EncodeToString(final.Sum(nil))
}
