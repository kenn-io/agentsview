package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestRegexLiteralFilter(t *testing.T) {
	t.Parallel()
	b := NewQueryBuilder(ClickHouseQueryDialect(), 0)
	assert.Empty(t, b.RegexLiteralFilter("body", nil))
	assert.Equal(t, "AND body ILIKE ? AND body ILIKE ?", normalizeSQL(b.RegexLiteralFilter("body", []RegexText{{Text: `a%_\b`}, {Text: "fold", Fold: true}})))
	assert.Equal(t, []any{`%a\%\_\\b%`, "%fold%"}, b.Args())
}
