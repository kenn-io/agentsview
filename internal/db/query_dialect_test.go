package db

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSessionDateRangePredicatesSkippedMidnight(t *testing.T) {
	t.Parallel()
	b := NewQueryBuilder(SQLiteQueryDialect(), 0)
	b.SessionDateRangePredicates("2018-11-04", "2018-11-04", "America/Sao_Paulo", func(col string) string { return col })
	assert.Equal(t, []any{"2018-11-04T03:00:00Z", "2018-11-05T02:00:00Z"}, b.Args())

	b = NewQueryBuilder(SQLiteQueryDialect(), 0)
	b.SessionDateRangePredicates("2018-11-03", "2018-11-03", "America/Sao_Paulo", func(col string) string { return col })
	assert.Equal(t, []any{"2018-11-03T03:00:00Z", "2018-11-04T03:00:00Z"}, b.Args())
}

func encodeBranchFilterTokensForTest(branches ...BranchInfo) string {
	tokens := make([]string, 0, len(branches))
	for _, branch := range branches {
		tokens = append(tokens,
			EncodeBranchFilterToken(branch.Project, branch.Branch))
	}
	return strings.Join(tokens, BranchListSep)
}

// branchPairClauseArgsForTest renders BranchPairPredicate with "?"
// placeholders, appending bound values to args.
func branchPairClauseArgsForTest(
	projectCol, branchCol, tokens string, args []any,
) (string, []any) {
	clause := BranchPairPredicate(
		projectCol, branchCol, tokens,
		func(v string) string {
			args = append(args, v)
			return "?"
		})
	return clause, args
}

func TestBranchPairClauseArgsAcceptsBranchNamesAndLegacyPairs(t *testing.T) {
	t.Parallel()
	tokens := "main" + BranchListSep +
		EncodeBranchFilterToken("alpha", "legacy") + BranchListSep +
		NoBranchFilterToken

	got, args := branchPairClauseArgsForTest("project", "git_branch", tokens, nil)

	assert.Equal(t,
		"(git_branch = ? OR ((project = ? AND git_branch = ?) OR git_branch = ?))",
		normalizeSQL(got))
	assert.Equal(t, []any{"main", "alpha", "legacy", ""}, args)
}

func TestBranchPairClauseArgsTreatsLegacyPrintableSentinelsAsBranchNames(t *testing.T) {
	t.Parallel()
	got, args := branchPairClauseArgsForTest(
		"project", "git_branch",
		"__agentsview_no_branch__"+BranchListSep+
			"__agentsview_no_branch_match__",
		nil,
	)

	assert.Equal(t, "(git_branch = ? OR git_branch = ?)", normalizeSQL(got))
	assert.Equal(t, []any{
		"__agentsview_no_branch__", "__agentsview_no_branch_match__",
	}, args)
}

func TestBranchPairClauseArgsMalformedTokenFailsClosed(t *testing.T) {
	t.Parallel()
	got, args := branchPairClauseArgsForTest(
		"project", "git_branch", NoBranchMatchToken, nil,
	)

	assert.Equal(t, "1 = 0", normalizeSQL(got))
	assert.Empty(t, args)
}

func TestBranchPairClauseArgsNoMatchDiscardsEarlierBindings(t *testing.T) {
	t.Parallel()
	got, args := branchPairClauseArgsForTest(
		"project", "git_branch", "main"+BranchListSep+NoBranchMatchToken,
		[]any{"existing"},
	)

	assert.Equal(t, "1 = 0", normalizeSQL(got))
	assert.Equal(t, []any{"existing"}, args)
}

func TestSessionCursorFragmentsAreParameterized(t *testing.T) {
	cursor := SessionCursor{
		EndedAt: "2026-06-08T12:00:00Z",
		ID:      "sess-123",
	}

	tests := []struct {
		name       string
		dialect    QueryDialect
		startIndex int
		wantWhere  string
		wantLimit  string
		wantArgs   []any
	}{
		{
			name:       "sqlite",
			dialect:    SQLiteQueryDialect(),
			startIndex: 0,
			wantWhere:  `(COALESCE(NULLIF(ended_at, ''), NULLIF(started_at, ''), created_at), id) < (?, ?)`,
			wantLimit:  "LIMIT ? OFFSET ?",
		},
		{
			name:       "postgres",
			dialect:    PostgresQueryDialect(),
			startIndex: 20,
			wantWhere:  "(COALESCE(ended_at, started_at, created_at), id) < ($21::timestamptz, $22)",
			wantLimit:  "LIMIT $23 OFFSET $24",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := NewQueryBuilder(tt.dialect, tt.startIndex)
			where := b.CursorBeforePredicate(cursor)
			limit := b.LimitOffset(51, 200)

			assert.Equal(t, normalizeSQL(tt.wantWhere), normalizeSQL(where))
			assert.Equal(t, normalizeSQL(tt.wantLimit), normalizeSQL(limit))
			assert.Equal(t, []any{cursor.EndedAt, cursor.ID, 51, 200}, b.Args())
		})
	}
}

func TestQueryDialectPredicatesKeepUserValuesParameterized(t *testing.T) {
	userPattern := "secret%' OR 1=1 --"
	userRegex := "(?i)secret.*token"

	tests := []struct {
		name      string
		dialect   QueryDialect
		wantLike  string
		wantRegex string
		wantArgs  []any
	}{
		{
			name:      "sqlite",
			dialect:   SQLiteQueryDialect(),
			wantLike:  "body LIKE ? ESCAPE '\\'",
			wantRegex: "body REGEXP ?",
			wantArgs:  []any{"%" + EscapeLikePattern(userPattern) + "%", userRegex},
		},
		{
			name:      "postgres",
			dialect:   PostgresQueryDialect(),
			wantLike:  "body ILIKE $1 ESCAPE E'\\\\'",
			wantRegex: "body ~* $2",
			wantArgs:  []any{"%" + EscapeLikePattern(userPattern) + "%", userRegex},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := NewQueryBuilder(tt.dialect, 0)
			like := b.ContainsPredicate("body", userPattern)
			regex := b.RegexPredicate("body", userRegex)

			assert.Equal(t, normalizeSQL(tt.wantLike), normalizeSQL(like))
			assert.Equal(t, normalizeSQL(tt.wantRegex), normalizeSQL(regex))
			assert.Equal(t, tt.wantArgs, b.Args())
			assert.NotContains(t, like, userPattern)
			assert.NotContains(t, regex, userRegex)
		})
	}
}

func TestQueryDialectQualifyIdentifier(t *testing.T) {
	t.Parallel()
	assert.Equal(t, `"catalog"."schema"."sessions"`,
		PostgresQueryDialect().Qualify("catalog", "schema", "sessions"))
	assert.Equal(t, `"safe_name"`,
		PostgresQueryDialect().Qualify("", "", "safe_name"))

	require.Panics(t, func() {
		SQLiteQueryDialect().Qualify("", "", `sessions"; DROP TABLE sessions; --`)
	})
}

func normalizeSQL(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func TestQueryDialectPosition(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "position('needle' in content)", PostgresQueryDialect().Position("content", "'needle'"))
	assert.Equal(t, "position(content, 'needle')", ClickHouseQueryDialect().Position("content", "'needle'"))
	assert.PanicsWithValue(t, "SQL position is unsupported for dialect missing", func() {
		QueryDialect{Name: "missing"}.Position("content", "'needle'")
	})
}
