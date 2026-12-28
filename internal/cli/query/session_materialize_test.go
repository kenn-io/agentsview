package query

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/db"
)

func TestLoadMaterializeSessionMissing(t *testing.T) {
	database, err := archivedb.Wrap(db.OpenIsolatedContext(t.Context(), filepath.Join(t.TempDir(), "sessions.db")))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, database.Close()) })

	session, err := loadMaterializeSession(t.Context(), database, "missing-id", "missing")
	assert.Nil(t, session)
	require.EqualError(t, err, "session not in local archive: missing")
}

func TestSessionMaterializeRejectsRemoteBackends(t *testing.T) {
	for _, flag := range []string{"--server=http://127.0.0.1:1", "--pg", "--server-token-file="} {
		t.Run(flag, func(t *testing.T) {
			clitest.NewAgentDataDir(t)
			_, err := clitest.ExecuteCommand(newRootCommand(), "session", "materialize", "fixture", "--cwd", t.TempDir(), flag)
			require.ErrorContains(t, err, "requires the local archive")
		})
	}
}

func TestSessionMaterializeUsageOnly(t *testing.T) {
	clitest.NewAgentDataDir(t)
	t.Setenv("AGENTSVIEW_ARCHIVE_CONTENT", "usage")
	_, err := clitest.ExecuteCommand(newRootCommand(), "session", "materialize", "fixture", "--cwd", t.TempDir())
	require.ErrorContains(t, err, "archive_content=usage")
}

func TestCodexMaterializeCommand(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	root, home, cwd := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "checkout space")
	require.NoError(t, os.Mkdir(cwd, 0o700))
	t.Setenv("CODEX_HOME", home)
	t.Setenv("CODEX_SESSIONS_DIR", "")
	const machine = "0123456789abcdef0123456789abcdef"
	const id = "11111111-1111-4111-8111-111111111111"
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "telemetry-install-id"), []byte(machine), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte(fmt.Sprintf("[agents.codex]\ndirs = [%q]\n", root)), 0o600))
	name := filepath.Join(root, "2026", "01", "01", "rollout-2026-01-01T01-00-00-"+id+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o700))
	require.NoError(t, os.WriteFile(name, []byte(fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q}}`+"\n", id)), 0o600))
	database, err := archivedb.Wrap(db.OpenIsolatedContext(t.Context(), filepath.Join(dataDir, "sessions.db")))
	require.NoError(t, err)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "codex:" + id, Agent: "codex", Machine: machine, Project: "fixture", FilePath: &name}))
	require.NoError(t, database.Close())
	output, err := clitest.ExecuteCommand(newRootCommand(), "session", "materialize", "codex:"+id, "--cwd", cwd, "--json")
	require.NoError(t, err, output)
	var result struct {
		Command string   `json:"command"`
		Paths   []string `json:"paths"`
		Status  string   `json:"status"`
	}
	require.NoError(t, json.Unmarshal([]byte(output), &result))
	assert.Equal(t, "installed", result.Status)
	require.Len(t, result.Paths, 1)
	assert.Equal(t, filepath.Base(name), filepath.Base(result.Paths[0]))
	assert.Contains(t, result.Command, "codex resume ")
	assert.Contains(t, result.Command, id)
	assert.Contains(t, result.Command, " -C ")
	assert.Contains(t, result.Command, cwd)
	human, err := clitest.ExecuteCommand(newRootCommand(), "session", "materialize", "codex:"+id, "--cwd", cwd)
	require.NoError(t, err, human)
	assert.Contains(t, human, result.Command)
	require.NoError(t, os.Remove(name))
	output, err = clitest.ExecuteCommand(newRootCommand(), "session", "materialize", "codex:"+id, "--cwd", cwd)
	require.Error(t, err)
	assert.NotContains(t, output, "codex resume")
}
