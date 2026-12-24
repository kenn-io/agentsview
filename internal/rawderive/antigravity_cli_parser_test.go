package rawderive

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
)

func TestProviderParserHostedAntigravityCLI(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sqlite bool
		nested bool
	}{
		{name: "implicit/standalone"},
		{name: "implicit/T3 instance", nested: true},
		{name: "SQLite/standalone", sqlite: true},
		{name: "SQLite/T3 instance", sqlite: true, nested: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sqlite, nested := tc.sqlite, tc.nested
			configured := t.TempDir()
			root := configured
			if nested {
				configured = filepath.Join(configured, "providers", "antigravity")
				root = filepath.Join(configured, "aaaaaaaaaaaaaaaa", "antigravity-acp")
			}
			const id = "11111111-2222-3333-4444-555555555551"
			primary := filepath.Join(root, "implicit", id+".pb")
			if sqlite {
				primary = filepath.Join(root, "conversations", id+".db")
				require.NoError(t, os.MkdirAll(filepath.Dir(primary), 0o700))
				db, err := sql.Open("sqlite3", primary)
				require.NoError(t, err)
				_, err = db.ExecContext(t.Context(), `CREATE TABLE steps(idx INTEGER PRIMARY KEY, step_type INTEGER, status INTEGER, has_subtrajectory NUMERIC, metadata BLOB, error_details BLOB, permissions BLOB, task_details BLOB, render_info BLOB, step_payload BLOB, step_format INTEGER); INSERT INTO steps(idx,step_type,step_payload) VALUES (0,14,X'0001')`)
				require.NoError(t, err)
				require.NoError(t, db.Close())
				writePiDeriveFixture(t, filepath.Join(root, "conversations", id+".trajectory.json"), `{"trajectoryId":"traj","cascadeId":"`+id+`","steps":[{"type":"CORTEX_STEP_TYPE_USER_INPUT","status":"STATUS_COMPLETED","metadata":{"createdAt":"2026-06-10T20:40:00Z"},"userInput":{"userResponse":"archive this conversation"}},{"type":"CORTEX_STEP_TYPE_PLANNER_RESPONSE","status":"STATUS_COMPLETED","metadata":{"createdAt":"2026-06-10T20:41:00Z"},"plannerResponse":{"response":"archived","toolCalls":[{"name":"run_command","argumentsJson":"{\"command\":\"ls\"}","id":"tc-1"}]}}]}`)
			}
			if !sqlite {
				writePiDeriveFixture(t, primary, "synthetic encrypted placeholder")
			}
			writePiDeriveFixture(t, filepath.Join(root, "brain", id, "task.md"), "# Archive the conversation\nKeep the transcript available.")
			writePiDeriveFixture(t, filepath.Join(root, "history.jsonl"), `{"display":"archive this conversation","timestamp":1779000000000,"conversationId":"`+id+`"}`+"\n")
			summaries, err := sql.Open("sqlite3", filepath.Join(root, parser.AntigravitySummariesDBName))
			require.NoError(t, err)
			_, err = summaries.ExecContext(t.Context(), `PRAGMA journal_mode=WAL; CREATE TABLE conversation_summaries(conversation_id TEXT PRIMARY KEY, workspace_uris TEXT, parent_conversation_id TEXT, title TEXT); INSERT INTO conversation_summaries VALUES (?, '["file:///work/summary-project"]', '11111111-2222-3333-4444-555555555552', 'Archive this session'), ('other', '["file:///work/other"]', '', 'Other title')`, id)
			require.NoError(t, err)
			t.Cleanup(func() { summaries.Close() })
			provider, ok := providers.New(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{configured}, Machine: "collector"})
			require.True(t, ok)
			ordinary, err := provider.Discover(t.Context())
			require.NoError(t, err)
			require.Len(t, ordinary, 1)
			local, err := provider.Parse(parser.WithoutFilesystemProjectDiscovery(t.Context()), parser.ParseRequest{Source: ordinary[0]})
			require.NoError(t, err)
			require.Len(t, local.Results, 1)
			raw, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
			require.NoError(t, err)
			require.Len(t, raw.Sources, 1)
			manifest, objects := manifestFromCapturePlan(t, parser.AgentAntigravityCLI, provider, raw.Sources[0])
			require.NoError(t, summaries.Close())
			require.NoError(t, os.RemoveAll(configured))
			hosted := derivePiManifest(t, manifest, objects)
			require.Len(t, hosted.Outcome.Results, 1)
			if sqlite {
				assert.True(t, hosted.Outcome.ForceReplace)
			}
			got := hosted.Outcome.Results[0].Result
			assert.Equal(t, local.Results[0].Result.Messages, got.Messages)
			assert.Equal(t, local.Results[0].Result.UsageEvents, got.UsageEvents)
			expected := local.Results[0].Result.Session
			assert.Equal(t, "summary_project", expected.Project)
			if sqlite {
				assert.Equal(t, "Archive this session", expected.SessionName)
			}
			assert.Equal(t, "antigravity-cli:11111111-2222-3333-4444-555555555552", expected.ParentSessionID)
			expected.Machine = got.Session.Machine
			expected.File = got.Session.File
			assert.Equal(t, expected, got.Session)
			assert.Equal(t, primary, got.Session.File.Path)
		})
	}
}
