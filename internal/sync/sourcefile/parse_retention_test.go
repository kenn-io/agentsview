package sourcefile

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestClaudeContinuationRetentionIncludesCompanion(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	paths := make([]string, 2)
	var total int64
	sizes := make([]int64, 2)
	for i, parent := range []string{"first-parent", "second-parent"} {
		path := filepath.Join(root, "project", parent, "subagents", "agent-reviewer.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		content := testjsonl.NewSessionBuilder().
			AddClaudeUser(fmt.Sprintf("2026-08-05T03:%02d:00Z", 40+i*2), "review").
			AddClaudeAssistant(fmt.Sprintf("2026-08-05T03:%02d:00Z", 41+i*2), strings.Repeat("reply ", 1+i*10000)).String()
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		paths[i], sizes[i] = path, int64(len(content))
		total += sizes[i]
	}
	processor := newTestProcessor(t, dbtest.OpenTestDB(t), testConfig{
		Machine:   "local",
		AgentDirs: map[parser.AgentType][]string{parser.AgentClaude: {root}},
	})
	for i, path := range paths {
		result, used := processor.ProcessProviderFile(t.Context(), parser.DiscoveredFile{
			Path: path, Agent: parser.AgentClaude, SourceSize: sizes[i], ForceParse: true,
		})
		require.True(t, used)
		require.NoError(t, result.Err)
		t.Cleanup(result.RetentionLease.Release)
		require.Len(t, result.Results, 1)
		assert.Len(t, result.Results[0].Messages, 4)
		assert.Equal(t, sizes[i], result.Results[0].Session.File.Size,
			"stored source size still describes the selected transcript")
		assert.Equal(t, total, result.SourceBytes,
			"pending writes must carry all parsed source bytes")
		require.NotNil(t, result.RetentionLease)
		assert.Equal(t, int64(65536)+4*total, result.RetentionLease.RetainedBytes,
			"admission must charge both transcripts before parsing")
	}
}

func TestParseRetentionFallsBackToContainerSizeWithoutPass(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "mimocode.db")
	handle, err := os.Create(dbPath)
	require.NoError(t, err)
	require.NoError(t, handle.Truncate(67108864)) //nolint:kennlint // benchtest: sparse file at the large-source threshold
	require.NoError(t, handle.Close())

	processor := newTestProcessor(t, dbtest.OpenTestDB(t), testConfig{Machine: "local"})
	require.Nil(t, processor.ContainerPass)

	assert.Equal(t, int64(67108864), processor.ParseRetentionSourceBytes(
		parser.DiscoveredFile{
			Path:  parser.VirtualSourcePath(dbPath, "ses-001"),
			Agent: parser.AgentMiMoCode,
		}),
		"a pass tracking no membership must keep the whole-container size")
}

func TestWriteBatchBulkBoundsRestoredPersistedToolResults(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	processor := newTestProcessor(t, database, testConfig{Machine: "local"})

	prevPending := sessionwrite.BulkPendingRetentionBytes
	sessionwrite.BulkPendingRetentionBytes = 2 << 20 // writeBatchBytesLimit = 1 MiB
	t.Cleanup(func() { sessionwrite.BulkPendingRetentionBytes = prevPending })
	budget := sessionwrite.NewBulkParseRetentionBudget(4 << 20)
	processor.Writer.ActiveRetention.Store(budget)

	const sessionCount = 4
	restoredText := strings.Repeat("archived tool output line\n", 22000) // ~572 KiB per session
	ts := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)

	batch := make([]sessionwrite.PendingWrite, 0, sessionCount)
	for i := range sessionCount {
		sid := fmt.Sprintf("restored-%d", i)
		path := filepath.Join(t.TempDir(), sid+".jsonl")
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{
			ID: sid, Project: "proj", Machine: "local", Agent: string(parser.AgentClaude),
			FilePath: new(path), MessageCount: 2,
		}))
		require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
			{
				SessionID: sid, Ordinal: 0, Role: "assistant", Content: "[Bash]", HasToolUse: true,
				Timestamp: ts.Format(time.RFC3339Nano),
				ToolCalls: []db.ToolCall{{
					ToolUseID:           "toolu_1",
					ToolName:            "Bash",
					Category:            "Bash",
					ResultContent:       restoredText,
					ResultContentLength: len(restoredText),
					ResultEvents: []db.ToolResultEvent{{
						ToolUseID:           "toolu_1",
						Source:              "tool_result",
						Content:             restoredText,
						ContentLength:       len(restoredText),
						EventIndex:          0,
						Timestamp:           ts.Add(time.Second).Format(time.RFC3339Nano),
						SummaryParticipates: new(true),
					}},
				}},
			},
			{
				SessionID: sid, Ordinal: 1, Role: "user", Content: "",
				Timestamp: ts.Add(time.Second).Format(time.RFC3339Nano),
			},
		}))
		batch = append(batch, sessionwrite.PendingWrite{
			Sess: parser.ParsedSession{
				ID: sid, Project: "proj", Machine: "local", Agent: parser.AgentClaude,
				File: parser.FileInfo{Path: path, Size: 512, Mtime: ts.UnixNano()},
			},
			Msgs: []parser.ParsedMessage{
				{
					Ordinal: 0, Role: parser.RoleAssistant, Content: "[Bash]", HasToolUse: true, Timestamp: ts,
					ToolCalls: []parser.ParsedToolCall{{ToolUseID: "toolu_1", ToolName: "Bash", Category: "Bash"}},
				},
				{
					Ordinal: 1, Role: parser.RoleUser, Timestamp: ts.Add(time.Second),
					ToolResults: []parser.ParsedToolResult{{
						ToolUseID:                 "toolu_1",
						Source:                    "tool_result",
						ContentRaw:                `"<persisted-output>placeholder</persisted-output>"`,
						ContentLength:             len("<persisted-output>placeholder</persisted-output>"),
						PersistedOutputUnresolved: true,
					}},
				},
			},
			ForceReplace: true,
		})
	}

	outcome := processor.Writer.WriteBatchBulkWithOutcomeContext(t.Context(), batch, true)
	require.NoError(t, outcome.Err)
	assert.Equal(t, sessionCount, outcome.WrittenSessions)
	assert.Zero(t, outcome.FailedSessions)
	assert.GreaterOrEqual(t, processor.Writer.PhaseStats.Batches.Load(), int64(2),
		"restored persisted tool results must flush in bounded chunks instead of one huge batch")

	for i := range sessionCount {
		msgs, err := database.GetAllMessages(t.Context(), fmt.Sprintf("restored-%d", i))
		require.NoError(t, err)
		require.Len(t, msgs, 1)
		require.Len(t, msgs[0].ToolCalls, 1)
		assert.Equal(t, restoredText, msgs[0].ToolCalls[0].ResultContent)
	}
}
