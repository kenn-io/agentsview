package sync_test

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestIncrementalSync_CodexLateUsageParity(t *testing.T) {
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c1229fb"
	const ts = "2024-01-01T10:01:00Z"
	reasoning := `{"timestamp":"2024-01-01T10:01:00Z","type":"response_item","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":"thinking"}]}}`
	notification := `<subagent_notification>{"agent_id":"child-orphan","status":{"completed":"Finished successfully"}}</subagent_notification>`
	count := func(input, output int) string { return testjsonl.CodexTokenCountJSON(ts, input, output, 1000) }
	reply := func(text string) string { return testjsonl.CodexMsgJSON("assistant", text, ts) }
	cases := []struct {
		name                             string
		agent                            parser.AgentType
		policy                           config.ArchiveContent
		prefix, tail                     []string
		incremental                      bool
		fork, secondSync, orphanFollowup bool
	}{
		{"reasoning newest full", parser.AgentCodex, config.ArchiveContentFull, []string{reply("first"), reasoning}, []string{count(200, 20)}, true, false, false, false},
		{"reasoning newest transcripts", parser.AgentCodex, config.ArchiveContentTranscripts, []string{reply("first"), reasoning}, []string{count(200, 20)}, true, false, false, false},
		{"reasoning newest usage", parser.AgentCodex, config.ArchiveContentUsage, []string{reply("first"), reasoning}, []string{count(200, 20)}, false, false, false, false},
		{"reply in tail", parser.AgentCodex, config.ArchiveContentFull, []string{reply("first"), reasoning}, []string{reply("second"), count(100, 10), count(200, 20)}, true, false, false, false},
		{"no eligible reply", parser.AgentCodex, config.ArchiveContentFull, nil, []string{count(200, 20)}, true, false, false, false},
		{"orphan before count", parser.AgentCodex, config.ArchiveContentFull, []string{reply("first"), testjsonl.CodexMsgJSON("user", notification, ts)}, []string{testjsonl.CodexTurnContextJSON("gpt-5.4", ts), count(200, 20)}, true, false, false, false},
		{"usage model switch", parser.AgentCodex, config.ArchiveContentUsage, []string{reply("first"), reasoning}, []string{testjsonl.CodexTurnContextJSON("gpt-5.4", ts), reply("second"), count(100, 10), count(200, 20)}, false, false, false, false},
		{"reasoning and two counts", parser.AgentCodex, config.ArchiveContentFull, []string{reply("first"), reasoning}, []string{count(100, 10), count(200, 20)}, true, false, false, false},
		{"no reply and two counts", parser.AgentCodex, config.ArchiveContentFull, nil, []string{count(100, 10), count(200, 20)}, true, false, false, false},
		{"orphan notification", parser.AgentCodex, config.ArchiveContentFull, []string{reply("first"), testjsonl.CodexMsgJSON("user", notification, ts), reasoning}, []string{count(200, 20)}, true, false, false, true},
		{"counts across syncs", parser.AgentCodex, config.ArchiveContentFull, []string{reply("first"), reply("second")}, []string{count(100, 10)}, true, false, true, false},
		{"fork", parser.AgentCodex, config.ArchiveContentFull, []string{reply("first"), reasoning}, []string{count(200, 20)}, false, true, false, false},
		{"two counts", parser.AgentCodex, config.ArchiveContentFull, []string{reply("first"), reply("second")}, []string{count(100, 10), count(200, 20)}, false, false, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "2024", "01", "01", "rollout-2024-01-01T10-00-00-"+uuid+".jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			rows := []string{testjsonl.CodexSessionMetaJSON(uuid, "/workspace/project-a", "codex_cli_rs", ts), testjsonl.CodexTurnContextJSON("gpt-5.5", ts), testjsonl.CodexMsgJSON("user", "question", ts)}
			if tc.fork {
				rows[0] = testjsonl.CodexForkedSessionMetaJSON(uuid, "019eb791-cf7d-75c1-8439-9ed74c1229fa", "/workspace/project-a", "codex_cli_rs", ts)
			}
			prefix := testjsonl.JoinJSONL(append(rows, tc.prefix...)...)
			tail := testjsonl.JoinJSONL(tc.tail...)
			require.NoError(t, os.WriteFile(path, []byte(prefix), 0o600))
			incrementalDB := dbtest.OpenTestDB(t)
			incremental := sync.NewEngine(t.Context(), incrementalDB, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}, Machine: "local", ArchiveContent: tc.policy})
			t.Cleanup(incremental.Close)
			require.Equal(t, 1, incremental.SyncAll(t.Context(), nil).Synced)
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
			require.NoError(t, err)
			_, err = f.WriteString(tail)
			require.NoError(t, err)
			require.NoError(t, f.Close())
			var logs bytes.Buffer
			previous := log.Writer()
			log.SetOutput(&logs)
			incremental.SyncPathsContext(t.Context(), []string{path})
			log.SetOutput(previous)
			if tc.incremental {
				assert.Contains(t, logs.String(), "sync: changed paths:")
				assert.NotContains(t, logs.String(), "late token count")
			}
			id := string(tc.agent) + ":" + uuid
			got, err := incrementalDB.GetSessionFull(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, tc.incremental, got.LastWriteIncremental)
			if tc.secondSync {
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
				require.NoError(t, err)
				_, err = f.WriteString(testjsonl.JoinJSONL(count(200, 20)))
				require.NoError(t, err)
				require.NoError(t, f.Close())
				incremental.SyncPathsContext(t.Context(), []string{path})
				got, err = incrementalDB.GetSessionFull(t.Context(), id)
				require.NoError(t, err)
				require.NotNil(t, got)
				assert.True(t, got.LastWriteIncremental)
			}
			fullDB := dbtest.OpenTestDB(t)
			full := sync.NewEngine(t.Context(), fullDB, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{tc.agent: {root}}, Machine: "local", ArchiveContent: tc.policy})
			t.Cleanup(full.Close)
			require.Equal(t, 1, full.SyncAll(t.Context(), nil).Synced)
			want, err := fullDB.GetSessionFull(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, want)
			assert.Equal(t, want.TotalOutputTokens, got.TotalOutputTokens)
			assert.Equal(t, want.PeakContextTokens, got.PeakContextTokens)
			gotMessages := fetchMessages(t, incrementalDB, id)
			wantMessages := fetchMessages(t, fullDB, id)
			require.Len(t, gotMessages, len(wantMessages))
			for i := range gotMessages {
				assert.Equal(t, wantMessages[i].Role, gotMessages[i].Role)
				assert.Equal(t, wantMessages[i].SourceSubtype, gotMessages[i].SourceSubtype)
				// Orphan tool results are flushed at different times in full and incremental reads.
				if wantMessages[i].Role != "user" || wantMessages[i].SourceSubtype != "tool_result" {
					assert.Equal(t, wantMessages[i].Model, gotMessages[i].Model)
				}
				assert.Equal(t, wantMessages[i].TokenUsage, gotMessages[i].TokenUsage)
				assert.Equal(t, wantMessages[i].OutputTokens, gotMessages[i].OutputTokens)
				assert.Equal(t, wantMessages[i].ContextTokens, gotMessages[i].ContextTokens)
				assert.Equal(t, wantMessages[i].ReasoningEffort, gotMessages[i].ReasoningEffort)
				assert.Equal(t, wantMessages[i].ProviderID, gotMessages[i].ProviderID)
				assert.Equal(t, wantMessages[i].IsSystem, gotMessages[i].IsSystem)
			}
			if tc.orphanFollowup {
				wait := testjsonl.CodexFunctionCallWithCallIDJSON("wait_agent", "wait", map[string]any{"targets": []string{"child-orphan"}}, ts)
				f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
				require.NoError(t, err)
				_, err = f.WriteString(testjsonl.JoinJSONL(wait))
				require.NoError(t, err)
				require.NoError(t, f.Close())
				incremental.SyncPathsContext(t.Context(), []string{path})
				full.SyncPathsContext(t.Context(), []string{path})
				gotMessages = fetchMessages(t, incrementalDB, id)
				wantMessages = fetchMessages(t, fullDB, id)
				require.Len(t, gotMessages, len(wantMessages))
				for i := range gotMessages {
					assert.Equal(t, wantMessages[i].Role, gotMessages[i].Role)
					assert.Equal(t, wantMessages[i].TokenUsage, gotMessages[i].TokenUsage)
					require.Len(t, gotMessages[i].ToolCalls, len(wantMessages[i].ToolCalls))
					for j := range gotMessages[i].ToolCalls {
						gotCall, wantCall := gotMessages[i].ToolCalls[j], wantMessages[i].ToolCalls[j]
						gotCall.MessageID, wantCall.MessageID = 0, 0
						assert.Equal(t, wantCall, gotCall)
					}
				}
			}
		})
	}
}
