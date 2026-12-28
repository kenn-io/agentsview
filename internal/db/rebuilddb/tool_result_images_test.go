package rebuilddb

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func testTimedImageMessage(sessionID string) db.Message {
	message := coretest.TestImageMessage(sessionID)
	message.ToolCalls[0].ResultEvents = append(
		[]db.ToolResultEvent{{ToolUseID: "call-1", Source: "tool_execution", Status: "started"}},
		message.ToolCalls[0].ResultEvents...,
	)
	return message
}

func TestStripToolImagesMixedSummary(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "mixed", "project")
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{{SessionID: "mixed", Role: "assistant", ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "exec_command", Category: "Bash"}}}}))
	raw := `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
	_, err := d.WriteSessionIncremental(t.Context(), "mixed", nil, db.IncrementalSessionUpdate{MsgCount: 1, NextOrdinal: 1, ToolCallResultUpdates: []db.ToolCallResultUpdate{{ToolUseID: "call", Events: []db.ToolResultEvent{
		{AgentID: "agent-a", Content: raw, Source: "function_call_output"},
		{AgentID: "agent-b", Content: "plain result", Source: "function_call_output"},
		{Content: raw, Source: "function_call_output"},
	}}}})
	require.NoError(t, err)
	report, err := d.StripToolImages(t.Context(), StripImagesFilter{})
	require.NoError(t, err)
	var after string
	require.NoError(t, d.Reader().QueryRow(t.Context(), "SELECT result_content FROM tool_calls WHERE session_id = ?", "mixed").Scan(&after))
	assert.NotContains(t, after, "input_image")
	assert.Equal(t, int64(4), report.Payloads)
}

func TestToolResultImagesResyncRoute(t *testing.T) {
	for _, failed := range []bool{false, true} {
		t.Run(strconv.FormatBool(failed), func(t *testing.T) {
			d := testDB(t)
			dir := t.TempDir()
			if failed {
				dir = filepath.Join(dir, "file")
				require.NoError(t, os.WriteFile(dir, []byte("occupied"), 0o600))
			}
			d.SetAssetsDir(dir)
			for _, id := range []string{"copied", "untouched"} {
				coretest.InsertSession(t, d.DB, id, "project")
				require.NoError(t, d.InsertMessages(t.Context(), []db.Message{coretest.TestImageMessage(id)}))
			}
			d.SetToolResultImages(config.ToolResultImagesOffload)
			require.NoError(t, d.ProjectToolImagesForSessions(t.Context(), []string{"copied"}))
			for _, id := range []string{"copied", "untouched"} {
				messages, err := d.GetAllMessages(t.Context(), id)
				require.NoError(t, err)
				if id == "copied" && !failed {
					coretest.AssertOffloadedImage(t, messages[0].ToolCalls[0].ResultContent, dir)
				} else {
					assert.Equal(t, coretest.TestInlineImageContent(), messages[0].ToolCalls[0].ResultContent)
				}
			}
		})
	}
}

func TestToolResultImagesOffloadOmittedArchives(t *testing.T) {
	for _, policy := range []config.ArchiveContent{config.ArchiveContentTranscripts, config.ArchiveContentUsage} {
		t.Run(string(policy), func(t *testing.T) {
			d := testDB(t)
			d.SetToolResultImages(config.ToolResultImagesOffload)
			d.SetAssetsDir(t.TempDir())
			d.SetArchiveContent(policy)
			coretest.InsertSession(t, d.DB, "omitted", "project")
			message := coretest.TestImageMessage("omitted")
			message.ToolCalls[0].ResultEvents = nil
			require.NoError(t, d.InsertMessages(t.Context(), []db.Message{message}))
			_, err := d.WriteSessionIncremental(t.Context(), "omitted", nil, db.IncrementalSessionUpdate{SubagentLinks: []db.ToolCallSubagentLink{{ToolUseID: "call-1", HasResult: true, ResultContent: coretest.TestInlineImageContent()}}, ToolCallResultUpdates: []db.ToolCallResultUpdate{{ToolUseID: "call-1", Events: []db.ToolResultEvent{{Content: coretest.TestInlineImageContent()}}}}})
			require.NoError(t, err)
			require.NoError(t, d.ProjectToolImagesForSessions(t.Context(), []string{"omitted"}))
			entries, err := os.ReadDir(d.AssetsDir())
			require.NoError(t, err)
			assert.Empty(t, entries)
		})
	}
}
