package listingdb

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"go.kenn.io/agentsview/internal/db"
)

// ParseSortSpec parses the public sort specification used by --sort and
// ?order_by: a comma-separated list of terms, each "key" or "key:asc"/"key:desc".
// An empty spec yields no terms (callers apply the default). Unknown keys,
// unknown direction tokens, duplicate keys, and empty terms are reported as
// errors so the service layer can reject bad input with a clear message.
func ParseSortSpec(spec string) ([]db.SortKey, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}
	parts := strings.Split(spec, ",")
	keys := make([]db.SortKey, 0, len(parts))
	seen := make(map[string]bool, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, errors.New("empty sort term")
		}
		key := part
		var dir *bool
		if before, after, ok := strings.Cut(part, ":"); ok {
			key = strings.TrimSpace(before)
			switch strings.TrimSpace(after) {
			case "asc":
				d := false
				dir = &d
			case "desc":
				d := true
				dir = &d
			default:
				return nil, fmt.Errorf(
					"invalid sort direction in %q: want asc or desc", part)
			}
		}
		if _, ok := db.SessionSortByKey[key]; !ok {
			return nil, fmt.Errorf("unknown sort key %q", key)
		}
		if seen[key] {
			return nil, fmt.Errorf("duplicate sort key %q", key)
		}
		seen[key] = true
		keys = append(keys, db.SortKey{Key: key, Descending: dir})
	}
	return keys, nil
}

// ApplyFallbackDirection fills in the direction of any term left unspecified
// (the legacy descending param / single-key default). Terms that carry an
// explicit per-key direction are untouched. A nil fallback leaves every
// unspecified term at its canonical default.
func ApplyFallbackDirection(keys []db.SortKey, descending *bool) []db.SortKey {
	if descending == nil {
		return keys
	}
	out := make([]db.SortKey, len(keys))
	for i, k := range keys {
		if k.Descending == nil {
			d := *descending
			k.Descending = &d
		}
		out[i] = k
	}
	return out
}

// ResolveSort turns a filter's sort specification into the ordered list of
// columns the query is sorted by. The structured Sort field wins; otherwise the
// legacy OrderBy string (folded with Descending) is parsed. Unknown or duplicate
// keys are dropped defensively so a store never panics on unvalidated input, and
// an empty result falls back to the default recent sort. Callers that must
// reject bad input (the service layer) should validate via ParseSortSpec first.
func ResolveSort(f db.SessionFilter) []db.ResolvedSort {
	terms := f.Sort
	if len(terms) == 0 {
		parsed, err := ParseSortSpec(f.OrderBy)
		if err != nil {
			parsed = nil
		}
		terms = ApplyFallbackDirection(parsed, f.Descending)
	}
	rs := make([]db.ResolvedSort, 0, len(terms))
	seen := make(map[string]bool, len(terms))
	for _, t := range terms {
		sp, ok := db.SessionSortByKey[t.Key]
		if !ok || seen[sp.Key] {
			continue
		}
		seen[sp.Key] = true
		rs = append(rs, db.ResolvedSort{Sort: sp, Desc: sp.ResolveDescending(t.Descending)})
	}
	if len(rs) == 0 {
		sp := db.SessionSortByKey[db.RecentSortKey]
		desc := sp.DefaultDescending
		// Preserve the single-key behavior where a legacy Descending override
		// applies to the implicit default recent key (e.g. descending=false with
		// no order_by means recent ascending).
		if len(f.Sort) == 0 && f.Descending != nil {
			desc = *f.Descending
		}
		rs = append(rs, db.ResolvedSort{Sort: sp, Desc: desc})
	}
	return rs
}

// NextSessionCursor builds the pagination token for a page's last row under the
// resolved multi-key sort. Each sort term contributes a typed keyset value. For
// a single-key sort the legacy Sort/Desc/Value fields (and EndedAt for the
// default recent sort) are also populated so cursors stay decodable by readers
// from before multi-key sorting existed.
func NextSessionCursor(last *db.Session, rs []db.ResolvedSort, total int, f db.SessionFilter) db.SessionCursor {
	cur := db.SessionCursor{ID: last.ID, Total: total}
	cur.Keys = make([]db.SessionCursorKey, len(rs))
	for i, r := range rs {
		cur.Keys[i] = db.SessionCursorKey{
			Sort:  r.Sort.Key,
			Desc:  r.Desc,
			Value: r.Sort.CursorValue(last, r.Desc, f),
		}
	}
	if len(rs) == 1 {
		k := cur.Keys[0]
		cur.Sort = k.Sort
		cur.Desc = k.Desc
		cur.Value = k.Value
		if k.Sort == db.RecentSortKey && k.Desc {
			cur.EndedAt = k.Value
		}
	}
	return cur
}

// CursorPredicateValues validates a decoded cursor against the resolved sort and
// returns the typed keyset values, one per term, that the predicate must bind. A
// cursor minted under a different sort (different keys, order, or directions), or
// carrying an unparseable value, is rejected as an invalid cursor rather than
// silently producing wrong pages.
func CursorPredicateValues(cur db.SessionCursor, rs []db.ResolvedSort) ([]any, error) {
	keys := cur.ResolvedKeys()
	if len(keys) != len(rs) {
		return nil, fmt.Errorf("%w: sort mismatch", ErrInvalidCursor)
	}
	vals := make([]any, len(rs))
	for i, r := range rs {
		if keys[i].Sort != r.Sort.Key || keys[i].Desc != r.Desc {
			return nil, fmt.Errorf("%w: sort mismatch", ErrInvalidCursor)
		}
		v, err := typedCursorValue(keys[i].Value, r.Sort.Kind)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrInvalidCursor, err)
		}
		vals[i] = v
	}
	return vals, nil
}

// typedCursorValue parses a cursor's string value into the Go type the keyset
// comparison must bind for this kind. A malformed value is reported so callers
// can surface ErrInvalidCursor rather than a query error.
func typedCursorValue(value string, kind db.ValueKind) (any, error) {
	switch kind {
	case db.KindInt:
		return strconv.ParseInt(value, 10, 64)
	case db.KindReal:
		return strconv.ParseFloat(value, 64)
	default:
		return value, nil
	}
}

// BuildSessionPage trims the extra row and encodes the next page's cursor.
func BuildSessionPage(
	sessions []db.Session,
	total int,
	f db.SessionFilter,
	rs []db.ResolvedSort,
	encode func(db.SessionCursor) (string, error),
) (SessionPage, error) {
	page := SessionPage{Sessions: sessions, Total: total}
	if len(sessions) > f.Limit {
		page.Sessions = sessions[:f.Limit]
		last := &page.Sessions[f.Limit-1]
		next, err := encode(NextSessionCursor(last, rs, total, f))
		if err != nil {
			return SessionPage{}, err
		}
		page.NextCursor = next
	}
	return page, nil
}
