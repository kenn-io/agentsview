package db

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// seedSubstringSearchBenchmark writes 2,000 sessions of 50 messages with
// 1-3 KB bodies of varied text and thinking text on some assistant turns.
// Every assistant body mentions "handler"; only message 7 of every 100th
// session mentions "deploy-window". A substring search has to find those 20
// rows without reading every body in the archive.
func seedSubstringSearchBenchmark(b *testing.B) *DB {
	b.Helper()
	d := testDB(b)
	ctx := b.Context()
	for _, stmt := range []string{
		`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i < 1999)
		INSERT INTO sessions(id, project, agent, started_at, ended_at, created_at,
			message_count, user_message_count)
		SELECT printf('substr-%04d', i), 'project-' || (i % 20), 'claude',
			strftime('%Y-%m-%dT%H:%M:%SZ', '2026-03-01T00:00:00Z', printf('+%d minutes', i * 60)),
			strftime('%Y-%m-%dT%H:%M:%SZ', '2026-03-01T00:50:00Z', printf('+%d minutes', i * 60)),
			strftime('%Y-%m-%dT%H:%M:%SZ', '2026-03-01T00:00:00Z', printf('+%d minutes', i * 60)),
			50, 25
		FROM n`,
		`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i < 49)
		INSERT INTO messages(session_id, ordinal, role, content, thinking_text,
			timestamp, has_thinking, content_length, model)
		SELECT s.id, n.i,
			CASE WHEN n.i % 2 = 0 THEN 'user' ELSE 'assistant' END,
			CASE WHEN n.i % 2 = 1 THEN 'the handler checks ' ELSE 'please look at ' END
				|| CASE WHEN n.i = 7 AND CAST(substr(s.id, 8) AS INTEGER) % 100 = 0
					THEN 'the deploy-window settings ' ELSE '' END
				|| hex(randomblob(500 + (n.i * 397) % 1000)),
			CASE WHEN n.i % 4 = 1 THEN 'consider ' || hex(randomblob(400)) ELSE '' END,
			strftime('%Y-%m-%dT%H:%M:%SZ', s.started_at, printf('+%d minutes', n.i)),
			CASE WHEN n.i % 4 = 1 THEN 1 ELSE 0 END,
			1000 + (n.i * 397) % 2000,
			CASE WHEN n.i % 2 = 1 THEN 'claude-sonnet-4-5' ELSE '' END
		FROM sessions s CROSS JOIN n`,
		`ANALYZE`,
	} {
		_, err := d.getWriter().Exec(ctx, stmt)
		require.NoError(b, err)
	}
	return d
}

func BenchmarkSearchContentSubstringRareText(b *testing.B) {
	d := seedSubstringSearchBenchmark(b)
	f := ContentSearchFilter{Pattern: "deploy-window", Limit: 50}
	b.ReportAllocs()
	for b.Loop() {
		page, err := d.SearchContent(b.Context(), f)
		require.NoError(b, err)
		require.Len(b, page.Matches, 20)
	}
}

func BenchmarkSearchContentRegexRareText(b *testing.B) {
	d := seedSubstringSearchBenchmark(b)
	f := ContentSearchFilter{Pattern: `deploy-window settings [0-9A-F]+`, Mode: "regex", Limit: 50}
	b.ReportAllocs()
	for b.Loop() {
		page, err := d.SearchContent(b.Context(), f)
		require.NoError(b, err)
		require.Len(b, page.Matches, 20)
	}
}

func BenchmarkSearchContentLiteralRareText(b *testing.B) {
	d := seedSubstringSearchBenchmark(b)
	f := ContentSearchFilter{Pattern: "deploy-window settings", Mode: "literal", Limit: 50}
	b.ReportAllocs()
	for b.Loop() {
		page, err := d.SearchContent(b.Context(), f)
		require.NoError(b, err)
		require.Len(b, page.Matches, 20)
	}
}

func BenchmarkSearchContentSubstringCommonText(b *testing.B) {
	d := seedSubstringSearchBenchmark(b)
	f := ContentSearchFilter{Pattern: "handler", Limit: 50}
	b.ReportAllocs()
	for b.Loop() {
		page, err := d.SearchContent(b.Context(), f)
		require.NoError(b, err)
		require.Len(b, page.Matches, 50)
	}
}

func BenchmarkSearchContentTermsRareText(b *testing.B) {
	d := seedSubstringSearchBenchmark(b)
	f := ContentSearchFilter{Pattern: "deploy-window", Mode: "terms", Limit: 50}
	b.ReportAllocs()
	for b.Loop() {
		page, err := d.SearchContent(b.Context(), f)
		require.NoError(b, err)
		require.Len(b, page.Matches, 20)
	}
}

// seedToolOutputSearchBenchmark writes 2,000 sessions of 100 messages, each
// assistant turn running a tool whose 0.5-1 KB result has no index. The 25
// newest sessions each hold "deploy window" once in a tool result, so a page
// of 20 matches comes from them alone.
func seedToolOutputSearchBenchmark(b *testing.B) *DB {
	b.Helper()
	d := testDB(b)
	ctx := b.Context()
	for _, stmt := range []string{
		`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i < 1999)
		INSERT INTO sessions(id, project, agent, started_at, ended_at, created_at,
			message_count, user_message_count)
		SELECT printf('tools-%04d', i), 'project-' || (i % 20), 'claude',
			strftime('%Y-%m-%dT%H:%M:%SZ', '2026-03-01T00:00:00Z', printf('+%d minutes', i * 60)),
			strftime('%Y-%m-%dT%H:%M:%SZ', '2026-03-01T00:50:00Z', printf('+%d minutes', i * 60)),
			strftime('%Y-%m-%dT%H:%M:%SZ', '2026-03-01T00:00:00Z', printf('+%d minutes', i * 60)),
			100, 50
		FROM n`,
		`WITH RECURSIVE n(i) AS (VALUES(0) UNION ALL SELECT i + 1 FROM n WHERE i < 99)
		INSERT INTO messages(session_id, ordinal, role, content, timestamp, content_length)
		SELECT s.id, n.i,
			CASE WHEN n.i % 2 = 0 THEN 'user' ELSE 'assistant' END,
			CASE WHEN n.i % 2 = 0 THEN 'please run the next step' ELSE 'running it' END,
			strftime('%Y-%m-%dT%H:%M:%SZ', s.started_at, printf('+%d minutes', n.i)),
			20
		FROM sessions s CROSS JOIN n`,
		`INSERT INTO tool_calls(message_id, session_id, tool_name, category, tool_use_id,
			input_json, result_content, result_content_length)
		SELECT m.id, m.session_id, 'Bash', 'Bash', 'tu-' || m.id,
			'{"command":"make step-' || m.ordinal || '"}',
			CASE WHEN m.ordinal = 7 AND CAST(substr(m.session_id, 7) AS INTEGER) >= 1975
				THEN 'the deploy window opens ' ELSE '' END
				|| hex(randomblob(250 + (m.id * 397) % 250)),
			750
		FROM messages m WHERE m.role = 'assistant'`,
		`ANALYZE`,
	} {
		_, err := d.getWriter().Exec(ctx, stmt)
		require.NoError(b, err)
	}
	return d
}

// BenchmarkSearchContentToolOutputRecentMatches searches every source for
// text the newest sessions' tool output holds. The page fills from those
// sessions, so the search need not read the rest of the archive's tool output.
func BenchmarkSearchContentToolOutputRecentMatches(b *testing.B) {
	d := seedToolOutputSearchBenchmark(b)
	for _, bc := range []struct{ name, pattern, mode string }{
		{"words", "deploy window", "substring"},
		{"quoted", `"deploy window"`, "substring"},
		{"regex", `deploy\s+window`, "regex"},
	} {
		b.Run(bc.name, func(b *testing.B) {
			f := ContentSearchFilter{Pattern: bc.pattern, Mode: bc.mode, Limit: 20}
			b.ReportAllocs()
			for b.Loop() {
				page, err := d.SearchContent(b.Context(), f)
				require.NoError(b, err)
				require.Len(b, page.Matches, 20)
				require.Equal(b, 20, page.NextCursor)
			}
		})
	}
}

func BenchmarkSearchContentToolRareText(b *testing.B) {
	d := seedToolOutputSearchBenchmark(b)
	_, err := d.getWriter().ExecContext(b.Context(), `UPDATE tool_calls SET result_content='unusualraretoken' WHERE id=(SELECT min(id) FROM tool_calls)`)
	require.NoError(b, err)
	f := ContentSearchFilter{Pattern: "unusualraretoken", Limit: 20}
	b.ReportAllocs()
	for b.Loop() {
		page, err := d.SearchContent(b.Context(), f)
		require.NoError(b, err)
		require.Len(b, page.Matches, 1)
	}
}

func BenchmarkSearchContentSubstringLargeToolOutputs(b *testing.B) {
	d := seedToolOutputSearchBenchmark(b)
	_, err := d.getWriter().ExecContext(b.Context(), `UPDATE tool_calls SET result_content = 'needle ' || hex(zeroblob(65536)) WHERE id IN (SELECT id FROM tool_calls ORDER BY id DESC LIMIT 500)`)
	require.NoError(b, err)
	f := ContentSearchFilter{Pattern: "needle", Sources: []string{"tool_result"}, Limit: 20}
	b.ReportAllocs()
	for b.Loop() {
		page, err := d.SearchContent(b.Context(), f)
		require.NoError(b, err)
		require.Len(b, page.Matches, 20)
	}
}

func BenchmarkSearchContentRegexAlternatives(b *testing.B) {
	d := seedSubstringSearchBenchmark(b)
	_, err := d.getWriter().ExecContext(b.Context(), `UPDATE messages SET content = 'settings ' || content WHERE ordinal = 9 AND CAST(substr(session_id, 8) AS INTEGER) % 100 = 0`)
	require.NoError(b, err)
	benchmarkRegexAlternatives(b, d, "deploy-window", "settings", 20)
}

func BenchmarkSearchContentRegexToolAlternatives(b *testing.B) {
	d := seedToolOutputSearchBenchmark(b)
	_, err := d.getWriter().ExecContext(b.Context(), `UPDATE tool_calls SET result_content = 'opens ' || result_content WHERE message_id IN (SELECT id FROM messages WHERE ordinal = 9 AND CAST(substr(session_id, 7) AS INTEGER) >= 1975)`)
	require.NoError(b, err)
	benchmarkRegexAlternatives(b, d, "deploy window", "opens", 25)
}

func benchmarkRegexAlternatives(b *testing.B, d *DB, first, second string, matches int) {
	b.Helper()
	for _, tc := range []struct {
		name, pattern string
		matches       int
	}{
		{"first", first, matches},
		{"second", second, 2 * matches},
		{"combined", first + "|" + second, 2 * matches},
		{"seven-groups", `deploy.{0,50}(window|settings)|deploy.{0,12}(settings|opens)|window opens|window.{0,20}opens|opens.{0,30}never`, matches},
	} {
		for _, limit := range []int{20, 500} {
			b.Run(fmt.Sprintf("%s/limit%d", tc.name, limit), func(b *testing.B) {
				f := ContentSearchFilter{Pattern: tc.pattern, Mode: "regex", Limit: limit}
				b.ReportAllocs()
				for b.Loop() {
					page, err := d.SearchContent(b.Context(), f)
					require.NoError(b, err)
					require.Len(b, page.Matches, min(limit, tc.matches))
				}
			})
		}
	}
}

// BenchmarkSearchContentToolRowModes scans 100,000 tool rows across 2,000
// sessions. The rare encoded match forces a full archive scan; the short
// pattern measures the same scan without an available raw text prefilter.
func BenchmarkSearchContentToolRowModes(b *testing.B) {
	d := seedToolOutputSearchBenchmark(b)
	_, err := d.getWriter().ExecContext(b.Context(), `UPDATE tool_calls SET result_content = ? WHERE id=(SELECT min(id) FROM tool_calls)`, `{"output":"\u0065cho \"rare\""}`)
	require.NoError(b, err)
	var bytes int64
	require.NoError(b, d.getReader().QueryRowContext(b.Context(), `SELECT sum(length(result_content)) FROM tool_calls`).Scan(&bytes))
	for _, pattern := range []string{`echo "rare"`, "zz", `\b\B`} {
		b.Run(pattern, func(b *testing.B) {
			b.SetBytes(bytes)
			f := ContentSearchFilter{Pattern: pattern, Mode: "literal", Sources: []string{"tool_result"}, Limit: 20}
			if pattern == `\b\B` {
				f.Mode = "regex"
			}
			b.ReportAllocs()
			for b.Loop() {
				page, err := d.SearchContent(b.Context(), f)
				require.NoError(b, err)
				if pattern == "zz" || pattern == `\b\B` {
					require.Empty(b, page.Matches)
				} else {
					require.Len(b, page.Matches, 1)
				}
			}
		})
	}
}

// Search a tool-heavy archive for an absent pattern, forcing a complete scan
// instead of filling the first page from recent matching sessions.
func BenchmarkSearchContentToolAbsentLiteral(b *testing.B) {
	d := seedToolOutputSearchBenchmark(b)
	for _, mode := range []string{"substring", "literal"} {
		b.Run(mode, func(b *testing.B) {
			f := ContentSearchFilter{Pattern: "unusualraretoken", Mode: mode, Sources: []string{"tool_input", "tool_result"}, Limit: 20}
			b.ReportAllocs()
			for b.Loop() {
				page, err := d.SearchContent(b.Context(), f)
				require.NoError(b, err)
				require.Empty(b, page.Matches)
			}
		})
	}
}
