//go:build chtest

package clickhouse

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

// Every search returns the same page from the text indexes, from a mirror that
// has none yet, and from one whose build has not reached the stored messages.
func TestTextIndexSearch(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"indexed", "not indexed", "being indexed"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			store := newFinalRowsStore(t)
			exec := func(query string, args ...any) {
				_, err := store.conn.ExecContext(t.Context(), query, args...)
				require.NoError(t, err)
			}
			if state != "indexed" {
				exec("ALTER TABLE messages DROP INDEX dialogue_pieces_v2, DROP INDEX thinking_pieces_v2")
				exec("SYSTEM STOP MERGES messages")
			}
			if state == "being indexed" {
				exec("ALTER TABLE messages ADD INDEX dialogue_pieces lowerUTF8(COALESCE(dialogue_text, content)) TYPE text(tokenizer = ngrams(3)) GRANULARITY 1")
			}
			addMessage := func(session, body string, version int) {
				exec(`INSERT INTO messages (id, session_id, ordinal, role, content, is_system, push_version)
					VALUES (1, ?, 0, 'user', ?, false, ?)`, session, body, version)
			}
			for i, body := range []string{ // newest session first
				"abc bcd",                      // s1 has every piece of "abcd", not the text
				"abc then bcd",                 // s2 likewise
				"replaced abcd",                // s3 is replaced below
				"xABCDx",                       // s4
				"old abcd",                     // s5
				"alpha beta gamma",             // s6
				"gamma, then beta, then ALPHA", // s7
				"alphabet betas gammas",        // s8
				"beta go",                      // s9
				"ΟΔΟΣΑ CAFÉ",                   // s10
				"50% off_sale",                 // s11
				`it\'s ? $1 @p \\ done`,        // s12
				"qz and zq go",                 // s13
				"0% only off_s",                // s14 has every piece of "0% off_s" and matches it as a wildcard
				"caption (data:image/png;base64," + strings.Repeat("payloadA", 50) + ") closingword",
			} {
				id, ended := fmt.Sprintf("s%d", i+1), time.Date(2026, 1, 2, -i, 0, 0, 0, time.UTC)
				exec(`INSERT INTO sessions (id, project, machine, agent, ended_at, created_at, message_count, user_message_count, push_version)
					VALUES (?, 'project', 'machine', 'claude', ?, ?, 2, 2, 1)`, id, ended, ended)
				addMessage(id, body, 1)
			}
			toolBody := "toolcaption (data:image/png;base64," + strings.Repeat("payloadA", 50) + ") tooltail"
			exec("INSERT INTO messages (id, session_id, ordinal, role, thinking_text) VALUES (2, 's1', 1, 'assistant', ?)", toolBody)
			exec("INSERT INTO tool_calls (session_id, input_json, result_content) VALUES ('s2', ?, ''), ('s4', '', ?)", toolBody, toolBody)
			exec("INSERT INTO tool_result_events (session_id, content) VALUES ('s5', ?)", toolBody)
			switch state {
			case "indexed":
				exec("INSERT INTO image_text (session_id, text) VALUES ('s1', 'x')")
				assertLookupsUseIndexes(t, store)
			case "being indexed":
				// Before maintenance the old index has bytes but cannot
				// answer lookups on filtered text.
				page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "closingword"})
				require.NoError(t, err)
				require.Len(t, page.Matches, 1)
				require.NoError(t, EnsureSchemaOn(t.Context(), store.conn))
				indexes, err := readSkipIndexes(t.Context(), store.conn)
				require.NoError(t, err)
				require.NotContains(t, indexes["messages"], "dialogue_pieces")
				require.Contains(t, indexes["messages"], "dialogue_pieces_v2")
			}
			addMessage("s3", "nothing here", 2)

			for _, tc := range []struct {
				name string
				f    db.ContentSearchFilter
				want []string
			}{
				{"tool and thinking text", db.ContentSearchFilter{Pattern: "tooltail"}, []string{"s1", "s2", "s4", "s5"}},
				{"tool and thinking regex", db.ContentSearchFilter{Pattern: "toolcaption", Mode: "regex"}, []string{"s1", "s2", "s4", "s5"}},
				{"image payload", db.ContentSearchFilter{Pattern: "payloadA"}, []string{}},
				{"image payload regex", db.ContentSearchFilter{Pattern: "payloadA", Mode: "regex"}, []string{}},
				{"after image", db.ContentSearchFilter{Pattern: "closingword"}, []string{"s15"}},
				{"widens past false candidates", db.ContentSearchFilter{Pattern: "abcd", Limit: 1}, []string{"s4"}},
				{"page past the end", db.ContentSearchFilter{Pattern: "abcd", Limit: 1, Cursor: math.MaxInt}, []string{}},
				{"exact text, then every word, then fewer", db.ContentSearchFilter{Pattern: "alpha beta"}, []string{"s6", "s7", "s8", "s9"}},
				{"page across ranks", db.ContentSearchFilter{Pattern: "alpha beta", Limit: 2, Cursor: 1}, []string{"s7", "s8"}},
				{"fts words", db.ContentSearchFilter{Pattern: "gamma alpha", Mode: "fts"}, []string{"s6", "s7", "s8"}},
				{"regex", db.ContentSearchFilter{Pattern: `abcd\b`, Mode: "regex"}, []string{"s5"}},
				{"regex page", db.ContentSearchFilter{Pattern: `(?i)abcd`, Mode: "regex", Limit: 1, Cursor: 1}, []string{"s5"}},
				{"case folds beyond ASCII", db.ContentSearchFilter{Pattern: "café"}, []string{"s10"}},
				{"sigma is scanned", db.ContentSearchFilter{Pattern: "ΟΔΟΣ"}, []string{"s10"}},
				{"wildcards are literal", db.ContentSearchFilter{Pattern: `"0% off_s"`}, []string{"s11"}},
				{"short text is scanned", db.ContentSearchFilter{Pattern: "0%"}, []string{"s11", "s14"}},
				{"SQL syntax is literal", db.ContentSearchFilter{Pattern: `"\'s ? $1 @p \\ d"`, Sources: []string{"tool_input", "thinking", "messages"}}, []string{"s12"}},
				{"session filter", db.ContentSearchFilter{Pattern: "abcd", ExcludeSessionIDs: []string{"s4"}}, []string{"s5"}},
				{"a replaced row holds no words", db.ContentSearchFilter{Pattern: "replaced gone"}, []string{}},
				{"a word too short to look up", db.ContentSearchFilter{Pattern: "alpha gamma go"}, []string{"s6", "s7", "s8", "s9", "s13"}},
				{"only words too short to look up", db.ContentSearchFilter{Pattern: "zq qz"}, []string{"s13"}},
				{"hybrid keywords", db.ContentSearchFilter{Pattern: "alpha gamma", Mode: "hybrid", KeywordOnly: true}, []string{"s6", "s7", "s8"}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					page, err := store.SearchContent(t.Context(), tc.f)
					require.NoError(t, err)
					got := []string{}
					for _, m := range page.Matches {
						assert.NotContains(t, m.Snippet, "payloadA")
						got = append(got, m.SessionID)
					}
					assert.Equal(t, tc.want, got)
				})
			}
		})
	}
}

// assertLookupsUseIndexes explains the lookups a search ran. An unused index
// changes no result, so only the plan shows it.
func assertLookupsUseIndexes(t *testing.T, store *Store) {
	t.Helper()
	_, err := store.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "alpha beta"})
	require.NoError(t, err)
	lines := func(query string) (out []string) {
		rows, err := store.conn.QueryContext(t.Context(), query)
		require.NoError(t, err)
		defer rows.Close()
		for rows.Next() {
			var line string
			require.NoError(t, rows.Scan(&line))
			out = append(out, line)
		}
		require.NoError(t, rows.Err())
		return out
	}
	_, err = store.conn.ExecContext(t.Context(), "SYSTEM FLUSH LOGS query_log")
	require.NoError(t, err)
	var plan strings.Builder
	for _, lookup := range lines(`SELECT query FROM system.query_log
		WHERE current_database = currentDatabase() AND type = 'QueryFinish' AND query LIKE '%GROUP BY session_id SETTINGS final = 0%'`) {
		plan.WriteString(strings.Join(lines("EXPLAIN indexes = 1 "+lookup), "\n"))
	}
	for _, index := range []string{"dialogue_pieces_v2", "thinking_pieces_v2", "input_pieces_v2", "result_pieces_v2", "content_pieces_v2", "text_pieces_v2"} {
		assert.Contains(t, plan.String(), "__text_index_"+index+"_")
	}
	assert.NotContains(t, plan.String(), "hasAllTokens(", "a lookup reads the text")
}

func TestTextIndexVersionHint(t *testing.T) {
	t.Parallel()
	store := newFinalRowsStore(t)
	for version, want := range map[string]bool{"25.12.1.1": true, "26.1.9.1": true, "26.2.1.1": false, "26.10.1.1": false, "27.1.1.1": false} {
		var old uint8
		query := strings.Replace(lacksTextIndexSQL, "version()", "'"+version+"'", 1)
		require.NoError(t, store.conn.QueryRowContext(t.Context(), query).Scan(&old))
		assert.Equal(t, want, old == 1, version)
	}
	rejected := indexSpec{name: "rejected", expr: "content", typ: "text(tokenizer = unsupported)"}
	err := addSkipIndexes(t.Context(), store.conn, tableSpec{name: "messages", indexes: []indexSpec{rejected}}, nil)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "or later", "this server is new enough")
}
