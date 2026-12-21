package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLiteralPlainSourcesPrefilter(t *testing.T) {
	d := testDB(t)
	seedSearchSession(t, d, "literal-scope", "synthetic", [][2]string{{"user", "needle"}, {"assistant", "unrelated"}})
	_, err := d.getWriter().Exec(t.Context(), `UPDATE messages SET thinking_text = content WHERE session_id = 'literal-scope'`)
	require.NoError(t, err)
	snapshot, err := d.BeginMessageSnapshot(t.Context())
	require.NoError(t, err)
	defer snapshot.Close()
	for _, source := range []string{"messages", "thinking"} {
		t.Run(source, func(t *testing.T) {
			f := ContentSearchFilter{Mode: "literal", Pattern: "needle", Sources: []string{source}, SessionID: "literal-scope", Limit: 10}
			scope, args := sessionScopeSubquery(f)
			rows, err := regexCandidateRows(t.Context(), snapshot.tx, f, nil, scope, args, substringCandidateFilters{})
			require.NoError(t, err)
			defer rows.Close()
			count := 0
			for rows.Next() {
				count++
			}
			require.NoError(t, rows.Err())
			assert.Equal(t, 1, count, "plain text candidates must exclude bodies without the literal pattern")
		})
	}
}
