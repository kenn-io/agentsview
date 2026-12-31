package clickhouse

import (
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/searchdb"
)

func TestContentScopeExactSessionAndBranch(t *testing.T) {
	where, args := contentScope(db.ContentSearchFilter{
		SessionID: "target-session", GitBranchExact: "feature/memory",
	}, "")

	assert.Contains(t, where, "id = ?")
	assert.Contains(t, where, "git_branch = ?")
	assert.NotContains(t, where, "relationship_type NOT IN",
		"an exact session ID must bypass root-session hiding")
	require.Equal(t, []any{"target-session", "feature/memory"}, args)
}

func TestBoundRegexRequiredText(t *testing.T) {
	long := strings.Repeat("a", 511) + "€tail"
	input := []db.RegexText{{Text: long, Fold: true}, {Text: "short"}}
	got := boundRegexRequiredText(input)
	require.Len(t, got, 2)
	assert.Equal(t, strings.Repeat("a", 511), got[0].Text)
	assert.True(t, utf8.ValidString(got[0].Text))
	assert.True(t, got[0].Fold)
	assert.Equal(t, db.RegexText{Text: "short"}, got[1])
}

func TestBoundRegexFilterArguments(t *testing.T) {
	for _, tc := range []struct{ name, pattern string }{
		{"long", `\b` + strings.Repeat("a", 70000)},
		{"escaped", `\b` + regexp.QuoteMeta(strings.Repeat(`%_\`, 500))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			literals := boundRegexRequiredText(searchdb.RegexRequiredText(regexp.MustCompile(tc.pattern)))
			require.Len(t, literals, 1)
			bytes := 0
			for range 4 {
				b := db.NewQueryBuilder(db.ClickHouseQueryDialect(), 0)
				b.RegexLiteralFilter("body", literals)
				for _, arg := range b.Args() {
					bytes += len(arg.(string))
				}
			}
			// The ClickHouse driver may double the bytes again when inlining arguments.
			assert.Less(t, bytes*2, 64*1024)
		})
	}
}
