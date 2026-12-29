package analyticsdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestClickHouseRecentFileActivityCategoryAndSessionCounts(t *testing.T) {
	t.Parallel()
	b := db.NewQueryBuilder(db.ClickHouseQueryDialect(), 0)
	query := BuildRecentFileActivityQuery(NormalizeRecentFileActivityParams(RecentFileActivityParams{
		Category: "Read", Project: "proj", Search: "src/", Limit: 1, Offset: 2,
	}), b, "activity_paths AS paths")

	assert.Contains(t, query, "tc.category = ?")
	assert.NotContains(t, query, "tc.category IN")
	assert.Contains(t, coretest.NormalizeSQL(query), "toInt64(uniqExact(session_id)) AS session_count FROM ranked GROUP BY project, path_key")
	assert.Equal(t, []any{"Read", "proj", 1, 2, 20, 20}, b.Args())
}
