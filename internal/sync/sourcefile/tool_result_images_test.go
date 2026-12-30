package sourcefile

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.kenn.io/agentsview/internal/db/annotationdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

func TestToolResultImagesOffloadFullIngest(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	processor := newTestProcessor(t, database, testConfig{Machine: "local", ToolResultImages: config.ToolResultImages("offload"), AssetsDir: t.TempDir()})
	outcome := processor.Writer.WriteBatchBulkWithOutcome([]sessionwrite.PendingWrite{{
		Sess: parser.ParsedSession{ID: "offload-full", Project: "project", Machine: "local", Agent: parser.AgentCodex, StartedAt: time.Unix(1, 0)},
		Msgs: []parser.ParsedMessage{{Ordinal: 0, Role: parser.RoleAssistant, Content: "answer", ToolCalls: []parser.ParsedToolCall{{ToolUseID: "image", ToolName: "Bash", Category: "Bash", ResultEvents: []parser.ParsedToolResultEvent{{ToolUseID: "image", Source: "tool", Status: "completed", Content: `[{"type":"input_image","image_url":"data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jRZkAAAAASUVORK5CYII="},{"type":"text","text":"AKIA7QHWN2DKR4FYPLJM"}]`}}}}}},
	}}, false)
	require.NotNil(t, outcome)
	messages, err := database.GetAllMessages(t.Context(), "offload-full")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	require.Len(t, messages[0].ToolCalls, 1)
	require.Len(t, messages[0].ToolCalls[0].ResultEvents, 1)
	require.Contains(t, messages[0].ToolCalls[0].ResultEvents[0].Content, `"image_ref":"asset://`)
	page, err := database.ListSecretFindings(t.Context(), annotationdb.SecretFindingFilter{})
	require.NoError(t, err)
	require.Len(t, page.Findings, 1)
	finding := page.Findings[0]
	content := messages[0].ToolCalls[0].ResultEvents[0].Content
	require.LessOrEqual(t, finding.MatchEnd, len(content))
	assert.Equal(t, "AKIA7QHWN2DKR4FYPLJM", content[finding.MatchStart:finding.MatchEnd],
		"secret offsets must address the stored content after image offload")
	objects, err := os.ReadDir(database.AssetsDir())
	require.NoError(t, err)
	require.Len(t, objects, 1)
	body, err := os.ReadFile(filepath.Join(database.AssetsDir(), objects[0].Name()))
	require.NoError(t, err)
	require.Len(t, body, 68)
	assert.Equal(t, []byte{137, 80, 78, 71, 13, 10, 26, 10}, body[:8])
}

func TestToolResultImagesRejectedSessionDoesNotPublishAsset(t *testing.T) {
	t.Parallel()
	database := dbtest.OpenTestDB(t)
	assetsDir := t.TempDir()
	processor := newTestProcessor(t, database, testConfig{
		Machine:            "local",
		ToolResultImages:   config.ToolResultImagesOffload,
		AssetsDir:          assetsDir,
		IncludeCwdPrefixes: []string{"/allowed"},
	})

	_, _, verdict := processor.Writer.PrepareSessionWrite(sessionwrite.PendingWrite{
		Sess: parser.ParsedSession{
			ID: "rejected-offload", Project: "project", Machine: "local",
			Agent: parser.AgentCodex, Cwd: "/rejected", StartedAt: time.Unix(1, 0),
		},
		Msgs: []parser.ParsedMessage{{
			Ordinal: 0, Role: parser.RoleAssistant, Content: "answer",
			ToolCalls: []parser.ParsedToolCall{{
				ToolUseID: "image", ToolName: "Bash", Category: "Bash",
				ResultEvents: []parser.ParsedToolResultEvent{{
					ToolUseID: "image", Source: "tool", Status: "completed",
					Content: `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`,
				}},
			}},
		}},
	}, nil)

	assert.Equal(t, sessionwrite.SessionWriteCwdFiltered, verdict)
	entries, err := os.ReadDir(assetsDir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestToolResultImagesStagedRoute(t *testing.T) {
	t.Parallel()
	for _, omitted := range []bool{false, true} {
		for _, blocked := range []bool{false, true} {
			t.Run(fmt.Sprintf("omitted=%t/blocked=%t", omitted, blocked), func(t *testing.T) {
				t.Parallel()
				database := dbtest.OpenTestDB(t)
				database.SetAssetsDir(t.TempDir())
				if omitted {
					database.SetArchiveContent(config.ArchiveContentTranscripts)
				}
				sink, err := sessionwrite.NewCodexStagingSink(t.Context(), t.TempDir(), map[string]bool{"Bash": blocked})
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, sink.Close()) })
				sink.Database = database
				sink.ToolResultImages = config.ToolResultImagesOffload
				sink.AppendMessage(parser.ParsedMessage{ToolCalls: []parser.ParsedToolCall{{ToolUseID: "call", Category: "Bash"}}})
				const raw = `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
				sink.AppendToolResultEvent(t.Context(), "call", nil, parser.ParsedToolResultEvent{ToolUseID: "call", Source: "function_call_output", Content: raw})
				require.NoError(t, sink.Err())
				entries, err := os.ReadDir(database.AssetsDir())
				require.NoError(t, err)
				assert.Empty(t, entries)
				positions := map[string]db.StagedToolCallPosition{db.StagedToolCallKey("call", 0): {}}
				require.NoError(t, sink.PublishToolResultImages(t.Context(), positions))
				var content string
				var length int
				require.NoError(t, sink.Scratch.QueryRowContext(t.Context(), "SELECT content, content_length FROM stage_events LIMIT 1").Scan(&content, &length))
				entries, err = os.ReadDir(database.AssetsDir())
				require.NoError(t, err)
				if blocked || omitted {
					assert.Empty(t, entries)
				} else {
					require.Len(t, entries, 1)
					body, err := os.ReadFile(filepath.Join(database.AssetsDir(), entries[0].Name()))
					require.NoError(t, err)
					assert.Equal(t, []byte{0, 1, 2}, body)
					assert.Contains(t, content, `"image_ref":"asset://`)
					assert.Equal(t, len(content), length)
				}
				if omitted {
					assert.NotContains(t, content, "data:image/png;base64,AAEC")
					if !blocked {
						assert.Equal(t, len(content), length)
						assert.Contains(t, content, "agentsview_image")
						assert.NotContains(t, content, `"image_ref":"asset://`)
					}
				}
				if blocked {
					assert.Empty(t, content)
					assert.Equal(t, len(raw), length)
				}
			})
		}
	}
}
