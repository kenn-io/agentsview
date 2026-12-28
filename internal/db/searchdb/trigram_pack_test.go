package searchdb

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestToolSubstringBuildLargePackedSearchAndConfigReset(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	coretest.SeedSearchSession(t, d.DB, "s1", "proj", [][2]string{{"assistant", "running"}})

	// Generate a >64 KiB packed document (lots of distinct trigrams) so the build
	// exercises the raised hashsize/automerge path and verifies restoration on finish.
	var diverse strings.Builder
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789_-/.:;=+!@#$%^&*()"
	for a := range 36 {
		for b := range 36 {
			for c := range 22 {
				diverse.WriteByte(chars[a])
				diverse.WriteByte(chars[b])
				diverse.WriteByte(chars[c])
				diverse.WriteByte(' ')
			}
		}
	}
	diverseBody := diverse.String() + " unique-diverse-needle " + diverse.String()
	repetitiveLog := strings.Repeat("INFO handler=sync status=ok bytes=1024\n", 1000) + "unique-log-needle\n"

	// Insert enough filler rows so the index is selective (<= 1/4 rows match).
	_, err := d.Writer().ExecContext(ctx, `WITH n(i) AS (VALUES(1),(2),(3),(4),(5))
		INSERT INTO tool_calls(message_id, session_id, tool_name, category, input_json, result_content)
		SELECT m.id, m.session_id, 'Bash', 'Bash',
			CASE WHEN i=1 THEN ? WHEN i=2 THEN '' ELSE 'other-input' END,
			CASE WHEN i=1 THEN ? WHEN i=2 THEN 'xy' ELSE '' END
		FROM messages m, n WHERE m.session_id='s1'`, repetitiveLog, repetitiveLog)
	require.NoError(t, err)
	_, err = d.Writer().ExecContext(ctx, `WITH n(i) AS (VALUES(1),(2),(3),(4),(5))
		INSERT INTO tool_result_events(session_id, tool_call_message_ordinal, tool_use_id, source, status, content, content_length, event_index)
		SELECT 's1', 0, '', 'stdout', 'success',
			CASE WHEN i=1 THEN ? WHEN i=2 THEN ? ELSE 'other-event' END,
			CASE WHEN i=1 THEN length(?) WHEN i=2 THEN length(?) ELSE 11 END, i
		FROM n`, diverseBody, strings.Repeat("\x00", 10000), diverseBody, strings.Repeat("\x00", 10000))
	require.NoError(t, err)

	require.NoError(t, d.DropFTS(ctx))
	require.NoError(t, d.RebuildFTS(ctx))
	require.True(t, db.HasToolSubstringIndex(ctx, d.Reader()))

	// Verify FTS5 config was restored to defaults on all three tables.
	for _, f := range db.ToolSubstringFields {
		var hashSize, automerge int
		require.NoError(t, d.Reader().QueryRow(ctx,
			fmt.Sprintf("SELECT CAST(v AS INTEGER) FROM %s_config WHERE k='hashsize'", f.Index),
		).Scan(&hashSize), f.Index)
		require.NoError(t, d.Reader().QueryRow(ctx,
			fmt.Sprintf("SELECT CAST(v AS INTEGER) FROM %s_config WHERE k='automerge'", f.Index),
		).Scan(&automerge), f.Index)
		assert.Equal(t, db.ToolSubstringDefaultHashSize, hashSize, f.Index)
		assert.Equal(t, db.ToolSubstringDefaultAutomerge, automerge, f.Index)
	}

	// Verify indexed search finds both packed needles.
	for _, tc := range []struct {
		pattern string
		sources []string
		want    int
	}{
		{"unique-log-needle", []string{"tool_input"}, 1},
		{"unique-log-needle", []string{"tool_result"}, 1},
		{"unique-diverse-needle", []string{"tool_result"}, 1},
	} {
		f := db.ContentSearchFilter{Pattern: tc.pattern, Sources: tc.sources, Limit: 10}
		candidates, err := coretest.TestSubstringCandidates(t, d.DB, ctx, f, []string{tc.pattern})
		require.NoError(t, err)
		if tc.sources[0] == "tool_input" {
			require.NotEmpty(t, candidates.ToolInput.SQL, tc.pattern)
		} else {
			require.NotEmpty(t, candidates.ToolEvent.SQL+candidates.ToolResult.SQL, tc.pattern)
		}
		assert.Len(t, substringHits(t, d, f), tc.want, tc.pattern)
	}

	// Verify live triggers cleanly update/delete packed rows and handle <3 <-> >=3 transitions.
	_, err = d.Writer().ExecContext(ctx, `UPDATE tool_result_events SET content='replaced-event-needle' WHERE session_id='s1' AND event_index=1`)
	require.NoError(t, err)
	assert.Empty(t, substringHits(t, d, db.ContentSearchFilter{Pattern: "unique-diverse-needle", Sources: []string{"tool_result"}, Limit: 10}))
	assert.Len(t, substringHits(t, d, db.ContentSearchFilter{Pattern: "replaced-event-needle", Sources: []string{"tool_result"}, Limit: 10}), 1)

	// Transition an initially short (<3 char) row to >=3 chars and back to <3 chars.
	_, err = d.Writer().ExecContext(ctx, `UPDATE tool_calls SET result_content='grown-result-needle' WHERE session_id='s1' AND result_content='xy'`)
	require.NoError(t, err)
	assert.Len(t, substringHits(t, d, db.ContentSearchFilter{Pattern: "grown-result-needle", Sources: []string{"tool_result"}, Limit: 10}), 1)
	_, err = d.Writer().ExecContext(ctx, `UPDATE tool_calls SET result_content='z' WHERE session_id='s1' AND result_content='grown-result-needle'`)
	require.NoError(t, err)
	assert.Empty(t, substringHits(t, d, db.ContentSearchFilter{Pattern: "grown-result-needle", Sources: []string{"tool_result"}, Limit: 10}))

	for _, f := range db.ToolSubstringFields {
		_, err := d.Writer().ExecContext(ctx, fmt.Sprintf("INSERT INTO %[1]s(%[1]s) VALUES('integrity-check')", f.Index))
		require.NoError(t, err, f.Index)
	}
}
