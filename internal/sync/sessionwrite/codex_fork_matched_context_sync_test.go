package sessionwrite_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCodexForkMatchedMessageKeepsSourceBoundary(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		for _, tc := range []struct {
			name                          string
			firstBoundary, secondBoundary string
			secondChild, parentIdless     bool
			parentBoundary                string
			ambiguousReplacement          bool
		}{
			{"shortened_matching_child", "message-free-child", "", true, true, "", false},
			{"child_absent_control", "message-free-child", "", false, true, "", false},
			{"boundary_present_control", "message-free-child", "message-free-child", true, true, "", false},
			{"named_parent_control", "message-free-child", "", true, false, "", false},
			{"returning_boundary_control", "", "message-free-child", true, true, "", true},
			{"changed_boundary_control", "earlier-turn", "new-child-turn", true, true, "earlier-turn", true},
		} {
			t.Run(fmt.Sprintf("stage=%d/%s", stage, tc.name), func(t *testing.T) {
				t.Parallel()
				e, d, cp, pp, meta := syncenv.NewCodexFork(t, stage, parser.AgentCodex)
				id := "codex:" + syncenv.CodexForkChild
				replay := testjsonl.JoinJSONL(
					testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", syncenv.CodexForkTime),
					testjsonl.CodexMsgJSON("assistant", "parent replay", syncenv.CodexForkTime),
				)
				child := testjsonl.JoinJSONL(
					testjsonl.CodexTurnContextJSON("gpt-5", syncenv.CodexForkTime),
					testjsonl.CodexMsgJSON("assistant", "retained idless child", syncenv.CodexForkTime),
				)
				first := meta + replay
				if tc.firstBoundary != "" {
					first += testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", tc.firstBoundary, syncenv.CodexForkTime))
				}
				first += child + testjsonl.JoinJSONL(testjsonl.CodexTokenCountJSON(syncenv.CodexForkTime, 20, 5, 0))
				require.NoError(t, os.WriteFile(cp, []byte(first), 0o600))
				require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
				require.Equal(t, []string{"parent replay", "retained idless child"}, syncfixture.MessageContents(t, d, id))
				second := meta + replay
				if tc.secondBoundary != "" {
					second += testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", tc.secondBoundary, syncenv.CodexForkTime))
				}
				if tc.secondChild {
					second += child
				}
				require.NoError(t, os.WriteFile(cp, []byte(second), 0o600))
				require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), id))
				wantUnresolved := []string{"parent replay", "retained idless child"}
				wantTokens := 5
				if tc.ambiguousReplacement {
					// A different named boundary cannot establish that the new
					// occurrence owns the saved usage. Keep both until recovery.
					wantUnresolved = append(wantUnresolved, "retained idless child")
					wantTokens = 0
				}
				require.Equal(t, wantUnresolved, syncfixture.MessageContents(t, d, id))
				parent := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime)) + replay
				if tc.parentBoundary != "" {
					parent += testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", tc.parentBoundary, syncenv.CodexForkTime))
				}
				if tc.parentIdless {
					parent += testjsonl.JoinJSONL(
						testjsonl.CodexTurnContextJSON("gpt-5", syncenv.CodexForkTime),
						testjsonl.CodexMsgJSON("assistant", "different old idless parent answer", syncenv.CodexForkTime),
					)
				}
				require.NoError(t, os.WriteFile(pp, []byte(parent), 0o600))
				for _, rebuild := range []bool{false, true} {
					if rebuild {
						stats := e.ResyncAll(t.Context(), nil)
						require.True(t, stats.ArchiveRebuilt)
						require.Zero(t, stats.Failed)
					} else {
						require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), id))
					}
					got := syncfixture.MessageContents(t, d, id)
					usage, err := d.GetSessionUsage(t.Context(), id, true)
					require.NoError(t, err)
					require.NotNil(t, usage)
					assert.Equal(t, []string{"retained idless child"}, got)
					assert.Equal(t, wantTokens, usage.TotalOutputTokens)
				}
			})
		}
	}
}

// This synthetic partial import loses a message-free child boundary but keeps
// its matching child message. Recovered parent pages arrive in separate steps.
func TestCodexForkMatchedContextSurvivesResolvedRefreshes(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		for _, keepBoundary := range []bool{false, true} {
			t.Run(fmt.Sprintf("stage=%d/keep_boundary=%v", stage, keepBoundary), func(t *testing.T) {
				t.Parallel()
				e, d, cp, pp, meta := syncenv.NewCodexFork(t, stage, parser.AgentCodex)
				id := "codex:" + syncenv.CodexForkChild
				replay := testjsonl.JoinJSONL(
					testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", syncenv.CodexForkTime),
					testjsonl.CodexMsgJSON("assistant", "parent replay", syncenv.CodexForkTime),
				)
				boundary := testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "message-free-child", syncenv.CodexForkTime))
				child := testjsonl.JoinJSONL(
					testjsonl.CodexTurnContextJSON("gpt-5", syncenv.CodexForkTime),
					testjsonl.CodexMsgJSON("assistant", "retained idless child", syncenv.CodexForkTime),
				)
				require.NoError(t, os.WriteFile(cp, []byte(meta+replay+boundary+child), 0o600))
				require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
				shortened := meta + replay
				if keepBoundary {
					shortened += boundary
				}
				shortened += child
				require.NoError(t, os.WriteFile(cp, []byte(shortened), 0o600))
				// The first parent snapshot has no idless turn yet.
				parent := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime)) + replay
				require.NoError(t, os.WriteFile(pp, []byte(parent), 0o600))
				for range 2 {
					require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), id))
					require.Equal(t, []string{"retained idless child"}, syncfixture.MessageContents(t, d, id))
				}
				// An idless parent page arrives after the intervening refreshes.
				page := filepath.Join(filepath.Dir(pp), "rollout-2026-09-01T10-01-00-"+syncenv.CodexForkParent+"_44444444-4444-4444-8444-444444444444.jsonl")
				require.NoError(t, os.WriteFile(page, []byte(testjsonl.JoinJSONL(
					testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime),
					testjsonl.CodexTurnContextJSON("gpt-5", syncenv.CodexForkTime),
					testjsonl.CodexMsgJSON("assistant", "different old idless parent answer", syncenv.CodexForkTime),
				)), 0o600))
				for range 2 {
					require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), id))
					assert.Equal(t, []string{"retained idless child"}, syncfixture.MessageContents(t, d, id))
				}
			})
		}
	}
}

// A child can name another parent after its file was rewritten. The archived
// messages then carry turn numbers of the former parent.
func TestCodexForkChangedParentKeepsMessages(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		t.Run(fmt.Sprintf("stage=%d", stage), func(t *testing.T) {
			t.Parallel()
			e, d, cp, _, meta := syncenv.NewCodexFork(t, stage, parser.AgentCodex)
			id := "codex:" + syncenv.CodexForkChild
			body := testjsonl.JoinJSONL(
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "turn-1", syncenv.CodexForkTime),
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "turn-2", syncenv.CodexForkTime),
				testjsonl.CodexTurnContextJSON("gpt-5", syncenv.CodexForkTime),
				testjsonl.CodexMsgJSON("assistant", "first answer", syncenv.CodexForkTime),
			)
			require.NoError(t, os.WriteFile(cp, []byte(meta+body), 0o600))
			require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)

			const other = "33333333-3333-4333-8333-333333333333"
			changed := testjsonl.JoinJSONL(
				testjsonl.CodexForkedSessionMetaJSON(syncenv.CodexForkChild, other, "/work/project", "user", syncenv.CodexForkTime),
				testjsonl.CodexTurnContextJSON("gpt-5", syncenv.CodexForkTime),
				testjsonl.CodexMsgJSON("assistant", "second answer", syncenv.CodexForkTime),
			)
			require.NoError(t, os.WriteFile(cp, []byte(changed), 0o600))
			require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
			assert.ElementsMatch(t, []string{"first answer", "second answer"}, syncfixture.MessageContents(t, d, id))
		})
	}
}

func TestCodexForkChangedParentCountsUsageOnce(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		t.Run(fmt.Sprintf("stage=%d", stage), func(t *testing.T) {
			t.Parallel()
			e, d, cp, pp, _ := syncenv.NewCodexFork(t, stage, parser.AgentCodex)
			id := "codex:" + syncenv.CodexForkChild
			body := testjsonl.JoinJSONL(
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime),
				testjsonl.CodexMsgJSON("assistant", "child answer", syncenv.CodexForkTime),
				testjsonl.CodexTokenCountJSON(syncenv.CodexForkTime, 20, 5, 0),
			)
			write := func(path, content string) {
				t.Helper()
				require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			}
			const missing = "33333333-3333-4333-8333-333333333333"
			write(cp, testjsonl.JoinJSONL(testjsonl.CodexForkedSessionMetaJSON(syncenv.CodexForkChild, missing, "/work/project", "user", syncenv.CodexForkTime))+body)
			require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)

			write(pp, testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime)))
			write(cp, testjsonl.JoinJSONL(testjsonl.CodexForkedSessionMetaJSON(syncenv.CodexForkChild, syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime))+body)
			require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), id))

			assert.Equal(t, []string{"child answer"}, syncfixture.MessageContents(t, d, id))
			usage, err := d.GetSessionUsage(t.Context(), id, true)
			require.NoError(t, err)
			require.NotNil(t, usage)
			assert.Equal(t, 5, usage.TotalOutputTokens)
		})
	}
}
