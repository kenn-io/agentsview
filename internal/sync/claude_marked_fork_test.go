package sync_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

func claudeForkTestLine(kind, uuid, parent, session, minute, extra string) string {
	return `{"type":"` + kind + `","uuid":"` + uuid + `","parentUuid":` + parent + `,"timestamp":"2026-01-01T10:` + minute + `:00Z","sessionId":"` + session + `",` + extra + `"message":{"role":"` + kind + `","content":"` + uuid + `"}}` + "\n"
}

func newClaudeForkTestEngine(t *testing.T, root string) (*db.DB, *sync.Engine) {
	t.Helper()
	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	return database, engine
}

func TestClaudeMarkedForkAndLaunchedHelperActivity(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	copied := `"forkedFrom":{"sessionId":"original"},`
	for name, content := range map[string]string{
		"original": claudeForkTestLine("user", "u1", "null", "original", "00", ""),
		"fork": claudeForkTestLine("user", "u1", "null", "fork", "00", copied) +
			claudeForkTestLine("user", "u2", `"u1"`, "fork", "03", ""),
		"helper": `{"type":"derived-from","v":1,"sessions":[{"id":"launcher","via":"subprocess","started":"helper"}]}` + "\n" +
			claudeForkTestLine("user", "h1", "null", "helper", "01", `"promptSource":"sdk","origin":{"kind":"sdk"},`) +
			claudeForkTestLine("user", "h2", `"h1"`, "helper", "04", `"promptSource":"typed",`),
		"launcher": claudeForkTestLine("user", "l1", "null", "launcher", "00", ""),
	} {
		require.NoError(t, os.WriteFile(filepath.Join(project, name+".jsonl"), []byte(content), 0o600))
	}
	database, engine := newClaudeForkTestEngine(t, root)
	require.Zero(t, engine.SyncAll(ctx, nil).Failed)

	assert.Equal(t, []string{"helper"}, childIDs(t, database, "launcher"))
	assert.Equal(t, []string{"fork"}, childIDs(t, database, "original"))
	fork, err := database.GetSession(ctx, "fork")
	require.NoError(t, err)
	assert.Equal(t, 1, fork.UserMessageCount)
	helper, err := database.GetSession(ctx, "helper")
	require.NoError(t, err)
	assert.Equal(t, "subagent", helper.RelationshipType)

	query, err := activity.ResolveQuery(activity.QueryInput{Preset: "day", Date: "2026-01-01", Timezone: "UTC"}, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	report, err := database.GetActivityReport(ctx, db.AnalyticsFilter{Timezone: "UTC"}, query)
	require.NoError(t, err)
	var users int
	for _, bucket := range report.Buckets {
		users += bucket.UserMessages
	}
	// The parent, the launcher, and the fork's own prompt count; the helper adds none.
	assert.Equal(t, 3, users)
	assert.Equal(t, 3, report.Totals.InteractiveSessions)
}

func TestClaudeLateLauncherRecordReparsesHelper(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	for _, id := range []string{"launcher", "helper"} {
		require.NoError(t, os.WriteFile(filepath.Join(project, id+".jsonl"),
			[]byte(claudeForkTestLine("user", id+"u", "null", id, "00", "")), 0o600))
	}
	database, engine := newClaudeForkTestEngine(t, root)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	f, err := os.OpenFile(filepath.Join(project, "helper.jsonl"), os.O_APPEND|os.O_WRONLY, 0o600)
	require.NoError(t, err)
	_, err = f.WriteString(`{"type":"derived-from","v":1,"sessions":[{"id":"launcher","via":"subprocess","started":"helper"}]}` + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	child, err := database.GetSession(t.Context(), "helper")
	require.NoError(t, err)
	assert.Equal(t, "subagent", child.RelationshipType)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "launcher", *child.ParentSessionID)
}

func TestClaudePureCopyMarkedForkStaysBrowsable(t *testing.T) {
	root := t.TempDir()
	project := filepath.Join(root, "project")
	require.NoError(t, os.MkdirAll(project, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(project, "parent.jsonl"),
		[]byte(claudeForkTestLine("user", "u1", "null", "parent", "00", "")), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(project, "fork.jsonl"),
		[]byte(claudeForkTestLine("user", "u1", "null", "fork", "00", `"forkedFrom":{"sessionId":"parent"},`)), 0o600))
	database, engine := newClaudeForkTestEngine(t, root)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	fork, err := database.GetSession(t.Context(), "fork")
	require.NoError(t, err)
	require.NotNil(t, fork)
	require.NotNil(t, fork.ParentSessionID)
	assert.Equal(t, "parent", *fork.ParentSessionID)
}
