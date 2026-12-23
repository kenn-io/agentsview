package parser

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClaudeEntriesThatLoopParseInFileOrder(t *testing.T) {
	t.Parallel()
	line := func(uuid, parent, role, text string) string {
		quoted := "null"
		if parent != "" {
			quoted = `"` + parent + `"`
		}
		return fmt.Sprintf(`{"type":%q,"uuid":%q,"parentUuid":%s,"timestamp":"2026-01-02T03:04:05Z","message":{"role":%q,"content":%q}}`,
			role, uuid, quoted, role, text) + "\n"
	}
	for _, tt := range []struct {
		name  string
		lines []string
		want  []string
	}{
		{"repeated root", []string{line("a", "", "user", "one"), line("a", "a", "assistant", "two")}, []string{"one", "two"}},
		{"longer loop with a fork", []string{
			line("a", "", "user", "one"), line("b", "a", "assistant", "two"),
			line("c", "a", "user", "three"), line("a", "b", "assistant", "four"),
		}, []string{"one", "two", "three", "four"}},
		{"entries that name each other", []string{
			line("a", "", "user", "one"), line("b", "c", "user", "two"), line("c", "b", "user", "three"),
		}, []string{"one", "two", "three"}},
		{"repeated line without a loop", []string{
			line("a", "", "user", "one"), line("b", "a", "assistant", "two"), line("b", "a", "assistant", "two"), line("c", "b", "user", "three"),
		}, []string{"one", "two", "three"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "session.jsonl")
			require.NoError(t, os.WriteFile(path, []byte(strings.Join(tt.lines, "")), 0o600))
			results, err := parseClaudeSession(path, "project", "machine")
			require.NoError(t, err)
			require.Len(t, results, 1)
			var got []string
			for _, m := range results[0].Messages {
				got = append(got, m.Content)
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestClaudeRepeatedForkKeepsLastParent(t *testing.T) {
	t.Parallel()
	var lines strings.Builder
	add := func(uuid, parent, role string) {
		quoted := "null"
		if parent != "" {
			quoted = `"` + parent + `"`
		}
		fmt.Fprintf(&lines, `{"type":%q,"uuid":%q,"parentUuid":%s,"timestamp":"2026-01-02T03:04:05Z","message":{"role":%q,"content":"text %s"}}`+"\n",
			role, uuid, quoted, role, uuid)
	}
	add("r", "", "user")
	add("x", "r", "assistant")
	add("x", "r", "assistant")
	parent := "x"
	for i := range 5 {
		uuid := fmt.Sprintf("u%d", i)
		add(uuid, parent, "user")
		parent = uuid
	}
	add("f", "x", "user")
	path := filepath.Join(t.TempDir(), "s.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(lines.String()), 0o600))

	results, err := parseClaudeSession(path, "project", "machine")

	require.NoError(t, err)
	var parents []string
	for _, result := range results {
		if result.Session.ID == "s-f" {
			parents = append(parents, result.Session.ParentSessionID)
		}
	}
	assert.Equal(t, []string{"s"}, parents)
}

func TestValidJSONTextRefusesExcessiveNesting(t *testing.T) {
	t.Parallel()
	assert.True(t, validJSONText(`{"a":[1,"["]}`))
	assert.False(t, validJSONText(`{"a":`))
	n := nestingCheckBytes
	assert.False(t, validJSONText(strings.Repeat("[", n)+strings.Repeat("]", n)))
}

func TestPiebaldRepeatedIDKeepsRowOrder(t *testing.T) {
	t.Parallel()
	parent := func(id int64) sql.NullInt64 { return sql.NullInt64{Int64: id, Valid: true} }
	rows := []piebaldMessageRow{{id: 1}, {id: 2, parentMessageID: parent(1)}, {id: 1, parentMessageID: parent(2)}}
	branches := splitPiebaldBranches(rows)
	require.Len(t, branches, 1)
	assert.Equal(t, rows, branches[0].rows)
}

func TestLineReaderSkipsExcessiveNesting(t *testing.T) {
	t.Parallel()
	pad := strings.Repeat(" ", nestingCheckBytes)
	nested := func(n int) string { return pad + strings.Repeat("[", n) + strings.Repeat("]", n) }
	text := pad + `"` + strings.Repeat(`[{\"`, maxJSONNesting) + `"`
	lr := newLineReader(strings.NewReader(strings.Join([]string{nested(maxJSONNesting + 1), nested(maxJSONNesting), text, "{}"}, "\n")), maxLineSize)
	defer releaseLineReader(lr)
	var got []int
	for {
		line, ok := lr.next()
		if !ok {
			break
		}
		got = append(got, len(line))
	}
	require.NoError(t, lr.Err())
	assert.Equal(t, []int{len(nested(maxJSONNesting)), len(text), 2}, got)
	assert.Equal(t, 1, lr.SkippedLines())
}
