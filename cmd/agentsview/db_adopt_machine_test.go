package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/query"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/service"
	agentsync "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestDBAdoptMachinePreservesUsageClassificationRepair(t *testing.T) {
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229fc"
	const id = "codex:" + uuid
	const ts = "2024-01-01T10:00:00Z"
	for _, policy := range []config.ArchiveContent{config.ArchiveContentUsage, config.ArchiveContentFull} {
		t.Run(string(policy), func(t *testing.T) {
			clitest.IsolateDirectCLISources(t)
			dir := clitest.DataDir(t)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("archive_content = '"+string(policy)+"'\n"), 0o600))
			root := t.TempDir()
			source := filepath.Join(root, "2024", "01", "01", "rollout-2024-01-01T10-00-00-"+uuid+".jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(source), 0o755))
			prefix := testjsonl.JoinJSONL(
				testjsonl.CodexSessionMetaJSON(uuid, "/workspace/project-a", "codex_cli_rs", ts),
				testjsonl.CodexTurnContextJSON("gpt-5.5", ts),
				testjsonl.CodexMsgJSON("user", "question", ts),
				testjsonl.CodexMsgJSON("assistant", "answer", ts),
				`{"timestamp":"2024-01-01T10:00:00Z","type":"response_item","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":"thinking"}]}}`,
			)
			require.NoError(t, os.WriteFile(source, []byte(prefix), 0o600))
			path := filepath.Join(dir, "sessions.db")
			database, err := archivedb.Wrap(db.OpenWithArchiveContent(t.Context(), path, policy))
			require.NoError(t, err)
			t.Cleanup(func() { _ = database.Close() })
			cfg := agentsync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "oldhost.example", ArchiveContent: policy}
			engine := agentsync.NewEngine(t.Context(), database, cfg)
			require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
			engine.Close()
			require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
				if policy == config.ArchiveContentUsage {
					if _, err := tx.ExecContext(t.Context(), `UPDATE messages SET has_thinking = 0 WHERE session_id = ?`, id); err != nil {
						return err
					}
				}
				if _, err := tx.ExecContext(t.Context(), `UPDATE sessions SET data_version = 203 WHERE id = ?`, id); err != nil {
					return err
				}
				_, err := tx.ExecContext(t.Context(), `PRAGMA user_version = 203`)
				return err
			}))
			require.NoError(t, database.Close())
			_, err = clitest.ExecuteCommand(newRootCommand(), "db", "adopt-machine", "oldhost.example")
			require.NoError(t, err)
			database, err = archivedb.Wrap(db.OpenWithArchiveContent(t.Context(), path, policy))
			require.NoError(t, err)
			if policy == config.ArchiveContentUsage {
				assert.Equal(t, 203, database.GetSessionDataVersion(t.Context(), id))
			}
			local, err := config.LoadMinimal()
			require.NoError(t, err)
			cfg.Machine = local.InstallationID
			engine = agentsync.NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)
			f, err := os.OpenFile(source, os.O_APPEND|os.O_WRONLY, 0o600)
			require.NoError(t, err)
			_, err = f.WriteString(testjsonl.JoinJSONL(testjsonl.CodexTokenCountJSON(ts, 200, 20, 1000)))
			require.NoError(t, err)
			require.NoError(t, f.Close())
			result := engine.SyncAll(t.Context(), nil)
			require.Zero(t, result.Failed)
			require.Equal(t, 1, result.Synced)
			assert.Equal(t, db.CurrentDataVersion(), database.GetSessionDataVersion(t.Context(), id))
			got, err := database.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			fresh, err := archivedb.Wrap(db.OpenWithArchiveContent(t.Context(), filepath.Join(t.TempDir(), "fresh.db"), policy))
			require.NoError(t, err)
			t.Cleanup(func() { _ = fresh.Close() })
			full := agentsync.NewEngine(t.Context(), fresh, cfg)
			t.Cleanup(full.Close)
			require.Equal(t, 1, full.SyncAll(t.Context(), nil).Synced)
			want, err := fresh.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, got, len(want))
			var countedReasoning bool
			for i := range want {
				if want[i].HasThinking {
					assert.NotEmpty(t, want[i].TokenUsage)
					countedReasoning = true
				}
				assert.Equal(t, want[i].Role, got[i].Role)
				assert.Equal(t, want[i].HasThinking, got[i].HasThinking)
				assert.Equal(t, want[i].TokenUsage, got[i].TokenUsage)
			}
			assert.True(t, countedReasoning)
		})
	}
}

func TestDBAdoptMachineRepairsSelectedHistoryAndBareCodebuffLookup(t *testing.T) {
	clitest.IsolateDirectCLISources(t)
	dir := clitest.DataDir(t)
	database, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(dir, "sessions.db")))
	require.NoError(t, err)
	const sessionID = "codebuff:project:1704067200"
	for id, machine := range map[string]string{
		sessionID: "oldhost.example", "older-session": "olderhost.example", "peer-session": clitest.WideName,
	} {
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{
			ID: id, Machine: machine, Project: "project", Agent: "codebuff", UserMessageCount: 2,
		}))
	}
	require.NoError(t, database.Close())
	cfg, err := config.LoadMinimal()
	require.NoError(t, err)
	// Startup records the installation without claiming unowned history.
	database, err = daemonctl.OpenDB(t.Context(), cfg)
	require.NoError(t, err)
	history, err := database.GetSession(t.Context(), sessionID)
	require.NoError(t, err)
	assert.Equal(t, "oldhost.example", history.Machine)
	require.NoError(t, database.Close())
	output, err := clitest.ExecuteCommand(newRootCommand(), "db", "adopt-machine", "--list")
	require.NoError(t, err)
	assert.Contains(t, output, "oldhost.example")
	clitest.AssertColumnAligned(t, output, "Worktree rules", "0", "0", "0")
	_, err = clitest.ExecuteCommand(newRootCommand(), "db", "adopt-machine", "misspelled.example")
	require.ErrorContains(t, err, "not recorded")
	_, err = clitest.ExecuteCommand(newRootCommand(), "db", "adopt-machine", "oldhost.example", "olderhost.example")
	require.NoError(t, err)
	database, err = daemonctl.OpenDB(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })
	for _, id := range []string{sessionID, "older-session"} {
		session, err := database.GetSession(t.Context(), id)
		require.NoError(t, err)
		assert.Equal(t, cfg.InstallationID, session.Machine)
	}
	peer, err := database.GetSession(t.Context(), "peer-session")
	require.NoError(t, err)
	assert.Equal(t, clitest.WideName, peer.Machine)
	resolved, err := query.ResolveBareCodebuffID(t.Context(), service.NewDirectBackend(database, nil), &cfg, "1704067200", "local")
	require.NoError(t, err)
	assert.Equal(t, sessionID, resolved)
}

func TestDBAdoptMachineRequiresExplicitSelection(t *testing.T) {
	t.Parallel()
	cmd := newDBAdoptMachineCommand()
	cmd.SetArgs(nil)
	require.ErrorContains(t, cmd.Execute(), "select one or more")
}
