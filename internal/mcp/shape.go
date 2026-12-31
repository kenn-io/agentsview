// ABOUTME: Response-shaping helpers shared by the MCP tools: limit
// ABOUTME: clamping, rune-safe truncation, the
// ABOUTME: self-reference exclusion window, and the role filter.
package mcp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"slices"
	"sort"
	"time"

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/stringutil"
	"go.kenn.io/kit/textcut"
)

const (
	responseBudgetBytes = 12_000

	// activeExclusionWindow is how recently a session must have been
	// active for search tools to exclude it by default. This keeps an
	// agent from retrieving its own in-progress conversation (which
	// agentsview syncs in near-real-time) and chasing its tail.
	activeExclusionWindow = 10 * time.Minute

	defaultMaxCharsPerMessage = 2000
	maxMaxCharsPerMessage     = 20000
	defaultMessageLimit       = 20
	maxMessageLimit           = 100
	defaultSearchLimit        = 10
	maxSearchLimit            = 30
	// maxContentSearchLimit is higher than maxSearchLimit: search_content
	// matches are short snippets, and recall callers page fewer times when
	// a filtered search can return more of them at once.
	maxContentSearchLimit = 50
	contentTotalCap       = 500
	defaultListLimit      = 20
	maxListLimit          = 100

	// overviewTailFetch is how many trailing messages the overview
	// tool fetches to find the last few non-system, role-allowed ones.
	overviewTailFetch = 10
	// overviewLastMessages is how many surfaced messages the overview
	// returns.
	overviewLastMessages = 3
	// overviewMaxChars caps each surfaced overview message.
	overviewMaxChars = 350
	// nameMaxChars caps session display names in list/search results.
	nameMaxChars = 200
	// contextMessageMaxChars caps each search_content context_before/
	// context_after message.
	contextMessageMaxChars = 500
)

// truncate keeps the whole characters of s that fit in max runes, returning
// the (possibly shortened) string and whether truncation occurred.
func truncate(s string, maximum int) (string, bool) {
	if maximum <= 0 {
		return s, false
	}
	prefix := stringutil.TruncateRunes(s, maximum, "")
	return prefix, len(prefix) < len(s)
}

// truncatePage is truncate for a first page that a cursor continues: it uses
// wholePrefix, so the page is never empty.
func truncatePage(s string, maximum int) (string, bool) {
	prefix := wholePrefix(s, maximum)
	return prefix, len(prefix) < len(s)
}

// clampLimit normalizes a requested page size into [1, max], using
// def when the request is unset or out of range.
func clampLimit(requested, def, maximum int) int {
	if requested <= 0 || requested > maximum {
		return def
	}
	return requested
}

// isActiveSince reports whether an RFC3339 timestamp falls within the
// exclusion window ending at now. Unparseable or empty timestamps are
// treated as not active, so such results are kept.
func isActiveSince(ts string, now time.Time) bool {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return false
	}
	return now.Sub(t) < activeExclusionWindow
}

// roleAllowed reports whether a message role passes the filter. An empty
// filter allows user and assistant messages only; tool dumps and system
// messages must be requested explicitly.
func roleAllowed(role string, roles []string) bool {
	if len(roles) == 0 {
		return role == "user" || role == "assistant"
	}
	return slices.Contains(roles, role)
}

// responseSize matches the SDK's escaping and nil collection format.
// A response that does not encode counts as too large, so it never fits.
func responseSize(out any) int {
	data, err := json.Marshal(out, jsontext.EscapeForHTML(true), jsontext.EscapeForJS(true), jsontext.AllowInvalidUTF8(true), json.FormatNilSliceAsNull(true), json.FormatNilMapAsNull(true))
	if err != nil {
		return 1 << 30
	}
	return len(data)
}

// responseBudget reserves space for warnings already observed on the call.
func responseBudget(ctx context.Context) int {
	budget := responseBudgetBytes
	for _, warning := range apiclient.ArchiveWarnings(ctx) {
		budget -= len(apiclient.FormatArchiveWarning(warning))
	}
	return budget
}

// fitsResponse reports whether the encoded response fits the byte budget.
func fitsResponse(ctx context.Context, out any) bool {
	return responseSize(out) <= responseBudget(ctx)
}

// fitPrefix selects the largest fitting prefix and leaves it built.
func fitPrefix(n int, build func(int) bool) int {
	k := sort.Search(n+1, func(i int) bool { return !build(i) })
	k = max(k-1, 0)
	build(k)
	return k
}

// fitText returns the longest prefix of whole characters whose encoded item
// fits its budget.
func fitText(text string, budget int, encode func(string) any) string {
	runes := []rune(text)
	n := sort.Search(len(runes), func(i int) bool {
		return responseSize(encode(string(runes[:i+1]))) > budget
	})
	return wholePrefix(text, n)
}

// wholePrefix keeps the whole characters of s that fit in n runes. It splits a
// single character longer than n, so that paging still advances.
func wholePrefix(s string, n int) string {
	if prefix := textcut.PrefixRunes(s, n); prefix != "" {
		return prefix
	}
	runes := []rune(s)
	return string(runes[:min(n, len(runes))])
}

// fitRows builds the largest fitting page, or one row when none fits, so paging always advances.
func fitRows(n int, build func(int) bool) {
	if !build(n) && fitPrefix(n, build) == 0 {
		build(min(n, 1))
	}
}

// rowWindow spans consecutive lists in the order takeRows visits them.
type rowWindow struct{ skip, left int }

func takeRows[T any](w *rowWindow, rows []T) []T {
	start := min(w.skip, len(rows))
	w.skip -= start
	n := min(w.left, len(rows)-start)
	w.left -= n
	return rows[start : start+n]
}

func fitPage(ctx context.Context, cursor, total int, next **int, build func(rowWindow) any) error {
	if cursor < 0 {
		return errors.New("cursor must not be negative")
	}
	remaining := max(total-cursor, 0)
	fits := func(n int) bool {
		*next = nil
		if n < remaining {
			*next = new(cursor + n)
		}
		return fitsResponse(ctx, build(rowWindow{cursor, n}))
	}
	fitRows(remaining, fits)
	return nil
}
