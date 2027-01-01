package sessionwrite_test

import (
	"os"
	"path/filepath"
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
