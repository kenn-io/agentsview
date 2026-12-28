package sessionwrite_test

import (
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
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
				e, d, cp, pp, meta := forkReviewEngine(t, stage, parser.AgentCodex)
				prefix := meta + testjsonl.JoinJSONL(
					testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", forkReviewTime),
					testjsonl.CodexMsgJSON("user", "replayed parent question", forkReviewTime),
					testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", forkReviewTime),
					testjsonl.CodexMsgJSON("user", "child boundary question", forkReviewTime),
				)
				idless := testjsonl.JoinJSONL(
					testjsonl.CodexTurnContextJSON("gpt-5", forkReviewTime),
					testjsonl.CodexMsgJSON("user", "retained idless child question", forkReviewTime),
				)
				require.NoError(t, os.WriteFile(cp, []byte(prefix+idless), 0o600))
				require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
				require.Equal(t, []string{"replayed parent question", "child boundary question", "retained idless child question"}, syncfixture.MessageContents(t, d, "codex:"+forkReviewChild))
				parentBody := testjsonl.JoinJSONL(
					testjsonl.CodexSessionMetaJSON(forkReviewParent, "/work/project", "user", forkReviewTime),
					testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", forkReviewTime),
					testjsonl.CodexMsgJSON("user", "replayed parent question", forkReviewTime),
				)
				if tc.parentIdless {
					parentBody += testjsonl.JoinJSONL(testjsonl.CodexTurnContextJSON("gpt-5", forkReviewTime), testjsonl.CodexMsgJSON("user", "old idless parent question", forkReviewTime))
				}
				current := prefix
				if tc.keepIdlessInSource {
					current += idless
				}
				require.NoError(t, os.WriteFile(cp, []byte(current), 0o600))
				require.NoError(t, os.WriteFile(pp, []byte(parentBody), 0o600))
				require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+forkReviewChild))
				got := syncfixture.MessageContents(t, d, "codex:"+forkReviewChild)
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
				e, d, cp, pp, meta := forkReviewEngine(t, stage, parser.AgentCodex)
				body := meta + testjsonl.JoinJSONL(
					testjsonl.CodexMsgJSON("user", "pre-turn replay question", forkReviewTime),
					testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", forkReviewTime),
					testjsonl.CodexMsgJSON("user", "named parent replay question", forkReviewTime),
					testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", forkReviewTime),
					testjsonl.CodexMsgJSON("user", "genuine child question", forkReviewTime),
				)
				require.NoError(t, os.WriteFile(cp, []byte(body), 0o600))
				require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
				require.Equal(t, []string{"pre-turn replay question", "named parent replay question", "genuine child question"}, syncfixture.MessageContents(t, d, "codex:"+forkReviewChild))
				parentBody := testjsonl.JoinJSONL(
					testjsonl.CodexSessionMetaJSON(forkReviewParent, "/work/project", "user", forkReviewTime),
					testjsonl.CodexMsgJSON("user", "pre-turn replay question", forkReviewTime),
					testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", forkReviewTime),
					testjsonl.CodexMsgJSON("user", "named parent replay question", forkReviewTime),
				)
				if parentIdless {
					parentBody += testjsonl.JoinJSONL(testjsonl.CodexTurnContextJSON("gpt-5", forkReviewTime), testjsonl.CodexMsgJSON("user", "old idless parent question", forkReviewTime))
				}
				require.NoError(t, os.WriteFile(pp, []byte(parentBody), 0o600))
				require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+forkReviewChild))
				got := syncfixture.MessageContents(t, d, "codex:"+forkReviewChild)
				sess, err := d.GetSession(t.Context(), "codex:"+forkReviewChild)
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
						e, d, cp, pp, meta := forkReviewEngine(t, stage, parser.AgentCodex)
						id := "codex:" + forkReviewChild
						replay := testjsonl.JoinJSONL(testjsonl.CodexMsgJSON("assistant", "same answer", forkReviewTime))
						child := testjsonl.JoinJSONL(testjsonl.CodexTurnContextJSON("gpt-5", forkReviewTime), testjsonl.CodexMsgJSON("assistant", "same answer", forkReviewTime))
						if parentIdless {
							replay = testjsonl.JoinJSONL(testjsonl.CodexTurnContextJSON("gpt-5", forkReviewTime)) + replay
							child = testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-boundary", forkReviewTime)) + child
						}
						full := meta + replay + testjsonl.JoinJSONL(testjsonl.CodexTokenCountJSON(forkReviewTime, 100, 40, 0))
						initialContents := []string{"same answer"}
						wantTokens := 0
						if archivedChild {
							full += child + testjsonl.JoinJSONL(testjsonl.CodexTokenCountJSON(forkReviewTime, 20, 5, 0))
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
						require.NoError(t, os.WriteFile(pp, []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(forkReviewParent, "/work/project", "user", forkReviewTime))+replay), 0o600))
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
