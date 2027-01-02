package sessionwrite_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
)

// Grok adds a subagent's usage to its parent. Once the subagent's folder is
// gone, a parse can no longer take that part out, but the archive still has both.
func TestGrokSubagentUsageStaysOutOfParentAfterCleanup(t *testing.T) {
	t.Parallel()
	const parent, child = "019f6000-0000-7000-8000-000000000021", "019f6000-0000-7000-8000-000000000022"
	for _, archivedFirst := range []bool{true, false} {
		root := t.TempDir()
		require.NoError(t, os.CopyFS(root, os.DirFS("../../parser/testdata/data-version-corpus/grok")))
		childDir := filepath.Join(root, "%2Fworkspace%2Fproject", child)
		database := dbtest.OpenTestDB(t)
		engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
			AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}}, Machine: "local",
		})
		t.Cleanup(engine.Close)
		check := func(id string, input, output int) {
			t.Helper()
			events, err := database.GetUsageEvents(t.Context(), "grok:"+id)
			require.NoError(t, err)
			require.Len(t, events, 1)
			assert.Equal(t, input, events[0].InputTokens)
			session, err := database.GetSession(t.Context(), "grok:"+id)
			require.NoError(t, err)
			require.NotNil(t, session)
			assert.Equal(t, output, session.TotalOutputTokens)
		}
		if archivedFirst {
			engine.SyncAll(t.Context(), nil)
			check(parent, 70_000, 7_000)
			check(child, 30_000, 3_000)
		}
		require.NoError(t, os.RemoveAll(childDir))
		for _, run := range []func(){
			func() { engine.SyncAll(t.Context(), nil) },
			func() { require.False(t, engine.ResyncAll(t.Context(), nil).Aborted) },
		} {
			run()
			if archivedFirst {
				check(parent, 70_000, 7_000)
				check(child, 30_000, 3_000)
			} else {
				check(parent, 100_000, 10_000)
			}
		}
	}
}

// One of two missing logs comes back. Its part is taken out, although the other
// log is still missing.
func TestGrokSubagentLogThatComesBackIsTakenOut(t *testing.T) {
	t.Parallel()
	const parent, child, other = "019f6000-0000-7000-8000-000000000021", "019f6000-0000-7000-8000-000000000022", "019f6000-0000-7000-8000-000000000023"
	root := t.TempDir()
	require.NoError(t, os.CopyFS(root, os.DirFS("../../parser/testdata/data-version-corpus/grok")))
	project := filepath.Join(root, "%2Fworkspace%2Fproject")
	updates := filepath.Join(project, parent, "updates.jsonl")
	body, err := os.ReadFile(updates)
	require.NoError(t, err)
	lines := strings.SplitAfter(string(body), "\n")
	require.Len(t, lines, 4)
	second := strings.ReplaceAll(lines[0]+lines[1], child, other)
	turn := strings.Replace(lines[2], `"numTurns": 6`, `"numTurns": 4`, 1)
	require.NotEqual(t, lines[2], turn)
	require.NoError(t, os.WriteFile(updates, []byte(lines[0]+lines[1]+second+turn), 0o600))
	away := filepath.Join(t.TempDir(), "child")
	require.NoError(t, os.Rename(filepath.Join(project, child), away))

	database := dbtest.OpenTestDB(t)
	engine := sync.NewEngine(t.Context(), database, sync.EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentGrok: {root}}, Machine: "local",
	})
	t.Cleanup(engine.Close)
	for _, want := range []int{100_000, 70_000} {
		engine.SyncAll(t.Context(), nil)
		events, err := database.GetUsageEvents(t.Context(), "grok:"+parent)
		require.NoError(t, err)
		require.Len(t, events, 1)
		assert.Equal(t, want, events[0].InputTokens)
		if want == 100_000 {
			require.NoError(t, os.Rename(away, filepath.Join(project, child)))
		}
	}
}
