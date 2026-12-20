package parser

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// claudeLocationTranscript is a session that starts on main, moves to a fix
// worktree, queues a prompt there, then returns to a detached checkout.
// Without UUIDs the parser takes its linear path instead of the DAG path.
func claudeLocationTranscript(withUUIDs bool) []string {
	ids := func(uuid, parent string) string {
		if !withUUIDs {
			return ""
		}
		out := `"uuid":"` + uuid + `",`
		if parent != "" {
			out += `"parentUuid":"` + parent + `",`
		}
		return out
	}
	turn := func(kind, uuid, parent, ts, cwd, branch, body string) string {
		return `{"type":"` + kind + `",` + ids(uuid, parent) + `"sessionId":"loc","timestamp":"2024-02-01T` + ts +
			`Z","cwd":"` + cwd + `","gitBranch":"` + branch + `","message":` + body + `}`
	}
	reply := func(id, text string) string {
		return `{"id":"` + id + `","model":"claude-sonnet-4-5","content":[{"type":"text","text":"` + text +
			`"}],"usage":{"input_tokens":3,"output_tokens":2}}`
	}
	return []string{
		turn("user", "u1", "", "10:00:00", "/work/app", "main", `{"content":"first prompt"}`),
		turn("assistant", "a1", "u1", "10:00:05", "/work/app", "main", reply("m1", "first reply")),
		turn("user", "u2", "a1", "10:01:00", "/work/app-fix", "fix/login", `{"content":"second prompt"}`),
		turn("assistant", "a2", "u2", "10:01:05", "/work/app-fix", "fix/login", reply("m2", "second reply")),
		`{"type":"attachment","timestamp":"2024-02-01T10:01:30Z","cwd":"/work/app-fix","gitBranch":"fix/login","attachment":{"type":"queued_command","prompt":"queued prompt"}}`,
		// Hook records carry the location of the turn they ran in; a record
		// without the fields stays empty.
		`{"type":"attachment","timestamp":"2024-02-01T10:01:40Z","cwd":"/work/app-fix","gitBranch":"fix/login","attachment":{"type":"hook_success","hookName":"location-hook","stdout":"fix hook ok"}}`,
		`{"type":"attachment","timestamp":"2024-02-01T10:01:45Z","attachment":{"type":"hook_success","hookName":"location-hook","stdout":"unplaced hook ok"}}`,
		turn("user", "u3", "a2", "10:02:00", "/work/app", "HEAD", `{"content":"third prompt"}`),
		turn("assistant", "a3", "u3", "10:02:05", "/work/app", "HEAD", reply("m3", "third reply")),
		`{"type":"system","subtype":"stop_hook_summary","timestamp":"2024-02-01T10:02:10Z","cwd":"/work/app","gitBranch":"HEAD","stopReason":"completed"}`,
	}
}

var claudeLocationWant = map[string][2]string{
	"first prompt":  {"/work/app", "main"},
	"first reply":   {"/work/app", "main"},
	"second prompt": {"/work/app-fix", "fix/login"},
	"second reply":  {"/work/app-fix", "fix/login"},
	"queued prompt": {"/work/app-fix", "fix/login"},
	// Claude Code writes "HEAD" for a detached checkout; it is kept as
	// recorded, matching the session-level branch.
	"third prompt": {"/work/app", "HEAD"},
	"third reply":  {"/work/app", "HEAD"},
	// Hook rows are keyed by subtype and time, since their body is rendered.
	"hook_success 10:01:40":      {"/work/app-fix", "fix/login"},
	"hook_success 10:01:45":      {"", ""},
	"stop_hook_summary 10:02:10": {"/work/app", "HEAD"},
}

func messageLocations(msgs []ParsedMessage) map[string][2]string {
	got := make(map[string][2]string, len(msgs))
	for _, m := range msgs {
		key := m.Content
		if m.SourceSubtype == "hook_success" || m.SourceSubtype == "stop_hook_summary" {
			key = m.SourceSubtype + " " + m.Timestamp.UTC().Format("15:04:05")
		}
		got[key] = [2]string{m.Cwd, m.GitBranch}
	}
	return got
}

func writeClaudeLocationFile(t *testing.T, lines []string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "loc.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600))
	return path
}

func TestClaudeMessageLocation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		lines []string
	}{
		{name: "dag", lines: claudeLocationTranscript(true)},
		{name: "linear", lines: claudeLocationTranscript(false)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			results, _, err := claudeParseWithExclusions(t.Context(), writeClaudeLocationFile(t, tc.lines), "project", "local")
			require.NoError(t, err)
			require.Len(t, results, 1)
			assert.Equal(t, claudeLocationWant, messageLocations(results[0].Messages))
			// The session keeps its first recorded location.
			assert.Equal(t, "/work/app", results[0].Session.Cwd)
			assert.Equal(t, "main", results[0].Session.GitBranch)
		})
	}
}

func TestClaudeMessageLocationIncremental(t *testing.T) {
	t.Parallel()
	lines := claudeLocationTranscript(true)
	head := strings.Join(lines[:2], "\n") + "\n"
	path := writeClaudeLocationFile(t, lines)
	msgs, _, _, err := callParseClaudeSessionFrom(path, int64(len(head)), 2, "a1")
	require.NoError(t, err)
	got := messageLocations(msgs)
	want := map[string][2]string{}
	for key := range got {
		want[key] = claudeLocationWant[key]
	}
	require.Contains(t, want, "second reply")
	require.Contains(t, want, "third prompt")
	require.Contains(t, want, "hook_success 10:01:40")
	assert.Equal(t, want, got)
}

func TestClaudeMessageLocationAbsent(t *testing.T) {
	t.Parallel()
	// Transcripts that predate the fields store empty values, not the
	// session's or a neighbour's location.
	path := writeClaudeLocationFile(t, []string{
		`{"type":"user","uuid":"u1","sessionId":"old","message":{"content":"hello"}}`,
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"text","text":"hi"}]}}`,
	})
	results, _, err := claudeParseWithExclusions(t.Context(), path, "project", "local")
	require.NoError(t, err)
	require.Len(t, results, 1)
	for _, m := range results[0].Messages {
		assert.Empty(t, m.Cwd, "ordinal %d", m.Ordinal)
		assert.Empty(t, m.GitBranch, "ordinal %d", m.Ordinal)
	}
}
