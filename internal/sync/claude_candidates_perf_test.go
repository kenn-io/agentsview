package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
)

func setupClaudeChangedPathFixture(tb testing.TB, unrelatedCount int) (*Engine, string, string) {
	tb.Helper()
	root := tb.TempDir()
	for _, project := range []string{"project-a", "project-b"} {
		require.NoError(tb, os.Mkdir(filepath.Join(root, project), 0o700))
	}
	changed := filepath.Join(root, "project-a", "shared.jsonl")
	duplicate := filepath.Join(root, "project-b", "shared.jsonl")
	require.NoError(tb, os.WriteFile(changed, []byte("{}\n"), 0o600))
	require.NoError(tb, os.WriteFile(duplicate, []byte("{}\n"), 0o600))
	require.NoError(tb, os.Chtimes(changed, time.Unix(100, 0), time.Unix(100, 0)))
	require.NoError(tb, os.Chtimes(duplicate, time.Unix(200, 0), time.Unix(200, 0)))
	for i := range unrelatedCount {
		require.NoError(tb, os.WriteFile(filepath.Join(root, "project-a", fmt.Sprintf("unrelated-%d.jsonl", i)), nil, 0o600))
	}
	database := openTestDB(tb)
	engine := NewEngine(tb.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}}})
	tb.Cleanup(engine.Close)
	return engine, changed, duplicate
}

func TestClaudeChangedPathPrefersNewerDuplicateAndRecoversAfterDelete(t *testing.T) {
	t.Parallel()
	engine, changed, duplicate := setupClaudeChangedPathFixture(t, 8)
	files, err := engine.classifyPaths(t.Context(), []string{changed})
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, duplicate, files[0].Path, "the newer duplicate must still win")
	require.NoError(t, os.Remove(duplicate))
	files, err = engine.classifyPaths(t.Context(), []string{changed})
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, changed, files[0].Path, "a deleted duplicate must not stay selected")
}

func BenchmarkClaudeClassifyChangedPath(b *testing.B) {
	routeBenchLogs(b)
	for _, size := range []int{8, 2000} {
		b.Run("unrelated_"+strconv.Itoa(size), func(b *testing.B) {
			engine, changed, duplicate := setupClaudeChangedPathFixture(b, size)
			paths := []string{changed}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				files, err := engine.classifyPaths(b.Context(), paths)
				require.NoError(b, err)
				require.Len(b, files, 1)
				require.Equal(b, duplicate, files[0].Path)
			}
		})
	}
}
