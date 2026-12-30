package sessionwrite

import (
	"encoding/json/jsontext"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/exportdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
)

// A local repository with no remote keeps an edit and a question in one row,
// from a subfolder.
func TestLocalRepositoryUsageStaysTogether(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	repo, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	cwd := filepath.Join(repo, "src")
	require.NoError(t, os.MkdirAll(filepath.Join(repo, ".git"), 0o755))
	require.NoError(t, os.MkdirAll(cwd, 0o755))
	pw := PendingWrite{Sess: parser.ParsedSession{ID: "s", Agent: parser.AgentClaude, Machine: "local", Project: "src", Cwd: cwd}}
	start := time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)
	pw.Sess.StartedAt, pw.Sess.EndedAt = start, start.Add(4*time.Minute)
	pw.Msgs = []parser.ParsedMessage{
		{Ordinal: 0, Role: parser.RoleUser, Content: "edit", Timestamp: start},
		{Ordinal: 1, Role: parser.RoleAssistant, Content: "done", Timestamp: start.Add(time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":10}`), ToolCalls: []parser.ParsedToolCall{{ToolUseID: "a", ToolName: "Edit", Category: "Edit", InputJSON: fmt.Sprintf(`{"file_path":%q}`, filepath.Join(cwd, "main.go"))}}},
		{Ordinal: 2, Role: parser.RoleUser, Content: "question", Timestamp: start.Add(2 * time.Minute)},
		{Ordinal: 3, Role: parser.RoleAssistant, Content: "answer", Timestamp: start.Add(3 * time.Minute), Model: "model-a", TokenUsage: jsontext.Value(`{"output_tokens":20}`)},
	}
	writer := newTestWriter(t, database, &Writer{Machine: "local"})
	require.Zero(t, writer.WriteBatchWithOutcome([]PendingWrite{pw}, ModeDefault, true).FailedSessions)
	date := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
	day, err := database.ExportReportingDay(t.Context(), exportdb.ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
	require.NoError(t, err)
	hour := day.Hours[12]
	require.Len(t, hour.Usage.ByProject, 1, "%+v", hour.Usage.ByProject)
	row := hour.Usage.ByProject[0]
	assert.Equal(t, int64(30), row.OutputTokens)
	assert.Equal(t, export.ProjectResolutionResolved, hour.Joint.Projects[row.ProjectKey].Resolution)
	for _, entry := range hour.Joint.Projects {
		assert.NotEqual(t, export.ProjectResolutionUnknown, entry.Resolution, "no row for an unidentified repository")
	}
}
