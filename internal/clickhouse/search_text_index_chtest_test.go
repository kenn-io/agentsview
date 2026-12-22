//go:build chtest

package clickhouse

import (
	"fmt"
	"math"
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
				exec("ALTER TABLE messages DROP INDEX dialogue_pieces, DROP INDEX thinking_pieces")
				exec("SYSTEM STOP MERGES messages")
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
				"beta alone",                   // s9
				"ΟΔΟΣΑ CAFÉ",                   // s10
				"50% off_sale",                 // s11
				`it\'s ? $1 @p \\ done`,        // s12
				"qz and zq",                    // s13
				"0% only off_s",                // s14 has every piece of "0% off_s" and matches it as a wildcard
			} {
				id, ended := fmt.Sprintf("s%d", i+1), time.Date(2026, 1, 2, -i, 0, 0, 0, time.UTC)
				exec(`INSERT INTO sessions (id, project, machine, agent, ended_at, created_at, message_count, user_message_count, push_version)
					VALUES (?, 'project', 'machine', 'claude', ?, ?, 2, 2, 1)`, id, ended, ended)
				addMessage(id, body, 1)
			}
			switch state {
			case "indexed":
				lookup := fmt.Sprintf(textLookup([]string{"abcd"}, 1), contentSearchColumns["messages"][0].column)
				exec("SELECT count() FROM messages WHERE " + lookup + " SETTINGS final = 0, force_data_skipping_indices = 'dialogue_pieces'")
			case "being indexed":
				require.NoError(t, EnsureSchemaOn(t.Context(), store.conn))
			}
			addMessage("s3", "nothing here", 2)

			for _, tc := range []struct {
				name string
				f    db.ContentSearchFilter
				want []string
			}{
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
				{"a word too short to look up", db.ContentSearchFilter{Pattern: "alpha gamma go"}, []string{"s6", "s7", "s8"}},
				{"only words too short to look up", db.ContentSearchFilter{Pattern: "zq qz"}, []string{"s13"}},
				{"hybrid keywords", db.ContentSearchFilter{Pattern: "alpha gamma", Mode: "hybrid", KeywordOnly: true}, []string{"s6", "s7", "s8"}},
			} {
				t.Run(tc.name, func(t *testing.T) {
					page, err := store.SearchContent(t.Context(), tc.f)
					require.NoError(t, err)
					got := []string{}
					for _, m := range page.Matches {
						got = append(got, m.SessionID)
					}
					assert.Equal(t, tc.want, got)
				})
			}
		})
	}
}

func TestTextIndexNeedsNewerServer(t *testing.T) {
	t.Parallel()
	store := newFinalRowsStore(t)
	unsupported := indexSpec{name: "unsupported", expr: "content", typ: "text(tokenizer = unsupported)"}
	err := addSkipIndexes(t.Context(), store.conn, tableSpec{name: "messages", indexes: []indexSpec{unsupported}}, nil)
	require.ErrorContains(t, err, "needs ClickHouse 26.2 or later")
}
