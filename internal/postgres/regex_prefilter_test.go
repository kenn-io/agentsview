package postgres

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/agentsview/internal/db"
)

func TestRegexPrefilter(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		clause  string
		args    []any
	}{
		{`\bdeadline`, `body ILIKE '%'||$1||'%' ESCAPE E'\\'`, []any{"deadline"}},
		{`(?i)invoice`, `body ~ $1`, []any{"[iI][nN][vV][oO][iI][cC][eE]"}},
		{`\d+`, `body IS NOT NULL`, nil},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			pb := &paramBuilder{}
			assert.Equal(t, tc.clause, pgPrefilterClause("body", db.RegexRequiredText(regexp.MustCompile(tc.pattern)), pb))
			assert.Equal(t, tc.args, pb.args)
		})
	}
	assert.Equal(t, `[aA]\.\\\[\]\^\$ 19`, pgFoldedPattern(`a.\[]^$ 19`))
}
