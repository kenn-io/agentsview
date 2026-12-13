package parser

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestRecordedWorkspacePathsPreserveSpaces(t *testing.T) {
	const path = "/work/project "
	t.Run("opencode", func(t *testing.T) {
		assert.Equal(t, path, resolveOpenCodeWorktree(path, ""))
		assert.Equal(t, path, resolveOpenCodeWorktree("/", path))
		stored, err := resolveOpenCodeStorageWorktree(filepath.Join(t.TempDir(), "session.json"), path)
		require.NoError(t, err)
		assert.Equal(t, path, stored)
	})
	t.Run("crush", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "projects.json")
		require.NoError(t, os.WriteFile(file, []byte(`{"projects":[{"path":"/work/project ","data_dir":"/data/project "}]}`), 0o600))
		dirs, mapping, err := readCrushProjects(file)
		require.NoError(t, err)
		data := filepath.Clean(filepath.FromSlash("/data/project "))
		require.Equal(t, []string{data}, dirs)
		assert.Equal(t, filepath.Clean(filepath.FromSlash(path)), mapping[data])
	})
	t.Run("devin", func(t *testing.T) {
		assert.Equal(t, path, devinTranscriptCWD(gjson.Parse(`{"working_directory":"/work/project "}`)))
		assert.Equal(t, path, devinTranscriptCWD(gjson.Parse(`{"workspace_dirs":[{"root_path":"/work/project "}]}`)))
		dbPath, _ := newDevinSessionFixture(t, devinSessionRow{ID: "session", WorkingDirectory: path}, `{"steps":[{"step_id":"a","source":"user","message":"hello"}]}`)
		session, _, err := parseDevinSession(t.Context(), dbPath, "session", "local")
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Equal(t, path, session.Cwd)
	})
	t.Run("antigravity", func(t *testing.T) {
		assert.Equal(t, path, normalizeAntigravityCLIWorkspace(path))
		assert.False(t, sameAntigravityWorkspace(path, "/work/project"))
		cachePath := filepath.Join(t.TempDir(), "cache.json")
		raw, err := json.Marshal(map[string]string{path: "session"})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(cachePath, raw, 0o600))
		assert.Equal(t, path, antigravityProjectMapFromLastConversations(cachePath)["session"])
		historyPath := filepath.Join(t.TempDir(), "history.jsonl")
		raw, err = json.Marshal(map[string]any{"display": antigravityCLINoToolCallNudge, "timestamp": 1, "workspace": path})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(historyPath, raw, 0o600))
		_, nudges := collectAntigravityHistoryMessages(historyPath, "session")
		require.Len(t, nudges, 1)
		assert.Equal(t, path, nudges[0].workspace)
		root := t.TempDir()
		writeAntigravityCLIProviderFixture(t, root, summaryTestCLIID)
		require.NoError(t, os.Remove(filepath.Join(root, "history.jsonl")))
		cache, err := json.Marshal(map[string]string{path: summaryTestCLIID})
		require.NoError(t, err)
		cachePath = filepath.Join(root, "cache", "last_conversations.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(cachePath), 0o755))
		require.NoError(t, os.WriteFile(cachePath, cache, 0o600))
		provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}, Machine: "machine"})
		require.True(t, ok)
		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		source := antigravitySourceAt(t, sources, filepath.Join(root, "conversations", summaryTestCLIID+".db"))
		source.CwdResolution, source.ProjectHint = SourceCwdResolution{}, ""
		outcome, err := provider.Parse(t.Context(), ParseRequest{Source: source})
		require.NoError(t, err)
		require.Len(t, outcome.Results, 1)
		assert.Equal(t, path, outcome.Results[0].Result.Session.Cwd)
	})
	t.Run("grok", func(t *testing.T) {
		summary := decodeGrokSummary([]byte(`{"cwd":"/work/project ","git_root_dir":"/work/repo ","source_workspace_dir":"/work/source "}`))
		assert.Equal(t, path, summary.Cwd)
		assert.Equal(t, "/work/repo ", summary.GitRootDir)
		assert.Equal(t, "/work/source ", summary.SourceWorkspaceDir)
		_, cwd := grokProjectAndCwd(t.Context(), grokSummaryFields{Cwd: path}, "")
		assert.Equal(t, path, cwd)
	})
}
