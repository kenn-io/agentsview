package listingdb_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/listingdb"
)

// resolvedFor builds the resolved sort terms for a spec string, for renderer
// tests that need the []ResolvedSort the stores pass to the query builder.
func resolvedFor(t *testing.T, spec string) []db.ResolvedSort {
	t.Helper()
	keys, err := listingdb.ParseSortSpec(spec)
	require.NoError(t, err)
	return listingdb.ResolveSort(db.SessionFilter{Sort: keys})
}

// TestOrderByClause_MultiKey locks the multi-column ORDER BY rendering,
// including the implicit id tie-breaker in the last term's direction.
func TestOrderByClause_MultiKey(t *testing.T) {
	t.Parallel()
	rs := resolvedFor(t, "messages:asc,started:desc")

	b := db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
	assert.Equal(t,
		"ORDER BY message_count ASC, "+
			"rtrim(COALESCE(NULLIF(started_at, ''), created_at), 'Z0.') DESC, id DESC",
		b.OrderByClause(rs, db.SessionFilter{}))

	bpg := db.NewQueryBuilder(db.PostgresQueryDialect(), 0)
	assert.Equal(t,
		"ORDER BY message_count ASC, "+
			"COALESCE(started_at, created_at) DESC, id DESC",
		bpg.OrderByClause(rs, db.SessionFilter{}))
}

// TestOrderByClause_IDOnly keeps the single id-sort form free of a duplicate id
// tie-breaker.
func TestOrderByClause_IDOnly(t *testing.T) {
	t.Parallel()
	rs := resolvedFor(t, "id:desc")
	b := db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
	assert.Equal(t, "ORDER BY id DESC", b.OrderByClause(rs, db.SessionFilter{}))
}

// TestCursorPredicate_MultiKey locks the lexicographic OR-expansion that backs
// keyset pagination under mixed per-key directions, plus the per-kind casts.
func TestCursorPredicate_MultiKey(t *testing.T) {
	t.Parallel()
	rs := resolvedFor(t, "messages:asc,started:desc")
	values := []any{int64(5), "2024-01-01T00:00:00Z"}

	b := db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
	gotSQLite := b.CursorPredicate(rs, db.SessionFilter{}, values, "sid")
	assert.Equal(t, "((message_count > ?) OR "+
		"(message_count = ? AND "+
		"rtrim(COALESCE(NULLIF(started_at, ''), created_at), 'Z0.') < rtrim(?, 'Z0.')) OR "+
		"(message_count = ? AND "+
		"rtrim(COALESCE(NULLIF(started_at, ''), created_at), 'Z0.') = rtrim(?, 'Z0.') AND id < ?))",
		gotSQLite)
	// Six bound params: one comparison at level 0, two at level 1, three at
	// level 2 (the id tie-break being the last).
	assert.Len(t, b.Args(), 6)

	bpg := db.NewQueryBuilder(db.PostgresQueryDialect(), 0)
	gotPG := bpg.CursorPredicate(rs, db.SessionFilter{}, values, "sid")
	assert.Equal(t, "((message_count > $1::bigint) OR "+
		"(message_count = $2::bigint AND "+
		"COALESCE(started_at, created_at) < $3::timestamptz) OR "+
		"(message_count = $4::bigint AND "+
		"COALESCE(started_at, created_at) = $5::timestamptz AND id < $6))",
		gotPG)
}

// TestCursorPredicate_SingleKeyEquivalentToRowValue documents that the
// single-key OR-expansion is the logical equivalent of the previous row-value
// comparison: value-compare OR (equal AND id-compare).
func TestCursorPredicate_SingleKeyRecent(t *testing.T) {
	t.Parallel()
	rs := resolvedFor(t, "recent:desc")
	b := db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
	got := b.CursorPredicate(rs, db.SessionFilter{}, []any{"2024-05-01T00:00:00Z"}, "sid")
	const activity = "rtrim(COALESCE(NULLIF(ended_at, ''), (SELECT m.timestamp FROM messages m" +
		" WHERE m.session_id = sessions.id AND m.timestamp != '' ORDER BY rtrim(m.timestamp, 'Z0.') DESC, m.timestamp DESC LIMIT 1)," +
		" NULLIF(started_at, ''), created_at), 'Z0.')"
	assert.Equal(t,
		"(("+activity+" < rtrim(?, 'Z0.')) OR ("+activity+" = rtrim(?, 'Z0.') AND id < ?))",
		got)
}
