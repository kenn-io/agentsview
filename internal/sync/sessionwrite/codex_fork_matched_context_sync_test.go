package sessionwrite_test

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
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
				e, d, cp, pp, meta := forkReviewEngine(t, stage, parser.AgentCodex)
				id := "codex:" + forkReviewChild
				replay := testjsonl.JoinJSONL(
					testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", forkReviewTime),
					testjsonl.CodexMsgJSON("assistant", "parent replay", forkReviewTime),
				)
				child := testjsonl.JoinJSONL(
					testjsonl.CodexTurnContextJSON("gpt-5", forkReviewTime),
					testjsonl.CodexMsgJSON("assistant", "retained idless child", forkReviewTime),
				)
				first := meta + replay
				if tc.firstBoundary != "" {
					first += testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", tc.firstBoundary, forkReviewTime))
				}
				first += child + testjsonl.JoinJSONL(testjsonl.CodexTokenCountJSON(forkReviewTime, 20, 5, 0))
				require.NoError(t, os.WriteFile(cp, []byte(first), 0o600))
				require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
				require.Equal(t, []string{"parent replay", "retained idless child"}, syncfixture.MessageContents(t, d, id))
				second := meta + replay
				if tc.secondBoundary != "" {
					second += testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", tc.secondBoundary, forkReviewTime))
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
				parent := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(forkReviewParent, "/work/project", "user", forkReviewTime)) + replay
				if tc.parentBoundary != "" {
					parent += testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", tc.parentBoundary, forkReviewTime))
				}
				if tc.parentIdless {
					parent += testjsonl.JoinJSONL(
						testjsonl.CodexTurnContextJSON("gpt-5", forkReviewTime),
						testjsonl.CodexMsgJSON("assistant", "different old idless parent answer", forkReviewTime),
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
				e, d, cp, pp, meta := forkReviewEngine(t, stage, parser.AgentCodex)
				id := "codex:" + forkReviewChild
				replay := testjsonl.JoinJSONL(
					testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", forkReviewTime),
					testjsonl.CodexMsgJSON("assistant", "parent replay", forkReviewTime),
				)
				boundary := testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "message-free-child", forkReviewTime))
				child := testjsonl.JoinJSONL(
					testjsonl.CodexTurnContextJSON("gpt-5", forkReviewTime),
					testjsonl.CodexMsgJSON("assistant", "retained idless child", forkReviewTime),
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
				parent := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(forkReviewParent, "/work/project", "user", forkReviewTime)) + replay
				require.NoError(t, os.WriteFile(pp, []byte(parent), 0o600))
				for range 2 {
					require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), id))
					require.Equal(t, []string{"retained idless child"}, syncfixture.MessageContents(t, d, id))
				}
				// An idless parent page arrives after the intervening refreshes.
				page := filepath.Join(filepath.Dir(pp), "rollout-2026-09-01T10-01-00-"+forkReviewParent+"_44444444-4444-4444-8444-444444444444.jsonl")
				require.NoError(t, os.WriteFile(page, []byte(testjsonl.JoinJSONL(
					testjsonl.CodexSessionMetaJSON(forkReviewParent, "/work/project", "user", forkReviewTime),
					testjsonl.CodexTurnContextJSON("gpt-5", forkReviewTime),
					testjsonl.CodexMsgJSON("assistant", "different old idless parent answer", forkReviewTime),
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
			e, d, cp, _, meta := forkReviewEngine(t, stage, parser.AgentCodex)
			id := "codex:" + forkReviewChild
			body := testjsonl.JoinJSONL(
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "turn-1", forkReviewTime),
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "turn-2", forkReviewTime),
				testjsonl.CodexTurnContextJSON("gpt-5", forkReviewTime),
				testjsonl.CodexMsgJSON("assistant", "first answer", forkReviewTime),
			)
			require.NoError(t, os.WriteFile(cp, []byte(meta+body), 0o600))
			require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)

			const other = "33333333-3333-4333-8333-333333333333"
			changed := testjsonl.JoinJSONL(
				testjsonl.CodexForkedSessionMetaJSON(forkReviewChild, other, "/work/project", "user", forkReviewTime),
				testjsonl.CodexTurnContextJSON("gpt-5", forkReviewTime),
				testjsonl.CodexMsgJSON("assistant", "second answer", forkReviewTime),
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
			e, d, cp, pp, _ := forkReviewEngine(t, stage, parser.AgentCodex)
			id := "codex:" + forkReviewChild
			body := testjsonl.JoinJSONL(
				testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", forkReviewTime),
				testjsonl.CodexMsgJSON("assistant", "child answer", forkReviewTime),
				testjsonl.CodexTokenCountJSON(forkReviewTime, 20, 5, 0),
			)
			write := func(path, content string) {
				t.Helper()
				require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			}
			const missing = "33333333-3333-4333-8333-333333333333"
			write(cp, testjsonl.JoinJSONL(testjsonl.CodexForkedSessionMetaJSON(forkReviewChild, missing, "/work/project", "user", forkReviewTime))+body)
			require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)

			write(pp, testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(forkReviewParent, "/work/project", "user", forkReviewTime)))
			write(cp, testjsonl.JoinJSONL(testjsonl.CodexForkedSessionMetaJSON(forkReviewChild, forkReviewParent, "/work/project", "user", forkReviewTime))+body)
			require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), id))

			assert.Equal(t, []string{"child answer"}, syncfixture.MessageContents(t, d, id))
			usage, err := d.GetSessionUsage(t.Context(), id, true)
			require.NoError(t, err)
			require.NotNil(t, usage)
			assert.Equal(t, 5, usage.TotalOutputTokens)
		})
	}
}
