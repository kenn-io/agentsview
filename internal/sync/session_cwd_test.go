package sync_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/aider"
	"go.kenn.io/agentsview/internal/sync"
)

func TestSessionCwdFilterAndUpgrade(t *testing.T) {
	t.Parallel()
	for _, agent := range []parser.AgentType{parser.AgentAider, parser.AgentCopilot, parser.AgentGemini} {
		t.Run(string(agent), func(t *testing.T) {
			t.Parallel()
			testSessionCwd(t, agent)
		})
	}
}

func testSessionCwd(t *testing.T, agent parser.AgentType) {
	t.Helper()
	ctx := t.Context()
	root := t.TempDir()
	allowed := filepath.Join(root, "allowed")
	projects := map[string]string{}
	for _, name := range []string{"allowed", "outside"} {
		cwd := filepath.Join(root, name)
		var path, body string
		switch agent {
		case parser.AgentAider:
			path = filepath.Join(cwd, aider.AiderHistoryFileName())
			body = "# aider chat started at 2026-06-09 14:01:00\n#### prompt  \nanswer\n"
		case parser.AgentCopilot:
			path = filepath.Join(root, "session-state", name+".jsonl")
			body = fmt.Sprintf(`{"type":"session.start","data":{"sessionId":%q,"context":{"cwd":%q}}}
{"type":"user.message","data":{"content":"hello"}}
`, name, cwd)
		case parser.AgentGemini:
			projects[cwd] = name
			path = filepath.Join(root, "tmp", name, "chats", "session-2026-06-19T12-00-"+name+".json")
			body = fmt.Sprintf(`{"sessionId":%q,"messages":[{"type":"user","content":"hello"}]}`, name)
		default:
			require.FailNowf(t, "unsupported agent", "%s", agent)
		}
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	}
	if agent == parser.AgentGemini {
		data, err := json.Marshal(map[string]any{"projects": projects})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(root, "projects.json"), data, 0o600))
	}
	archivePath := filepath.Join(t.TempDir(), "archive.db")
	cfg := sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local", IncludeCwdPrefixes: []string{allowed}}
	var id, source string
	func() {
		database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), archivePath))
		require.NoError(t, err)
		defer func() { assert.NoError(t, database.Close()) }()
		engine := sync.NewEngine(t.Context(), database, cfg)
		defer engine.Close()
		if agent == parser.AgentGemini {
			require.NoError(t, engine.ReconcileWatchRoots(t.Context(), []string{root}, false))
		} else {
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
		}
		sessions, err := database.ListSessions(t.Context(), db.SessionFilter{})
		require.NoError(t, err)
		require.Len(t, sessions.Sessions, 1)
		id = sessions.Sessions[0].ID
		source = database.GetSessionFilePath(t.Context(), id)
		require.NotEmpty(t, source)
		session, err := database.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, session)
		assert.Equal(t, allowed, session.Cwd)
	}()
	if agent == parser.AgentGemini {
		return
	}
	archive, err := sql.Open("sqlite3", archivePath)
	require.NoError(t, err)
	_, err = archive.ExecContext(ctx, `UPDATE sessions SET cwd = '', data_version = 266 WHERE id = ?`, id)
	require.NoError(t, err)
	_, err = archive.ExecContext(ctx, `PRAGMA user_version = 266`)
	require.NoError(t, err)
	require.NoError(t, archive.Close())
	reopened, err := archivedb.Wrap(db.OpenIsolated(ctx, archivePath))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, reopened.Close()) })
	engine := sync.NewEngine(ctx, reopened, cfg)
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(ctx, nil).Synced)
	after, err := reopened.GetSessionFull(ctx, id)
	require.NoError(t, err)
	require.NotNil(t, after)
	assert.Equal(t, allowed, after.Cwd)
	assert.Equal(t, source, reopened.GetSessionFilePath(ctx, id))
}
