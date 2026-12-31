package sessionwrite_test

import (
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// A named child turn opens the boundary before this child's idless turn.
// Restoring an idless parent turn must not delete that archived child turn.
func TestCodexForkArchivedIdlessAfterChildBoundary(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		for _, tc := range []struct {
			name               string
			parentIdless       bool
			keepIdlessInSource bool
		}{
			{"named_parent_control", false, false},
			{"idless_current_source_control", true, true},
			{"idless_archived_only_child", true, false},
		} {
			t.Run(fmt.Sprintf("stage=%d/%s", stage, tc.name), func(t *testing.T) {
				t.Parallel()
				e, d, cp, pp, meta := syncenv.NewCodexFork(t, stage, parser.AgentCodex)
				prefix := meta + testjsonl.JoinJSONL(
					testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", syncenv.CodexForkTime),
					testjsonl.CodexMsgJSON("user", "replayed parent question", syncenv.CodexForkTime),
					testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime),
					testjsonl.CodexMsgJSON("user", "child boundary question", syncenv.CodexForkTime),
				)
				idless := testjsonl.JoinJSONL(
					testjsonl.CodexTurnContextJSON("gpt-5", syncenv.CodexForkTime),
					testjsonl.CodexMsgJSON("user", "retained idless child question", syncenv.CodexForkTime),
				)
				require.NoError(t, os.WriteFile(cp, []byte(prefix+idless), 0o600))
				require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
				require.Equal(t, []string{"replayed parent question", "child boundary question", "retained idless child question"}, syncfixture.MessageContents(t, d, "codex:"+syncenv.CodexForkChild))
				parentBody := testjsonl.JoinJSONL(
					testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime),
					testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", syncenv.CodexForkTime),
					testjsonl.CodexMsgJSON("user", "replayed parent question", syncenv.CodexForkTime),
				)
				if tc.parentIdless {
					parentBody += testjsonl.JoinJSONL(testjsonl.CodexTurnContextJSON("gpt-5", syncenv.CodexForkTime), testjsonl.CodexMsgJSON("user", "old idless parent question", syncenv.CodexForkTime))
				}
				current := prefix
				if tc.keepIdlessInSource {
					current += idless
				}
				require.NoError(t, os.WriteFile(cp, []byte(current), 0o600))
				require.NoError(t, os.WriteFile(pp, []byte(parentBody), 0o600))
				require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+syncenv.CodexForkChild))
				got := syncfixture.MessageContents(t, d, "codex:"+syncenv.CodexForkChild)
				t.Logf("RECOVERED_TRANSCRIPT: %q", got)
				assert.Equal(t, []string{"child boundary question", "retained idless child question"}, got)
			})
		}
	}
}

// A replayed user record before any turn_context must be removed when the
// parent is recovered, including from the persisted session preview.
func TestCodexForkArchivedPreTurnReplayRecovery(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		for _, parentIdless := range []bool{false, true} {
			t.Run(fmt.Sprintf("stage=%d/parentIdless=%v", stage, parentIdless), func(t *testing.T) {
				t.Parallel()
				e, d, cp, pp, meta := syncenv.NewCodexFork(t, stage, parser.AgentCodex)
				body := meta + testjsonl.JoinJSONL(
					testjsonl.CodexMsgJSON("user", "pre-turn replay question", syncenv.CodexForkTime),
					testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", syncenv.CodexForkTime),
					testjsonl.CodexMsgJSON("user", "named parent replay question", syncenv.CodexForkTime),
					testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime),
					testjsonl.CodexMsgJSON("user", "genuine child question", syncenv.CodexForkTime),
				)
				require.NoError(t, os.WriteFile(cp, []byte(body), 0o600))
				require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
				require.Equal(t, []string{"pre-turn replay question", "named parent replay question", "genuine child question"}, syncfixture.MessageContents(t, d, "codex:"+syncenv.CodexForkChild))
				parentBody := testjsonl.JoinJSONL(
					testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime),
					testjsonl.CodexMsgJSON("user", "pre-turn replay question", syncenv.CodexForkTime),
					testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", syncenv.CodexForkTime),
					testjsonl.CodexMsgJSON("user", "named parent replay question", syncenv.CodexForkTime),
				)
				if parentIdless {
					parentBody += testjsonl.JoinJSONL(testjsonl.CodexTurnContextJSON("gpt-5", syncenv.CodexForkTime), testjsonl.CodexMsgJSON("user", "old idless parent question", syncenv.CodexForkTime))
				}
				require.NoError(t, os.WriteFile(pp, []byte(parentBody), 0o600))
				require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+syncenv.CodexForkChild))
				got := syncfixture.MessageContents(t, d, "codex:"+syncenv.CodexForkChild)
				sess, err := d.GetSession(t.Context(), "codex:"+syncenv.CodexForkChild)
				require.NoError(t, err)
				require.NotNil(t, sess)
				t.Logf("RECOVERED_TRANSCRIPT: %q; PREVIEW: %v", got, *sess.FirstMessage)
				assert.Equal(t, []string{"genuine child question"}, got)
				assert.Equal(t, "genuine child question", *sess.FirstMessage)
			})
		}
	}
}

func TestCodexForkReplayCannotClaimIdlessChild(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		for _, unresolvedRetries := range []int{0, 2} {
			for _, parentIdless := range []bool{false, true} {
				for _, archivedChild := range []bool{true, false} {
					t.Run(fmt.Sprintf("stage=%d/unresolvedRetries=%d/parentIdless=%v/archivedChild=%v", stage, unresolvedRetries, parentIdless, archivedChild), func(t *testing.T) {
						t.Parallel()
						e, d, cp, pp, meta := syncenv.NewCodexFork(t, stage, parser.AgentCodex)
						id := "codex:" + syncenv.CodexForkChild
						replay := testjsonl.JoinJSONL(testjsonl.CodexMsgJSON("assistant", "same answer", syncenv.CodexForkTime))
						child := testjsonl.JoinJSONL(testjsonl.CodexTurnContextJSON("gpt-5", syncenv.CodexForkTime), testjsonl.CodexMsgJSON("assistant", "same answer", syncenv.CodexForkTime))
						if parentIdless {
							replay = testjsonl.JoinJSONL(testjsonl.CodexTurnContextJSON("gpt-5", syncenv.CodexForkTime)) + replay
							child = testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-boundary", syncenv.CodexForkTime)) + child
						}
						full := meta + replay + testjsonl.JoinJSONL(testjsonl.CodexTokenCountJSON(syncenv.CodexForkTime, 100, 40, 0))
						initialContents := []string{"same answer"}
						wantTokens := 0
						if archivedChild {
							full += child + testjsonl.JoinJSONL(testjsonl.CodexTokenCountJSON(syncenv.CodexForkTime, 20, 5, 0))
							initialContents = append(initialContents, "same answer")
							wantTokens = 5
						}
						require.NoError(t, os.WriteFile(cp, []byte(full), 0o600))
						require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
						require.Equal(t, initialContents, syncfixture.MessageContents(t, d, id))
						require.NoError(t, os.WriteFile(cp, []byte(meta+child), 0o600))
						for range unresolvedRetries {
							require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), id))
							assert.Len(t, syncfixture.MessageContents(t, d, id), 2, "unresolved retries preserve both observed occurrences")
							usage, err := d.GetSessionUsage(t.Context(), id, true)
							require.NoError(t, err)
							require.NotNil(t, usage)
							assert.Zero(t, usage.TotalOutputTokens, "usage remains withheld while ownership is unresolved")
						}
						require.NoError(t, os.WriteFile(pp, []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime))+replay), 0o600))
						for range 2 {
							require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), id))
							assert.Equal(t, []string{"same answer"}, syncfixture.MessageContents(t, d, id), "only the genuine child occurrence remains")
							usage, err := d.GetSessionUsage(t.Context(), id, true)
							require.NoError(t, err)
							require.NotNil(t, usage)
							assert.Equal(t, wantTokens, usage.TotalOutputTokens, "parent usage must not transfer to the child")
						}
					})
				}
			}
		}
	}
}

func TestCodexForkExpiredStandaloneResults(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		t.Run(fmt.Sprintf("stage=%d", stage), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			e, d, child, _, meta := syncenv.NewCodexFork(t, stage, parser.AgentCodex)
			const id = "codex:" + syncenv.CodexForkChild
			const ts = syncenv.CodexForkTime
			result := func(agent string) string {
				return testjsonl.CodexMsgJSON("user", `<subagent_notification>{"agent_id":"`+agent+`","status":{"completed":"done"}}</subagent_notification>`, ts)
			}
			body := meta + testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", ts),
				result("first"), testjsonl.CodexMsgJSON("user", "done", ts), result("second"))
			require.NoError(t, os.WriteFile(child, []byte(body), 0o600))
			d.ToolPayloadRetentionDays = 30
			require.Equal(t, 1, e.SyncAll(ctx, nil).Deferred)
			for range 2 {
				require.Equal(t, []string{"", "done", ""}, syncfixture.MessageContents(t, d, id))
				require.NoError(t, e.TrySyncSessionWithSubagentsContext(ctx, id))
			}
			d.ToolPayloadRetentionDays = 0
			require.NoError(t, e.TrySyncSessionWithSubagentsContext(ctx, id))
			require.Equal(t, []string{"done", "done", "done"}, syncfixture.MessageContents(t, d, id))
		})
	}
}

func TestCodexForkRecoveryAfterToolPayloadExpiry(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"shortened", "usage only", "disabled", "lost usage after recovery", "usage only after recovery"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			e, d, child, parent, meta := syncenv.NewCodexFork(t, 1<<30, parser.AgentCodex)
			usageOnly := scenario == "usage only" || scenario == "usage only after recovery"
			if usageOnly {
				d.SetArchiveContent(config.ArchiveContentUsage)
			}
			const id = "codex:" + syncenv.CodexForkChild
			const ts = syncenv.CodexForkTime
			replay := testjsonl.JoinJSONL(
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent", ts),
				testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "replayed", `{"cmd":"echo parent"}`, ts))
			own := testjsonl.JoinJSONL(
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child", ts),
				testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", "own", `{"cmd":"echo child"}`, ts))
			counts := testjsonl.JoinJSONL(testjsonl.CodexTokenCountJSON(ts, 20, 7, 0))
			require.NoError(t, os.WriteFile(child, []byte(meta+replay+own+counts), 0o600))
			require.Equal(t, 1, e.SyncAll(ctx, nil).Deferred)
			state, err := d.GetCodexForkState(ctx, id)
			require.NoError(t, err)
			require.NotNil(t, state)
			require.Len(t, state.Messages, 2)
			require.NotNil(t, state.Messages[1].PendingUsage)
			require.Equal(t, 7, state.Messages[1].PendingUsage.OutputTokens)
			if usageOnly {
				// Usage archives keep anonymous repository access rows.
				_, err = d.Writer().Exec(ctx, `INSERT INTO tool_calls(message_id, session_id, tool_name, category, call_index)
					SELECT id, session_id, '', '', 0 FROM messages WHERE session_id=? AND ordinal=1`, id)
				require.NoError(t, err)
			}
			d.ToolPayloadRetentionDays = 30
			n, err := d.ExpireToolPayloads(ctx, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC))
			require.NoError(t, err)
			if usageOnly {
				assert.Zero(t, n)
			} else {
				require.Equal(t, 1, n)
			}
			switch scenario {
			case "disabled":
				d.ToolPayloadRetentionDays = 0
			case "shortened", "usage only":
				// Neither call remains in the child file when its parent becomes available.
				require.NoError(t, os.WriteFile(child, []byte(meta), 0o600))
			}
			require.NoError(t, os.WriteFile(parent, []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", ts))+replay), 0o600))
			require.NoError(t, e.TrySyncSessionWithSubagentsContext(ctx, id))
			if scenario == "lost usage after recovery" || scenario == "usage only after recovery" {
				require.NoError(t, os.WriteFile(child, []byte(meta+replay+own), 0o600))
				require.NoError(t, e.TrySyncSessionWithSubagentsContext(ctx, id))
			}
			usage, err := d.GetSessionUsage(ctx, id, true)
			require.NoError(t, err)
			require.NotNil(t, usage)
			assert.Equal(t, 7, usage.TotalOutputTokens)
			msgs, err := d.GetAllMessages(ctx, id)
			require.NoError(t, err)
			require.Len(t, msgs, 1)
			if usageOnly {
				return
			}
			require.Len(t, msgs[0].ToolCalls, 1)
			assert.Equal(t, "own", msgs[0].ToolCalls[0].ToolUseID)
			if scenario == "disabled" {
				assert.JSONEq(t, `{"cmd":"echo child"}`, msgs[0].ToolCalls[0].InputJSON)
			} else {
				assert.Empty(t, msgs[0].ToolCalls[0].InputJSON)
			}
		})
	}
}
