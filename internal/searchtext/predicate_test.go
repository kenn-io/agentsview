package searchtext_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/search/textmatch/textmatchtest"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/searchtext"
)

// The predicate matches names, branches, and Recall entries.
func TestContainsPredicateFollowsTextMatchExamples(t *testing.T) {
	t.Parallel()
	// db registers the driver with the functions the predicate calls.
	conn, err := sql.Open("agentsview_archive_sqlite3", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	for _, e := range textmatchtest.Examples() {
		b := db.NewQueryBuilder(db.SQLiteQueryDialect(), 0)
		query := "SELECT EXISTS(SELECT 1 FROM (SELECT ? AS body) WHERE " +
			searchtext.ContainsPredicate(b, "body", e.Query) + ")"
		var found bool
		require.NoError(t, conn.QueryRowContext(t.Context(), query,
			append([]any{e.Text}, b.Args()...)...).Scan(&found))
		assert.Equal(t, e.Match, found, "%+q in %+q", e.Query, e.Text)
	}
}
