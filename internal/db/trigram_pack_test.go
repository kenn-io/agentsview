package db

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db/trigrampack"
)

func TestTrigramPackerExactnessAgainstFTS5(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	w := d.getWriter()

	for _, stmt := range []string{
		`CREATE VIRTUAL TABLE test_raw_tri USING fts5(content, content='', contentless_delete=1, tokenize='trigram', detail='none')`,
		`CREATE VIRTUAL TABLE test_pack_tri USING fts5(content, content='', contentless_delete=1, tokenize='trigram', detail='none')`,
		`CREATE VIRTUAL TABLE test_raw_vocab USING fts5vocab(test_raw_tri, instance)`,
		`CREATE VIRTUAL TABLE test_pack_vocab USING fts5vocab(test_pack_tri, instance)`,
	} {
		_, err := w.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}

	cases := []struct {
		name           string
		input          string
		expectShrunk   bool
		expectEmptyOut bool
	}{
		{
			name:         "ascii mixed case repetition",
			input:        strings.Repeat("Hello World! HELLO world! Deploy-Window 2026\n", 400),
			expectShrunk: true,
		},
		{
			name:         "pure eulerian cycle",
			input:        strings.Repeat("abcabc", 2000),
			expectShrunk: true,
		},
		{
			name:         "disconnected cycles plus open trails",
			input:        strings.Repeat("xyzxyz ", 500) + strings.Repeat("123123 ", 500) + "unique-tail-end",
			expectShrunk: true,
		},
		{
			name:         "unicode cjk accents and special folds",
			input:        strings.Repeat("Über alles über alles café Café 中文搜索测试 日本語テスト 🚀🎉🔥 ſearch İSTANBUL Kelvin\n", 200),
			expectShrunk: true,
		},
		{
			name:         "embedded nul bytes",
			input:        strings.Repeat("before\x00rare-needle\x00mid\x00after\n", 500),
			expectShrunk: true,
		},
		{
			name:         "invalid utf8 bytes",
			input:        strings.Repeat("prefix foo\xffbar baz\xfequx suffix\n", 500),
			expectShrunk: true,
		},
		{
			// SQLite reads a stray continuation byte as its own code point
			// (0x80-0xBF), an overlong pair as one U+FFFD, and a lead byte
			// cut off by NUL as U+FFFD followed by a separate stray byte.
			name:         "utf8 sequences go and sqlite decode differently",
			input:        strings.Repeat("ab\x80cd \xc1\x81xy \xc3\x00\xa9z \xe2\x82\xac\x80\x80q\n", 500),
			expectShrunk: true,
		},
		{
			name:         "input containing sentinel bytes",
			input:        strings.Repeat("alpha\x01beta\x01\x01gamma\n", 500),
			expectShrunk: true,
		},
		{
			name:           "all nul bytes",
			input:          strings.Repeat("\x00", 10000),
			expectShrunk:   true,
			expectEmptyOut: true,
		},
	}

	// Reuse one packer across every case to verify state resets cleanly between documents.
	pk := trigrampack.New()
	for i, tc := range cases {
		rowid := int64(i + 1)
		packed := pk.Pack(tc.input)
		if tc.expectShrunk {
			assert.Less(t, len(packed), len(tc.input), tc.name)
		}
		if tc.expectEmptyOut {
			assert.Empty(t, packed, tc.name)
		}
		_, err := w.ExecContext(ctx, `INSERT INTO test_raw_tri(rowid, content) VALUES(?, ?)`, rowid, tc.input)
		require.NoError(t, err, tc.name)
		if len(packed) >= 3 {
			_, err = w.ExecContext(ctx, `INSERT INTO test_pack_tri(rowid, content) VALUES(?, ?)`, rowid, packed)
			require.NoError(t, err, tc.name)
		}
	}

	var missing int
	require.NoError(t, w.QueryRowContext(ctx, `
		SELECT count(*) FROM (
			SELECT DISTINCT term, doc FROM test_raw_vocab
			EXCEPT
			SELECT DISTINCT term, doc FROM test_pack_vocab
		)`).Scan(&missing))
	assert.Zero(t, missing, "packed index must not drop any trigram present in raw text")

	var extraNonSentinel int
	require.NoError(t, w.QueryRowContext(ctx, `
		SELECT count(*) FROM (
			SELECT DISTINCT term, doc FROM test_pack_vocab WHERE instr(term, char(1)) = 0
			EXCEPT
			SELECT DISTINCT term, doc FROM test_raw_vocab
		)`).Scan(&extraNonSentinel))
	assert.Zero(t, extraNonSentinel, "packed index must not introduce non-sentinel false trigrams")

	_, err := w.ExecContext(ctx, `INSERT INTO test_pack_tri(test_pack_tri) VALUES('integrity-check')`)
	require.NoError(t, err)
}

func TestToolSubstringBuildLargePackedSearchAndConfigReset(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := testDB(t)
	seedSearchSession(t, d, "s1", "proj", [][2]string{{"assistant", "running"}})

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
	_, err := d.getWriter().ExecContext(ctx, `WITH n(i) AS (VALUES(1),(2),(3),(4),(5))
		INSERT INTO tool_calls(message_id, session_id, tool_name, category, input_json, result_content)
		SELECT m.id, m.session_id, 'Bash', 'Bash',
			CASE WHEN i=1 THEN ? WHEN i=2 THEN '' ELSE 'other-input' END,
			CASE WHEN i=1 THEN ? WHEN i=2 THEN 'xy' ELSE '' END
		FROM messages m, n WHERE m.session_id='s1'`, repetitiveLog, repetitiveLog)
	require.NoError(t, err)
	_, err = d.getWriter().ExecContext(ctx, `WITH n(i) AS (VALUES(1),(2),(3),(4),(5))
		INSERT INTO tool_result_events(session_id, tool_call_message_ordinal, tool_use_id, source, status, content, content_length, event_index)
		SELECT 's1', 0, '', 'stdout', 'success',
			CASE WHEN i=1 THEN ? WHEN i=2 THEN ? ELSE 'other-event' END,
			CASE WHEN i=1 THEN length(?) WHEN i=2 THEN length(?) ELSE 11 END, i
		FROM n`, diverseBody, strings.Repeat("\x00", 10000), diverseBody, strings.Repeat("\x00", 10000))
	require.NoError(t, err)

	require.NoError(t, d.DropFTS(ctx))
	require.NoError(t, d.RebuildFTS(ctx))
	require.True(t, hasToolSubstringIndex(ctx, d.getReader()))

	// Verify FTS5 config was restored to defaults on all three tables.
	for _, f := range toolSubstringFields {
		var hashSize, automerge int
		require.NoError(t, d.getReader().QueryRow(ctx,
			fmt.Sprintf("SELECT CAST(v AS INTEGER) FROM %s_config WHERE k='hashsize'", f.index),
		).Scan(&hashSize), f.index)
		require.NoError(t, d.getReader().QueryRow(ctx,
			fmt.Sprintf("SELECT CAST(v AS INTEGER) FROM %s_config WHERE k='automerge'", f.index),
		).Scan(&automerge), f.index)
		assert.Equal(t, toolSubstringDefaultHashSize, hashSize, f.index)
		assert.Equal(t, toolSubstringDefaultAutomerge, automerge, f.index)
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
		f := ContentSearchFilter{Pattern: tc.pattern, Sources: tc.sources, Limit: 10}
		candidates, err := testSubstringCandidates(t, d, ctx, f, []string{tc.pattern})
		require.NoError(t, err)
		if tc.sources[0] == "tool_input" {
			require.NotEmpty(t, candidates.toolInput.sql, tc.pattern)
		} else {
			require.NotEmpty(t, candidates.toolEvent.sql+candidates.toolResult.sql, tc.pattern)
		}
		assert.Len(t, substringHits(t, d, f), tc.want, tc.pattern)
	}

	// Verify live triggers cleanly update/delete packed rows and handle <3 <-> >=3 transitions.
	_, err = d.getWriter().ExecContext(ctx, `UPDATE tool_result_events SET content='replaced-event-needle' WHERE session_id='s1' AND event_index=1`)
	require.NoError(t, err)
	assert.Empty(t, substringHits(t, d, ContentSearchFilter{Pattern: "unique-diverse-needle", Sources: []string{"tool_result"}, Limit: 10}))
	assert.Len(t, substringHits(t, d, ContentSearchFilter{Pattern: "replaced-event-needle", Sources: []string{"tool_result"}, Limit: 10}), 1)

	// Transition an initially short (<3 char) row to >=3 chars and back to <3 chars.
	_, err = d.getWriter().ExecContext(ctx, `UPDATE tool_calls SET result_content='grown-result-needle' WHERE session_id='s1' AND result_content='xy'`)
	require.NoError(t, err)
	assert.Len(t, substringHits(t, d, ContentSearchFilter{Pattern: "grown-result-needle", Sources: []string{"tool_result"}, Limit: 10}), 1)
	_, err = d.getWriter().ExecContext(ctx, `UPDATE tool_calls SET result_content='z' WHERE session_id='s1' AND result_content='grown-result-needle'`)
	require.NoError(t, err)
	assert.Empty(t, substringHits(t, d, ContentSearchFilter{Pattern: "grown-result-needle", Sources: []string{"tool_result"}, Limit: 10}))

	for _, f := range toolSubstringFields {
		_, err := d.getWriter().ExecContext(ctx, fmt.Sprintf("INSERT INTO %[1]s(%[1]s) VALUES('integrity-check')", f.index))
		require.NoError(t, err, f.index)
	}
}
