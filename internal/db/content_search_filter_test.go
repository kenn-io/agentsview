package db

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// seedSearchSession inserts one session with the given messages
// (role/content pairs) for content-search tests.
func seedSearchSession(t *testing.T, d *DB, id, project string, msgs [][2]string) {
	t.Helper()
	// UserMessageCount > 1 so the session is not treated as one-shot and
	// excluded by the default session-list-parity filter.
	insertSession(t, d, id, project, func(s *Session) {
		s.Agent = "claude"
		s.UserMessageCount = 2
	})
	var out []Message
	for i, rc := range msgs {
		out = append(out, Message{
			SessionID: id, Ordinal: i, Role: rc[0],
			Content: rc[1], Timestamp: "2026-05-20T12:00:0" + itoa(i) + "Z",
		})
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, out), "ReplaceSessionMessages")
}

// TestTermsTrigramSafeMatchesSQLite proves termsTrigramSafe against the bundled
// SQLite over every rune: a safe rune folds to the same trigram token as the
// rune Go lower-cases it to.
func TestTermsTrigramSafeMatchesSQLite(t *testing.T) {
	t.Parallel()
	probe, err := sql.Open(SQLiteArchiveDriverName, ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, probe.Close()) })
	probe.SetMaxOpenConns(1)
	_, err = probe.ExecContext(t.Context(), `CREATE VIRTUAL TABLE fold USING fts5(x, tokenize='trigram')`)
	require.NoError(t, err)
	var unfolded []string
	for r := rune(0); r <= unicode.MaxRune; r++ {
		lower := unicode.ToLower(r)
		if lower == r || !utf8.ValidRune(r) || !termsTrigramSafe(r) {
			continue
		}
		_, err = probe.ExecContext(t.Context(), `INSERT OR REPLACE INTO fold(rowid, x) VALUES (1, ?)`, strings.Repeat(string(r), 3))
		require.NoError(t, err)
		var found int
		require.NoError(t, probe.QueryRowContext(t.Context(),
			`SELECT count(*) FROM fold WHERE fold MATCH ?`, `"`+strings.Repeat(string(lower), 3)+`"`).Scan(&found))
		if found == 0 {
			unfolded = append(unfolded, fmt.Sprintf("U+%04X", r))
		}
	}
	assert.Empty(t, unfolded)
	for _, r := range "aKkéЯя\u1ec7数据" {
		assert.True(t, termsTrigramSafe(r), string(r))
	}
	for _, r := range "iI\u0130\u1c89\u1c8a" {
		assert.False(t, termsTrigramSafe(r), string(r))
	}
}

func TestNormalizeExcludeSessionIDs(t *testing.T) {
	t.Parallel()
	assert.Nil(t, NormalizeExcludeSessionIDs(nil))
	assert.Nil(t, NormalizeExcludeSessionIDs([]string{"", "  "}))
	assert.Equal(t, []string{"keep", "other"},
		NormalizeExcludeSessionIDs([]string{" keep ", "", "keep", "other"}))
}

func TestAppendExcludeSessionIDs(t *testing.T) {
	t.Parallel()
	where, args := AppendExcludeSessionIDs("message_count > 0", nil, "id", nil)
	assert.Equal(t, "message_count > 0", where)
	assert.Nil(t, args)

	where, args = AppendExcludeSessionIDs("message_count > 0", []any{"p"}, "id",
		[]string{"live", "live", " other "})
	assert.Equal(t, "message_count > 0 AND id NOT IN (?,?)", where)
	assert.Equal(t, []any{"p", "live", "other"}, args)
}

func TestStandaloneOutputPlan(t *testing.T) {
	f := ContentSearchFilter{Mode: "substring", Sources: []string{"tool_result"}}
	plan := explainQueryPlan(t, testDB(t), "SELECT m.content FROM messages m WHERE "+f.MessageRowPredicate()+" AND instr(m.content, ?)>0", "quartz")
	assert.Contains(t, strings.Join(plan, " "), "idx_messages_tool_result")
}
