package exportcmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

func TestExportConversationsToolSummaries(t *testing.T) {
	database := dbtest.OpenTestDBAt(t, filepath.Join(clitest.DataDir(t), "sessions.db"))
	clitest.InsertExportSessionsTestSession(t, database, db.Session{ID: "chat", Project: "sample", Machine: "local", Agent: "sample-agent"})
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "chat", Ordinal: 0, Role: "assistant", SourceUUID: "reply", Content: "Running the checks.", HasToolUse: true,
		ToolCalls: []db.ToolCall{
			{ToolName: "Bash", Category: "Bash", ToolUseID: "run", ResultEvents: []db.ToolResultEvent{
				{ToolUseID: "run", Source: "tool_execution", Status: "started", Timestamp: "2026-03-01T10:00:00Z", EventIndex: 0},
				{ToolUseID: "run", Source: "tool_execution", Status: "completed", Timestamp: "2026-03-01T10:00:02.500Z", EventIndex: 1},
			}},
			{ToolName: "Skill", Category: "Skill", ToolUseID: "skill", SkillName: "review-change"},
		},
	}}))
	require.NoError(t, database.UpdateSessionSignals(t.Context(), "chat", db.SessionSignalUpdate{ToolObservations: []db.ToolObservation{
		{MessageOrdinal: 0, CallIndex: 0, Outcome: "errored", Repeat: "none"},
	}}))
	require.NoError(t, database.Close())

	type page struct {
		Checkpoint string `json:"checkpoint"`
		Changes    []struct {
			Type        string         `json:"type"`
			SessionID   string         `json:"session_id"`
			ToolSummary jsontext.Value `json:"tool_summary"`
		} `json:"changes"`
	}
	stdout, _, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "conversations", "changes")
	require.NoError(t, err)
	var plain page
	require.NoError(t, json.Unmarshal([]byte(stdout), &plain))
	require.Len(t, plain.Changes, 1)
	assert.Equal(t, "message", plain.Changes[0].Type)

	// The saved checkpoint never covered summaries, so asking now lists them.
	stdout, _, err = clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "conversations", "changes",
		"--tool-summaries", "--checkpoint", plain.Checkpoint)
	require.NoError(t, err)
	var summaries page
	require.NoError(t, json.Unmarshal([]byte(stdout), &summaries))
	require.Len(t, summaries.Changes, 1)
	assert.Equal(t, "tool_summary", summaries.Changes[0].Type)
	assert.Equal(t, "chat", summaries.Changes[0].SessionID)
	assert.JSONEq(t, `{
		"duration_ms": 2500,
		"categories": [
			{"category": "Bash", "calls": 1, "observed": 1, "errored": 1, "timed": 1, "duration_ms": 2500},
			{"category": "Skill", "calls": 1, "observed": 0, "errored": 0, "timed": 0, "duration_ms": 0}
		],
		"skills": [{"name": "review-change", "calls": 1}]
	}`, string(summaries.Changes[0].ToolSummary))
}

func TestExportConversationRepositoriesRequireSummaries(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{
		{"export", "conversations", "changes", "--repositories"},
		{"export", "conversations", "session", "chat", "--repositories"},
	} {
		_, _, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), args...)
		require.ErrorContains(t, err, "--repositories requires --tool-summaries")
	}
}

func TestExportConversationsMachinesAndDisplayNames(t *testing.T) {
	database := dbtest.OpenTestDBAt(t, filepath.Join(clitest.DataDir(t), "sessions.db"))
	clitest.InsertExportSessionsTestSession(t, database, db.Session{ID: "chat", Project: "sample", Machine: "local", Agent: "sample-agent"})
	require.NoError(t, database.RenameSession(t.Context(), "chat", new("Plan the release")))
	clitest.InsertExportSessionsTestSession(t, database, db.Session{ID: "host-b~chat", Project: "sample", Machine: "host-b", Agent: "sample-agent"})
	for _, id := range []string{"chat", "host-b~chat"} {
		require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{SessionID: id, Role: "user", SourceUUID: "prompt", Content: "hello", DialogueText: new("hello")}}))
	}
	require.NoError(t, database.Close())

	stdout, _, err := clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "conversations", "changes",
		"--text-mode", "visible", "--machines", "--display-names")
	require.NoError(t, err)
	var page struct {
		LocalMachineID string `json:"local_machine_id"`
		Changes        []struct {
			SessionID string `json:"session_id"`
			Session   struct {
				MachineID   string `json:"machine_id"`
				DisplayName string `json:"display_name"`
			} `json:"session"`
		} `json:"changes"`
	}
	require.NoError(t, json.Unmarshal([]byte(stdout), &page))
	// The command records this installation's identity; the local session
	// carries it, and the copy from another machine keeps that machine's.
	require.NotEmpty(t, page.LocalMachineID)
	got := map[string][2]string{}
	for _, change := range page.Changes {
		got[change.SessionID] = [2]string{change.Session.MachineID, change.Session.DisplayName}
	}
	assert.Equal(t, map[string][2]string{
		"chat":        {page.LocalMachineID, "Plan the release"},
		"host-b~chat": {"host-b", ""},
	}, got)

	_, _, err = clitest.ExecuteExportSessionsCommand(newRootCommand(), "export", "conversations", "changes", "--machines")
	require.ErrorContains(t, err, "visible text mode")
}
