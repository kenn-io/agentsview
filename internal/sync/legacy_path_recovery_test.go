package sync_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// An archive written before path evidence existed holds unverified paths.
// Reparsing a source that records the same root must verify them again.
func TestReparseRecoversLegacyPathEvidence(t *testing.T) {
	cwd := t.TempDir()
	for _, tc := range []struct {
		agent parser.AgentType
		id    string
		write func(t *testing.T, env *testEnv)
	}{
		{parser.AgentClaude, "legacy", func(t *testing.T, env *testEnv) {
			content := testjsonl.NewSessionBuilder().
				AddClaudeUser(tsEarly, "Hello", cwd).
				AddClaudeAssistant(tsEarlyS5, "Hi").String()
			env.writeClaudeSessionForProject(t, cwd, "legacy.jsonl", content)
		}},
		{parser.AgentCodex, "codex:legacy-codex", func(t *testing.T, env *testEnv) {
			content := testjsonl.NewSessionBuilder().
				AddCodexMeta(tsEarly, "legacy-codex", cwd, "codex_cli_rs").
				AddCodexMessage(tsEarlyS5, "user", "Hello").
				AddCodexMessage(tsEarlyS5, "assistant", "Hi").String()
			env.writeCodexSession(t, filepath.Join("2024", "01", "01"),
				"rollout-2024-01-01T10-00-00-legacy-codex.jsonl", content)
		}},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			env := setupSingleAgentTestEnv(t, tc.agent)
			tc.write(t, env)
			env.engine.SyncAll(t.Context(), nil)
			read := func() (exact bool) {
				require.NoError(t, env.db.Reader().QueryRow(t.Context(),
					`SELECT path_exact FROM session_project_identity_snapshots WHERE session_id = ?`,
					tc.id).Scan(&exact))
				return exact
			}
			require.True(t, read(), "a fresh sync verifies the source cwd")
			for _, resync := range []bool{false, true} {
				require.NoError(t, env.db.Update(t.Context(), func(tx *sql.Tx) error {
					if _, err := tx.Exec(`UPDATE session_project_identity_snapshots SET path_exact = 0`); err != nil {
						return err
					}
					_, err := tx.Exec(`UPDATE sessions SET data_version = 224`)
					return err
				}))
				if resync {
					env.engine.ResyncAll(t.Context(), nil)
				} else {
					env.engine.SyncAll(t.Context(), nil)
				}
				assert.True(t, read(), "resync=%v", resync)
			}
		})
	}
}
