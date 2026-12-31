// ABOUTME: session-list sort registry — maps the public --sort/?order_by keys
// ABOUTME: to dialect-aware ORDER BY expressions and keyset cursor values.
package db

import (
	"math"
	"slices"
	"strconv"
	"strings"
)

// ValueKind classifies a sort column's value so the keyset cursor can bind it
// with the right Go type and per-dialect cast. SQLite relies on this to avoid
// type-affinity surprises (an integer column compared against a bound string
// always sorts below it); PostgreSQL relies on it for ::bigint / ::timestamptz
// casts on numbered placeholders.
type ValueKind int

const (
	kindTimestamp ValueKind = iota // ISO-8601 text / timestamptz
	KindInt
	KindReal
	kindText
)

// Sentinels make a nullable sort column non-null inside the keyset comparison
// so the row-value predicate is always well-defined and NULLs land last in both
// directions, identically across backends. They sit far outside any real value;
// the SQL literal and the Go value must be numerically equal (string form is
// internal to the cursor token).
const (
	sentinelIntDescSQL  = "-9223372036854775808" // math.MinInt64
	sentinelIntAscSQL   = "9223372036854775807"  // math.MaxInt64
	sentinelRealDescSQL = "-1e18"
	sentinelRealAscSQL  = "1e18"
)

// SessionSort describes one orderable column for `session list`. It is exported
// so the PostgreSQL and ClickHouse stores render ordering and keyset pagination from
// this single source of truth rather than duplicating ORDER BY strings.
type SessionSort struct {
	Key               string
	Kind              ValueKind
	DefaultDescending bool
	// nullable marks columns with no natural non-null fallback (health,
	// context-pressure); their order expression is wrapped in a direction-aware
	// sentinel COALESCE so NULLs sort last.
	nullable bool
	// expr renders the (possibly nullable) SQL expression for this sort. It
	// receives the builder so the secrets sort can add bind parameters for its
	// version-aware CASE, and the filter so it can mirror the active scanner
	// rule versions. Timestamp sorts use the dialect's empty-string-aware
	// wrapping; most sorts are a plain column name shared across backends.
	Expr func(b *QueryBuilder, f SessionFilter) string
	// value returns the row's sort value formatted as the cursor stores it, plus
	// ok=false when the underlying column is NULL. It receives the filter so the
	// secrets sort encodes the same version-gated value it sorts by.
	value func(s *Session, f SessionFilter) (string, bool)
}

// orderExpr renders the non-null SQL expression used in both ORDER BY and the
// keyset cursor predicate for the resolved direction. It may add bind
// parameters to b, so callers must render it at its textual position.
func (sp SessionSort) orderExpr(b *QueryBuilder, desc bool, f SessionFilter) string {
	e := sp.Expr(b, f)
	if sp.nullable {
		e = "COALESCE(" + e + ", " + sentinelLiteral(sp.Kind, desc) + ")"
	}
	return e
}

// CursorValue returns the string-encoded comparison value for a page's last
// row, substituting the matching sentinel when the column is NULL.
func (sp SessionSort) CursorValue(s *Session, desc bool, f SessionFilter) string {
	if v, ok := sp.value(s, f); ok {
		return v
	}
	return sentinelGoString(sp.Kind, desc)
}

// ResolveDescending returns the effective direction: the key's canonical default
// unless the caller supplied an explicit override.
func (sp SessionSort) ResolveDescending(descending *bool) bool {
	if descending != nil {
		return *descending
	}
	return sp.DefaultDescending
}

// SortKey is one ordered sort term for a SessionFilter: a registry key with an
// optional direction override. A nil Descending means the key's canonical
// default direction applies (recent is descending; every other key ascending).
type SortKey struct {
	Key        string
	Descending *bool
}

// ResolvedSort pairs a registered SessionSort with the concrete direction
// resolved for one term, after applying any per-key override or fallback.
type ResolvedSort struct {
	Sort SessionSort
	Desc bool
}

// FormatSortSpec renders sort terms back into the canonical --sort/?order_by
// string. A term with an explicit direction renders "key:asc"/"key:desc"; a term
// left at its canonical default renders the bare key.
func FormatSortSpec(keys []SortKey) string {
	parts := make([]string, len(keys))
	for i, k := range keys {
		switch {
		case k.Descending == nil:
			parts[i] = k.Key
		case *k.Descending:
			parts[i] = k.Key + ":desc"
		default:
			parts[i] = k.Key + ":asc"
		}
	}
	return strings.Join(parts, ",")
}

// appendIDTiebreaker ensures the ordered columns end with the unique id column
// so keyset pagination is deterministic. When id is already an explicit sort
// term the list is returned unchanged; otherwise id is appended in the last
// term's direction (the tie-breaker behavior id has always had).
func appendIDTiebreaker(rs []ResolvedSort) []ResolvedSort {
	for _, r := range rs {
		if r.Sort.Key == "id" {
			return rs
		}
	}
	out := make([]ResolvedSort, len(rs), len(rs)+1)
	copy(out, rs)
	return append(out, ResolvedSort{Sort: SessionSortByKey["id"], Desc: rs[len(rs)-1].Desc})
}

func sentinelLiteral(kind ValueKind, desc bool) string {
	switch kind {
	case KindReal:
		if desc {
			return sentinelRealDescSQL
		}
		return sentinelRealAscSQL
	default:
		if desc {
			return sentinelIntDescSQL
		}
		return sentinelIntAscSQL
	}
}

// sentinelGoString returns the cursor-encoded form of the sentinel, numerically
// equal to sentinelLiteral so a NULL row's cursor compares equal to a NULL row's
// COALESCE result on the next page.
func sentinelGoString(kind ValueKind, desc bool) string {
	switch kind {
	case KindReal:
		if desc {
			return strconv.FormatFloat(-1e18, 'g', -1, 64)
		}
		return strconv.FormatFloat(1e18, 'g', -1, 64)
	default:
		if desc {
			return strconv.FormatInt(math.MinInt64, 10)
		}
		return strconv.FormatInt(math.MaxInt64, 10)
	}
}

func tsValue(s *Session, _ SessionFilter) (string, bool) {
	if s.ListedActivity() != "" {
		return s.ListedActivity(), true
	}
	v := s.CreatedAt
	if s.StartedAt != nil && *s.StartedAt != "" {
		v = *s.StartedAt
	}
	if s.EndedAt != nil && *s.EndedAt != "" {
		v = *s.EndedAt
	}
	return v, true
}

func startedValue(s *Session, _ SessionFilter) (string, bool) {
	if s.StartedAt != nil && *s.StartedAt != "" {
		return *s.StartedAt, true
	}
	return s.CreatedAt, true
}

func intValue(get func(*Session) int) func(*Session, SessionFilter) (string, bool) {
	return func(s *Session, _ SessionFilter) (string, bool) {
		return strconv.Itoa(get(s)), true
	}
}

func recentExpr(b *QueryBuilder, _ SessionFilter) string {
	return b.Dialect.Instant(b.Dialect.lastActivity())
}

func startedExpr(b *QueryBuilder, _ SessionFilter) string {
	return b.Dialect.Instant("COALESCE(" + b.Dialect.timestampExpr("started_at") + ", created_at)")
}

func plainExpr(col string) func(*QueryBuilder, SessionFilter) string {
	return func(*QueryBuilder, SessionFilter) string { return col }
}

// secretsExpr orders by the same secret count the service layer displays: when
// active scanner rule versions are known, counts from stale versions are gated
// to 0 (matching hideStaleSecretCount), so sessions shown with 0 secrets do not
// rank above sessions with current findings. With no versions (raw db callers),
// it falls back to the raw column, mirroring the HasSecret filter's convention.
func secretsExpr(b *QueryBuilder, f SessionFilter) string {
	versions := nonEmpty(f.SecretsRulesVersions)
	if len(versions) == 0 {
		return "secret_leak_count"
	}
	return "CASE WHEN " + InPredicate("secrets_rules_version", versions, b) +
		" THEN secret_leak_count ELSE 0 END"
}

func secretsValue(s *Session, f SessionFilter) (string, bool) {
	n := s.SecretLeakCount
	versions := nonEmpty(f.SecretsRulesVersions)
	if len(versions) > 0 && !slices.Contains(versions, s.SecretsRulesVersion) {
		n = 0
	}
	return strconv.Itoa(n), true
}

// sessionSorts is the allow-list of session-list sort keys, in display order.
// The keys here are kept documented on the huma order_by param by
// TestSortKeysDocumented / TestSortKeysDocOmitsStaleKeys (internal/server).
var sessionSorts = []SessionSort{
	{Key: "recent", Kind: kindTimestamp, DefaultDescending: true, Expr: recentExpr, value: tsValue},
	{Key: "started", Kind: kindTimestamp, Expr: startedExpr, value: startedValue},
	{Key: "messages", Kind: KindInt, Expr: plainExpr("message_count"), value: intValue(func(s *Session) int { return s.MessageCount })},
	{Key: "user-messages", Kind: KindInt, Expr: plainExpr("user_message_count"), value: intValue(func(s *Session) int { return s.UserMessageCount })},
	{Key: "output-tokens", Kind: KindInt, Expr: plainExpr("total_output_tokens"), value: intValue(func(s *Session) int { return s.TotalOutputTokens })},
	{Key: "peak-context", Kind: KindInt, Expr: plainExpr("peak_context_tokens"), value: intValue(func(s *Session) int { return s.PeakContextTokens })},
	{Key: "failures", Kind: KindInt, Expr: plainExpr("tool_failure_signal_count"), value: intValue(func(s *Session) int { return s.ToolFailureSignalCount })},
	{Key: "retries", Kind: KindInt, Expr: plainExpr("tool_retry_count"), value: intValue(func(s *Session) int { return s.ToolRetryCount })},
	{Key: "edit-churn", Kind: KindInt, Expr: plainExpr("edit_churn_count"), value: intValue(func(s *Session) int { return s.EditChurnCount })},
	{Key: "compactions", Kind: KindInt, Expr: plainExpr("compaction_count"), value: intValue(func(s *Session) int { return s.CompactionCount })},
	{Key: "context-pressure", Kind: KindReal, nullable: true, Expr: plainExpr("context_pressure_max"), value: func(s *Session, _ SessionFilter) (string, bool) {
		if s.ContextPressureMax == nil {
			return "", false
		}
		return strconv.FormatFloat(*s.ContextPressureMax, 'g', -1, 64), true
	}},
	{Key: "health", Kind: KindInt, nullable: true, Expr: plainExpr("health_score"), value: func(s *Session, _ SessionFilter) (string, bool) {
		if s.HealthScore == nil {
			return "", false
		}
		return strconv.Itoa(*s.HealthScore), true
	}},
	{Key: "secrets", Kind: KindInt, Expr: secretsExpr, value: secretsValue},
	{Key: "id", Kind: kindText, Expr: plainExpr("id"), value: func(s *Session, _ SessionFilter) (string, bool) { return s.ID, true }},
}

var SessionSortByKey = func() map[string]SessionSort {
	m := make(map[string]SessionSort, len(sessionSorts))
	for _, s := range sessionSorts {
		m[s.Key] = s
	}
	return m
}()

// RecentSortKey is the sort applied when OrderBy is empty; it preserves the
// historical most-recent-activity-first behavior.
const RecentSortKey = "recent"

// DefaultSortKey returns the sort key applied when no sort is requested. The CLI
// uses it to materialize the implicit default so --reverse can flip it even when
// --sort is empty.
func DefaultSortKey() string { return RecentSortKey }

// SessionSortFor resolves a sort key (empty means the default). ok is false for
// unknown keys; callers that have not pre-validated should treat that as the
// default rather than erroring, so the store never panics on bad input.
func SessionSortFor(key string) (SessionSort, bool) {
	if key == "" {
		return SessionSortByKey[RecentSortKey], true
	}
	sp, ok := SessionSortByKey[key]
	if !ok {
		return SessionSortByKey[RecentSortKey], false
	}
	return sp, true
}

// ValidSortKey reports whether key is an accepted session-list sort (empty is
// accepted and means the default).
func ValidSortKey(key string) bool {
	if key == "" {
		return true
	}
	_, ok := SessionSortByKey[key]
	return ok
}

// SortDefaultDescending returns the canonical direction for a sort key, used by
// the CLI to translate --reverse (flip) into an absolute Descending value.
func SortDefaultDescending(key string) bool {
	sp, _ := SessionSortFor(key)
	return sp.DefaultDescending
}

// SortKeys returns the accepted sort keys in display order.
func SortKeys() []string {
	keys := make([]string, len(sessionSorts))
	for i, s := range sessionSorts {
		keys[i] = s.Key
	}
	return keys
}

// NormalizeSessionLimit applies the session list's default and upper bound.
func NormalizeSessionLimit(limit int) int {
	if limit <= 0 || limit > MaxSessionLimit {
		return DefaultSessionLimit
	}
	return limit
}

// SessionPageColumns keeps the cursor time in the same snapshot as the sort.
func (d QueryDialect) SessionPageColumns(columns string, rs []ResolvedSort) (string, bool) {
	if slices.ContainsFunc(rs, func(r ResolvedSort) bool { return r.Sort.Key == "recent" }) {
		return columns + ", " + d.lastActivity(), true
	}
	return columns, false
}
