package sessionwrite

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db/conversationdb"
	"go.kenn.io/agentsview/internal/db/exportdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func importRepositoryTouchSession(t *testing.T, agent parser.AgentType, sourceRoot, path, content string) (*archivedb.DB, string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	provider, ok := providers.New(agent, parser.ProviderConfig{Roots: []string{sourceRoot}, Machine: "local"})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)
	parsed, err := provider.Parse(t.Context(), parser.ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, parsed.Results, 1)
	database := dbtest.OpenTestDB(t)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	writer := newTestWriter(t, database, &Writer{Machine: "local"})
	result := parsed.Results[0].Result
	outcome := writer.WriteBatchWithOutcome([]PendingWrite{{Sess: result.Session, Msgs: result.Messages}}, ModeDefault, true)
	require.Equal(t, 1, outcome.WrittenSessions)
	require.Zero(t, outcome.FailedSessions)
	return database, result.Session.ID
}

func TestNativeParserRepositoryTouches(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentCodex} {
		t.Run(string(agent), func(t *testing.T) {
			root := t.TempDir()
			for _, name := range []string{"app", "lib"} {
				require.NoError(t, os.MkdirAll(filepath.Join(root, name, ".git"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(root, name, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/"+name+".git\n"), 0o644))
			}
			const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229e1"
			const start = "2026-07-28T12:00:00Z"
			const end = "2026-07-28T12:01:00Z"
			sourceRoot := filepath.Join(root, "sources")
			var path, content string
			if agent == parser.AgentClaude {
				path = filepath.Join(sourceRoot, "project", uuid+".jsonl")
				content = testjsonl.JoinJSONL(testjsonl.ClaudeUserJSON("work", start, root), testjsonl.ClaudeAssistantJSON([]map[string]any{
					{"type": "tool_use", "id": "a", "name": "Read", "input": map[string]any{"file_path": filepath.Join(root, "app", "file")}},
					{"type": "tool_use", "id": "b", "name": "Read", "input": map[string]any{"file_path": filepath.Join(root, "lib", "file")}},
				}, end))
			} else {
				path = filepath.Join(sourceRoot, "2026", "07", "28", "rollout-2026-07-28T12-00-00-"+uuid+".jsonl")
				patch := "*** Begin Patch\n*** Update File: app/file\n@@\n-old\n+new\n*** Update File: lib/file\n@@\n-old\n+new\n*** End Patch"
				content = testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(uuid, root, "codex_cli_rs", start), testjsonl.CodexMsgJSON("user", "work", start), testjsonl.CodexFunctionCallArgsJSON("apply_patch", map[string]any{"patch": patch}, end))
			}
			database, sessionID := importRepositoryTouchSession(t, agent, sourceRoot, path, content)
			rows, err := database.Reader().QueryContext(t.Context(), `SELECT repository_touches FROM tool_calls WHERE session_id=? ORDER BY call_index`, sessionID)
			require.NoError(t, err)
			defer rows.Close()
			var touches []string
			for rows.Next() {
				var raw string
				require.NoError(t, rows.Scan(&raw))
				touches = append(touches, raw)
			}
			require.NoError(t, rows.Err())
			require.Len(t, touches, 2)
			assert.Contains(t, touches[0], "example.com/app")
			assert.Contains(t, touches[1], "example.com/lib")
		})
	}
}

func TestConversationExportRepositoryTouches(t *testing.T) {
	t.Parallel()
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentCodex} {
		t.Run(string(agent), func(t *testing.T) {
			t.Parallel()
			checkConversationRepositoryTouches(t, agent)
		})
	}
}

func checkConversationRepositoryTouches(t *testing.T, agent parser.AgentType) {
	t.Helper()
	root := t.TempDir()
	for _, name := range []string{"app", "lib", "payments"} {
		dir := filepath.Join(root, name, ".git")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config"), []byte("[remote \"origin\"]\nurl = https://example.com/"+name+".git\n"), 0o644))
	}
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229e1"
	sourceRoot := filepath.Join(root, "sources")
	app := filepath.Join(root, "app")
	path := filepath.Join(sourceRoot, "project", uuid+".jsonl")
	content := testjsonl.JoinJSONL(testjsonl.ClaudeUserJSON("work", "2026-07-28T12:00:00Z", app), testjsonl.ClaudeAssistantJSON([]map[string]any{
		{"type": "tool_use", "id": "a", "name": "Bash", "input": map[string]any{"command": "cat ../lib/file; cd ../payments && cat secret.go"}},
		{"type": "tool_use", "id": "b", "name": "Edit", "input": map[string]any{"file_path": filepath.Join(root, "app", "file")}},
		{"type": "tool_use", "id": "c", "name": "Edit", "input": map[string]any{"file_path": filepath.Join(root, "lib", "file")}},
	}, "2026-07-28T12:01:00Z"))
	if agent == parser.AgentCodex {
		path = filepath.Join(sourceRoot, "2026", "07", "28", "rollout-2026-07-28T12-00-00-"+uuid+".jsonl")
		content = testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(uuid, app, "codex_cli_rs", "2026-07-28T12:00:00Z"), testjsonl.CodexMsgJSON("user", "work", "2026-07-28T12:00:00Z"), testjsonl.CodexFunctionCallArgsJSON("exec_command", map[string]any{"cmd": "git -C ../payments log"}, "2026-07-28T12:01:00Z"))
	}
	database, sessionID := importRepositoryTouchSession(t, agent, sourceRoot, path, content)
	page, err := database.ExportConversationChanges(t.Context(), conversationdb.ConversationExportOptions{ToolSummaries: true, Repositories: true})
	require.NoError(t, err)
	var refs []export.ProjectReference
	for _, change := range page.Changes {
		if change.Type == "tool_summary" {
			refs = change.Repositories
		}
	}
	if agent == parser.AgentClaude {
		require.Len(t, refs, 3)
		assert.Equal(t, "app", refs[0].DisplayLabel)
		assert.Equal(t, "lib", refs[1].DisplayLabel)
	} else {
		require.Len(t, refs, 1)
	}
	for _, ref := range refs[:len(refs)-1] {
		assert.Equal(t, export.ProjectResolutionResolved, ref.Resolution)
	}
	last := refs[len(refs)-1]
	assert.Equal(t, "payments", last.DisplayLabel)
	assert.NotNil(t, last.Identity)
	assert.Equal(t, export.ProjectResolutionAmbiguous, last.Resolution)
	encoded, err := json.Marshal(refs)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), `"shell"`)
	var streamed []export.ProjectReference
	err = database.ExportConversationSession(t.Context(), exportdb.ConversationSessionOptions{SessionID: sessionID, ToolSummaries: true, Repositories: true}, func(record any) error {
		if change, ok := record.(exportdb.ConversationSessionChange); ok && change.Type == "tool_summary" {
			streamed = change.Repositories
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, refs, streamed)
}

func TestRepositoryTouchWorkingDirectoryPrecedence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		input string
		want  string
	}{
		{`{"workdir":"dir a","cwd":"dir b","file_path":"file"}`, "dir a"},
		{`{"workdir":" ","cwd":"dir b","file_path":"file"}`, "dir b"},
		{`{"working_directory":"dir c","file_path":"file"}`, ""},
		{`{"workdir":" dir ","file_path":"file"}`, " dir "},
		{`{"workdir":"dir a","workdir":"dir b","file_path":"file"}`, "dir a"},
	} {
		locations := repositoryTouchLocations("root", db.ToolCall{InputJSON: tc.input})
		if tc.want == "" {
			assert.Equal(t, []string{filepath.Join("root", "file")}, locations)
		} else {
			assert.Equal(t, []string{filepath.Join("root", tc.want), filepath.Join("root", tc.want, "file")}, locations)
		}
	}
}

func TestRepositoryTouchScopeFailureRetriesSessionWrite(t *testing.T) {
	for _, bulk := range []bool{false, true} {
		t.Run(fmt.Sprint("bulk=", bulk), func(t *testing.T) {
			ctx := t.Context()
			database := dbtest.OpenTestDB(t)
			raw, err := sql.Open("sqlite3", database.Path())
			require.NoError(t, err)
			t.Cleanup(func() { _ = raw.Close() })
			var salt string
			require.NoError(t, raw.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key='archive_salt'`).Scan(&salt))
			_, err = raw.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key='archive_salt'`)
			require.NoError(t, err)
			writer := newTestWriter(t, database, &Writer{Machine: "local"})
			write := PendingWrite{Sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "app"}, Msgs: []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleUser, Content: "work"}}}
			run := func() BatchOutcome {
				if bulk {
					return writer.WriteBatchBulkWithOutcomeContext(ctx, []PendingWrite{write}, false)
				}
				return writer.WriteBatchContext(ctx, []PendingWrite{write}, ModeDefault, true)
			}
			result := run()
			require.ErrorIs(t, result.Err, db.ErrArchiveSaltMissing)
			require.Equal(t, 1, result.FailedSessions)
			_, err = raw.ExecContext(ctx, `INSERT INTO archive_metadata(key,value) VALUES('archive_salt',?)`, salt)
			require.NoError(t, err)
			result = run()
			require.NoError(t, result.Err)
			assert.Equal(t, 1, result.WrittenSessions)
		})
	}
}

func TestRepositoryTouchesTranscriptPolicyWorkdir(t *testing.T) {
	t.Parallel()
	checkToolWorkdir(t, config.ArchiveContentTranscripts, 0)
}

func TestRepositoryTouchesExpiredPayloadWorkdir(t *testing.T) {
	t.Parallel()
	checkToolWorkdir(t, config.ArchiveContentFull, 30)
}

func checkToolWorkdir(t *testing.T, policy config.ArchiveContent, days int) {
	t.Helper()
	database := dbtest.OpenTestDB(t)
	database.SetArchiveContent(policy)
	database.ToolPayloadRetentionDays = days
	root := t.TempDir()
	checkout := filepath.Join(root, "app")
	require.NoError(t, os.MkdirAll(filepath.Join(checkout, ".git"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(checkout, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/app.git\n"), 0o644))
	writer := newTestWriter(t, database, &Writer{Machine: "local"})
	write := PendingWrite{
		Sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "notes", Cwd: root},
		Msgs: []parser.ParsedMessage{{
			Ordinal: 0, Timestamp: time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC), Role: parser.RoleAssistant, Content: "done",
			ToolCalls: []parser.ParsedToolCall{{
				ToolUseID: "call", ToolName: "read", InputJSON: fmt.Sprintf(`{"workdir":%q,"file_path":"file"}`, checkout),
			}},
		}},
	}
	outcome := writer.WriteBatchWithOutcome([]PendingWrite{write}, ModeDefault, true)
	require.Zero(t, outcome.FailedSessions)
	var input, raw sql.NullString
	require.NoError(t, database.Reader().QueryRowContext(t.Context(), `SELECT input_json,repository_touches FROM tool_calls WHERE session_id='s' AND tool_use_id='call'`).Scan(&input, &raw))
	assert.False(t, input.Valid)
	require.True(t, raw.Valid)
	assert.Contains(t, raw.String, "example.com/app")
}
