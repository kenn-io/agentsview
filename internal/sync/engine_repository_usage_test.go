package sync

import (
	"encoding/json"
	"encoding/json/jsontext"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

func TestIncrementalRepositoryTouchKeepsSavedLocalKeys(t *testing.T) {
	database := openTestDB(t)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	root := t.TempDir()
	for _, name := range []string{"app", "lib"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, name, ".git"), 0o755))
	}
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	first := []parser.ParsedMessage{
		{Ordinal: 0, Role: parser.RoleUser, Content: "first", Timestamp: start},
		{Ordinal: 1, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "a", ToolName: "Read", InputJSON: fmt.Sprintf(`{"workdir":%q,"file_path":%q}`, filepath.Join(root, "app"), filepath.Join(root, "lib", "file"))}}},
	}
	outcome := engine.writeBatchWithOutcome([]pendingWrite{{sess: parser.ParsedSession{ID: "s", Agent: parser.AgentCodex, Machine: "local", Project: "notes", Cwd: root, StartedAt: start, EndedAt: start.Add(time.Minute)}, msgs: first}}, syncWriteDefault, true)
	require.Zero(t, outcome.failedSessions)
	require.NoError(t, os.WriteFile(filepath.Join(root, "app", ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/team/app.git\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(root, "lib", ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/team/lib.git\n"), 0o644))
	engine.Close()
	engine = NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	more := []parser.ParsedMessage{
		{Ordinal: 2, Role: parser.RoleUser, Content: "second", Timestamp: start.Add(2 * time.Minute)},
		{Ordinal: 3, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(3 * time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "b", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(root, "lib", "other"))}, {ToolUseID: "b2", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(root, "lib", "again"))}}},
		{Ordinal: 4, Role: parser.RoleUser, Content: "third", Timestamp: start.Add(4 * time.Minute)},
		{Ordinal: 5, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(5 * time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":5}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "c", ToolName: "Read", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(root, "app", "file"))}}},
	}
	require.NoError(t, engine.writeIncremental(t.Context(), &incrementalUpdate{agent: parser.AgentCodex, sessionID: "s", machine: "local", cwd: root, msgs: more, msgCount: 6, userMsgCount: 3, endedAt: start.Add(5 * time.Minute)}))
	touches := storedRepositoryTouches(t, database, "s")
	require.Len(t, touches, 3)
	var early []export.ProjectReference
	require.NoError(t, json.Unmarshal([]byte(touches[1]), &early))
	require.Len(t, early, 2)
	// A saved local key could stand for another spelling of the folder, so a
	// remote found later does not claim it.
	require.Equal(t, export.ProjectKindMachineRoot, early[0].Identity.Kind)
	require.Equal(t, export.ProjectKindMachineRoot, early[1].Identity.Kind)
	require.Contains(t, touches[3], "example.com/team/lib")
	require.Contains(t, touches[5], "example.com/team/app")
}

// A local repository with no remote keeps an edit and a question in one row,
// from a subfolder or the workspace an Antigravity CLI source recorded.
func TestLocalRepositoryUsageStaysTogether(t *testing.T) {
	for _, agent := range []parser.AgentType{parser.AgentClaude, parser.AgentCodex, parser.AgentAntigravityCLI} {
		t.Run(string(agent), func(t *testing.T) {
			database := openTestDB(t)
			require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
			repo, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			cwd := filepath.Join(repo, "src")
			require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
			require.NoError(t, os.MkdirAll(cwd, 0o755))
			pw := pendingWrite{sess: parser.ParsedSession{ID: "s", Agent: agent, Machine: "local", Project: "src", Cwd: cwd}}
			if agent == parser.AgentAntigravityCLI {
				pw.sourceCwdResolution = parser.SourceCwdResolution{State: parser.SourceCwdResolved, Path: cwd}
			}
			start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
			pw.sess.StartedAt, pw.sess.EndedAt = start, start.Add(4*time.Minute)
			pw.msgs = []parser.ParsedMessage{
				{Ordinal: 0, Role: parser.RoleUser, Content: "edit", Timestamp: start},
				{Ordinal: 1, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "a", ToolName: "Edit", Category: "Edit", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(cwd, "main.go"))}}},
				{Ordinal: 2, Role: parser.RoleUser, Content: "question", Timestamp: start.Add(2 * time.Minute)},
				{Ordinal: 3, Role: parser.RoleAssistant, Content: "answer", Timestamp: start.Add(3 * time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`)},
			}
			engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
			t.Cleanup(engine.Close)
			require.Zero(t, engine.writeBatchWithOutcome([]pendingWrite{pw}, syncWriteDefault, true).failedSessions)
			date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
			day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
			require.NoError(t, err)
			hour := day.Hours[12]
			require.Len(t, hour.Usage.ByProject, 1, "%+v", hour.Usage.ByProject)
			row := hour.Usage.ByProject[0]
			assert.Equal(t, int64(30), row.OutputTokens)
			assert.Equal(t, export.ProjectResolutionResolved, hour.Joint.Projects[row.ProjectKey].Resolution)
			for _, entry := range hour.Joint.Projects {
				assert.NotEqual(t, export.ProjectResolutionUnknown, entry.Resolution, "no row for an unidentified repository")
			}
		})
	}
}

// Re-reading a session started in a subfolder verifies its saved snapshot.
func TestSubfolderSnapshotVerifiedOnReread(t *testing.T) {
	database := openTestDB(t)
	repo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	cwd := filepath.Join(repo, "src")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(cwd, 0o755))
	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	pw := pendingWrite{
		sess:                parser.ParsedSession{ID: "s", Agent: parser.AgentClaude, Machine: "local", Project: "src", Cwd: cwd, StartedAt: start, EndedAt: start.Add(time.Minute)},
		msgs:                []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleUser, Content: "hi", Timestamp: start}},
		sourceCwdResolution: parser.SourceCwdResolution{State: parser.SourceCwdUnavailable},
	}
	engine := NewEngine(t.Context(), database, EngineConfig{Machine: "local"})
	t.Cleanup(engine.Close)
	require.Zero(t, engine.writeBatchWithOutcome([]pendingWrite{pw}, syncWriteDefault, true).failedSessions)
	snapshots, err := database.ListSessionProjectIdentitySnapshots(t.Context())
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	require.False(t, snapshots[0].PathExact)
	pw.sourceCwdResolution = parser.SourceCwdResolution{}
	require.Zero(t, engine.writeBatchWithOutcome([]pendingWrite{pw}, syncWriteDefault, true).failedSessions)
	snapshots, err = database.ListSessionProjectIdentitySnapshots(t.Context())
	require.NoError(t, err)
	require.Len(t, snapshots, 1)
	assert.True(t, snapshots[0].PathExact)
	assert.Equal(t, repo, snapshots[0].RootPath, "the repository's top folder stays the stored root")
}
