package db_test

import (
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSessionDateRangePredicatesSkippedMidnight(t *testing.T) {
	t.Parallel()
	b := db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
	b.SessionDateRangePredicates("2018-11-04", "2018-11-04", "America/Sao_Paulo", func(col string) string { return col })
	assert.Equal(t, []any{"2018-11-04T03:00:00Z", "2018-11-05T02:00:00Z"}, b.Args())

	b = db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
	b.SessionDateRangePredicates("2018-11-03", "2018-11-03", "America/Sao_Paulo", func(col string) string { return col })
	assert.Equal(t, []any{"2018-11-03T03:00:00Z", "2018-11-04T03:00:00Z"}, b.Args())
}

// branchPairClauseArgsForTest renders BranchPairPredicate with "?"
// placeholders, appending bound values to args.
func branchPairClauseArgsForTest(
	projectCol, branchCol, tokens string, args []any,
) (string, []any) {
	clause := db.BranchPairPredicate(
		projectCol, branchCol, tokens,
		func(v string) string {
			args = append(args, v)
			return "?"
		})
	return clause, args
}

func TestBranchPairClauseArgsAcceptsBranchNamesAndLegacyPairs(t *testing.T) {
	t.Parallel()
	tokens := "main" + db.BranchListSep +
		db.EncodeBranchFilterToken("alpha", "legacy") + db.BranchListSep +
		db.NoBranchFilterToken

	got, args := branchPairClauseArgsForTest("project", "git_branch", tokens, nil)

	assert.Equal(t,
		"(git_branch = ? OR ((project = ? AND git_branch = ?) OR git_branch = ?))",
		coretest.NormalizeSQL(got))
	assert.Equal(t, []any{"main", "alpha", "legacy", ""}, args)
}

func TestBranchPairClauseArgsTreatsLegacyPrintableSentinelsAsBranchNames(t *testing.T) {
	t.Parallel()
	got, args := branchPairClauseArgsForTest(
		"project", "git_branch",
		"__agentsview_no_branch__"+db.BranchListSep+
			"__agentsview_no_branch_match__",
		nil,
	)

	assert.Equal(t, "(git_branch = ? OR git_branch = ?)", coretest.NormalizeSQL(got))
	assert.Equal(t, []any{
		"__agentsview_no_branch__", "__agentsview_no_branch_match__",
	}, args)
}

func TestBranchPairClauseArgsMalformedTokenFailsClosed(t *testing.T) {
	t.Parallel()
	got, args := branchPairClauseArgsForTest(
		"project", "git_branch", db.NoBranchMatchToken, nil,
	)

	assert.Equal(t, "1 = 0", coretest.NormalizeSQL(got))
	assert.Empty(t, args)
}

func TestBranchPairClauseArgsNoMatchDiscardsEarlierBindings(t *testing.T) {
	t.Parallel()
	got, args := branchPairClauseArgsForTest(
		"project", "git_branch", "main"+db.BranchListSep+db.NoBranchMatchToken,
		[]any{"existing"},
	)

	assert.Equal(t, "1 = 0", coretest.NormalizeSQL(got))
	assert.Equal(t, []any{"existing"}, args)
}

func TestSessionCursorFragmentsAreParameterized(t *testing.T) {
	cursor := db.SessionCursor{
		EndedAt: "2026-06-08T12:00:00Z",
		ID:      "sess-123",
	}

	tests := []struct {
		name       string
		dialect    db.QueryDialect
		startIndex int
		wantWhere  string
		wantLimit  string
		wantArgs   []any
	}{
		{
			name:       "sqlite",
			dialect:    db.SQLiteQueryDialect(),
			startIndex: 0,
			wantWhere:  `(COALESCE(NULLIF(ended_at, ''), NULLIF(started_at, ''), created_at), id) < (?, ?)`,
			wantLimit:  "LIMIT ? OFFSET ?",
		},
		{
			name:       "postgres",
			dialect:    db.PostgresQueryDialect(),
			startIndex: 20,
			wantWhere:  "(COALESCE(ended_at, started_at, created_at), id) < ($21::timestamptz, $22)",
			wantLimit:  "LIMIT $23 OFFSET $24",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := db.NewQueryBuilder(tt.dialect, tt.startIndex)
			where := b.CursorBeforePredicate(cursor)
			limit := b.LimitOffset(51, 200)

			assert.Equal(t, coretest.NormalizeSQL(tt.wantWhere), coretest.NormalizeSQL(where))
			assert.Equal(t, coretest.NormalizeSQL(tt.wantLimit), coretest.NormalizeSQL(limit))
			assert.Equal(t, []any{cursor.EndedAt, cursor.ID, 51, 200}, b.Args())
		})
	}
}

func TestQueryDialectPredicatesKeepUserValuesParameterized(t *testing.T) {
	userPattern := "secret%' OR 1=1 --"
	userRegex := "(?i)secret.*token"

	tests := []struct {
		name      string
		dialect   db.QueryDialect
		wantLike  string
		wantRegex string
		wantArgs  []any
	}{
		{
			name:      "sqlite",
			dialect:   db.SQLiteQueryDialect(),
			wantLike:  "body LIKE ? ESCAPE '\\'",
			wantRegex: "body REGEXP ?",
			wantArgs:  []any{"%" + db.EscapeLikePattern(userPattern) + "%", userRegex},
		},
		{
			name:      "postgres",
			dialect:   db.PostgresQueryDialect(),
			wantLike:  "body ILIKE $1 ESCAPE E'\\\\'",
			wantRegex: "body ~* $2",
			wantArgs:  []any{"%" + db.EscapeLikePattern(userPattern) + "%", userRegex},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := db.NewQueryBuilder(tt.dialect, 0)
			like := b.ContainsPredicate("body", userPattern)
			regex := b.RegexPredicate("body", userRegex)

			assert.Equal(t, coretest.NormalizeSQL(tt.wantLike), coretest.NormalizeSQL(like))
			assert.Equal(t, coretest.NormalizeSQL(tt.wantRegex), coretest.NormalizeSQL(regex))
			assert.Equal(t, tt.wantArgs, b.Args())
			assert.NotContains(t, like, userPattern)
			assert.NotContains(t, regex, userRegex)
		})
	}
}

func TestQueryDialectQualifyIdentifier(t *testing.T) {
	t.Parallel()
	assert.Equal(t, `"catalog"."schema"."sessions"`,
		db.PostgresQueryDialect().Qualify("catalog", "schema", "sessions"))
	assert.Equal(t, `"safe_name"`,
		db.PostgresQueryDialect().Qualify("", "", "safe_name"))

	require.Panics(t, func() {
		db.SQLiteQueryDialect().Qualify("", "", `sessions"; DROP TABLE sessions; --`)
	})
}

func TestQueryDialectPosition(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "position('needle' in content)", db.PostgresQueryDialect().Position("content", "'needle'"))
	assert.Equal(t, "position(content, 'needle')", db.ClickHouseQueryDialect().Position("content", "'needle'"))
	assert.PanicsWithValue(t, "SQL position is unsupported for dialect missing", func() {
		db.QueryDialect{Name: "missing"}.Position("content", "'needle'")
	})
}
