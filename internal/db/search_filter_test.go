package db_test

import (
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsSystemPrefixed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		content string
		role    string
		want    bool
	}{
		{"plain user message", "fix the build", "user", false},
		{"continued-session prefix", db.SystemMsgPrefixes[0] + " from a prior run", "user", true},
		{"task-notification prefix", "<task-notification>done</task-notification>", "user", true},
		{"system-reminder only", "<system-reminder>remember</system-reminder>", "user", true},
		{"consecutive reminders only", "<system-reminder>a</system-reminder><system-reminder>b</system-reminder>", "user", true},
		{"reminder then task notification", "<system-reminder>remember</system-reminder><task-notification>done</task-notification>", "user", true},
		{"reminder then goal context", "<system-reminder>remember</system-reminder><goal_context>state</goal_context>", "user", true},
		{"system-reminder plus prompt", "<system-reminder>remember</system-reminder>\n\nreal prompt", "user", false},
		{"malformed reminder stays user content", "<system-reminder>remember", "user", false},
		{"leading whitespace then prefix", "\n\t  <command-name>/foo", "user", true},
		{"bom then prefix", "\uFEFF<command-message>x", "user", true},
		{"legacy goal context prefix", "\n\t<goal_context>state</goal_context>", "user", true},
		{"codex internal goal context prefix", `<codex_internal_context source="goal">state`, "user", true},
		{"codex goal context with attr before source", `<codex_internal_context foo="bar" source="goal">state`, "user", true},
		{"codex goal context with attr after source", `<codex_internal_context source="goal" foo="bar">state`, "user", true},
		{"codex non-goal internal context", `<codex_internal_context source="other">state`, "user", false},
		{"codex data-source attr is not goal", `<codex_internal_context data-source="goal">state`, "user", false},
		{"assistant role is never system-prefixed", db.SystemMsgPrefixes[0], "assistant", false},
		{"prefix mid-content does not match", "see <task-notification> later", "user", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, db.IsSystemPrefixed(tc.content, tc.role))
		})
	}
	assert.NotContains(t, db.SystemMsgPrefixes, "<task-notification-status>")
}

func TestIsGoalContextPrefixed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		content string
		role    string
		want    bool
	}{
		{"legacy wrapper", "<goal_context>state</goal_context>", "user", true},
		{"legacy wrapper with whitespace", "\n\t<goal_context>state", "user", true},
		{"current wrapper", `<codex_internal_context source="goal">state`, "user", true},
		{"current wrapper with extra attrs", `<codex_internal_context foo="bar" source="goal">state`, "user", true},
		{"current wrapper with attrs after source", `<codex_internal_context source="goal" foo="bar">state`, "user", true},
		{"current wrapper with newline before source", "<codex_internal_context\nsource=\"goal\">state", "user", true},
		{"non goal internal context", `<codex_internal_context source="other">state`, "user", false},
		{"data-source attr is not goal", `<codex_internal_context data-source="goal">state`, "user", false},
		{"missing closing tag delimiter", `<codex_internal_context source="goal" state`, "user", false},
		{"non goal prefix", "This session is being continued from a previous run", "user", false},
		{"assistant role ignored", "<goal_context>state</goal_context>", "assistant", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, db.IsGoalContextPrefixed(tc.content, tc.role))
		})
	}
}

func TestSearchRecencyIndexUpgrade(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "search.db")
	d := coretest.OpenUnmanaged(t, path, "search archive")
	_, err := d.Writer().ExecContext(t.Context(), "DROP INDEX idx_sessions_search_recency")
	require.NoError(t, err)
	require.NoError(t, d.Close())

	reopened, err := db.Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	var exists int
	require.NoError(t, reopened.Reader().QueryRowContext(t.Context(), `
		SELECT EXISTS(
			SELECT 1 FROM sqlite_master
			WHERE type='index' AND name='idx_sessions_search_recency'
		)`).Scan(&exists))
	assert.Equal(t, 1, exists)
}
