package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestRegexLiteralFilter(t *testing.T) {
	t.Parallel()
	b := db.NewQueryBuilder(db.ClickHouseQueryDialect(), 0)
	assert.Empty(t, b.RegexLiteralFilter("body", nil))
	assert.Equal(t, "AND body ILIKE ? AND body ILIKE ?", coretest.NormalizeSQL(b.RegexLiteralFilter("body", []db.RegexText{{Text: `a%_\b`}, {Text: "fold", Fold: true}})))
	assert.Equal(t, []any{`%a\%\_\\b%`, "%fold%"}, b.Args())
}
