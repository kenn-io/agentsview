package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db/exportdb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

const (
	forkReviewParent = "11111111-1111-4111-8111-111111111111"
	forkReviewChild  = "22222222-2222-4222-8222-222222222222"
	forkReviewTime   = "2026-09-01T10:00:00Z"
)

func forkReviewEngine(t *testing.T, stage int64, agent parser.AgentType) (*Engine, *archivedb.DB, string, string, string) {
	t.Helper()
	root := t.TempDir()
	cp := filepath.Join(root, "rollout-2026-09-01T11-00-00-"+forkReviewChild+".jsonl")
	pp := filepath.Join(root, "rollout-2026-09-01T10-00-00-"+forkReviewParent+".jsonl")
	meta := testjsonl.JoinJSONL(testjsonl.CodexForkedSessionMetaJSON(forkReviewChild, forkReviewParent, "/work/project", "user", forkReviewTime))
	d := openTestDB(t)
	e := NewEngine(t.Context(), d, EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local", DisableFilesystemProjectDiscovery: true, StagedCodexParseMinBytes: stage})
	t.Cleanup(e.Close)
	return e, d, cp, pp, meta
}

func TestCodexForkTouchRecovery(t *testing.T) {
	for _, stage := range []int64{1, 1 << 30} {
		for _, tc := range []struct {
			name                      string
			policy                    config.ArchiveContent
			patch, shortened, tracked bool
			callID                    string
		}{
			{"full replay", config.ArchiveContentFull, false, false, true, ""},
			{"usage replay", config.ArchiveContentUsage, false, false, true, ""},
			{"usage patch replay", config.ArchiveContentUsage, true, false, true, ""},
			{"usage shortened tracked", config.ArchiveContentUsage, false, true, true, "call"},
			{"usage shortened tracked no ID", config.ArchiveContentUsage, false, true, true, ""},
			{"full to usage shortened tracked", config.ArchiveContentFull, false, true, true, "call"},
		} {
			t.Run(fmt.Sprintf("%d/%s", stage, tc.name), func(t *testing.T) {
				e, d, cp, pp, meta := forkReviewEngine(t, stage, parser.AgentCodex)
				d.SetArchiveContent(tc.policy)
				checkout := filepath.Join(t.TempDir(), "app")
				if tc.tracked {
					require.NoError(t, d.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
					e.writer.DisableProjectDiscovery = false
					require.NoError(t, os.MkdirAll(filepath.Join(checkout, ".git"), 0o755))
					require.NoError(t, os.WriteFile(filepath.Join(checkout, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/app.git\n"), 0o644))
				}
				turn := testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", forkReviewTime)
				user := testjsonl.CodexMsgJSON("user", "work", forkReviewTime)
				call := testjsonl.CodexFunctionCallWithCallIDJSON("read_file", tc.callID, fmt.Sprintf(`{"file_path":%q}`, filepath.Join(checkout, "file")), forkReviewTime)
				if tc.patch {
					patch := fmt.Sprintf("*** Begin Patch\n*** Update File: %s\n@@\n-old\n+new\n*** Update File: %s\n@@\n-old\n+new\n*** End Patch", filepath.Join(t.TempDir(), "outside"), filepath.Join(checkout, "file"))
					call = testjsonl.CodexFunctionCallWithCallIDJSON("apply_patch", "", map[string]any{"patch": patch}, forkReviewTime)
				}
				replay := ""
				child := testjsonl.JoinJSONL(turn, user, call, testjsonl.CodexTokenCountJSON(forkReviewTime, 20, 5, 0))
				if !tc.shortened {
					replay = testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", forkReviewTime), testjsonl.CodexMsgJSON("assistant", "parent answer", forkReviewTime))
					child = testjsonl.JoinJSONL(turn, call, testjsonl.CodexTokenCountJSON(forkReviewTime, 20, 5, 0))
				}
				require.NoError(t, os.WriteFile(cp, []byte(meta+replay+child), 0o600))
				require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
				if tc.name == "full to usage shortened tracked" {
					d.SetArchiveContent(config.ArchiveContentUsage)
				}
				if tc.tracked {
					require.NoError(t, os.Remove(filepath.Join(checkout, ".git", "config")))
					require.NoError(t, os.Remove(filepath.Join(checkout, ".git")))
					require.NoError(t, os.Remove(checkout))
				}
				if tc.shortened {
					require.NoError(t, os.WriteFile(cp, []byte(meta+testjsonl.JoinJSONL(turn, user)), 0o600))
				}
				if tc.name == "full to usage shortened tracked" {
					require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+forkReviewChild))
					require.NoError(t, os.WriteFile(cp, []byte(meta+child), 0o600))
				}
				require.NoError(t, os.WriteFile(pp, []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(forkReviewParent, "/work/project", "user", forkReviewTime))+replay), 0o600))
				require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+forkReviewChild))
				usage, err := d.GetSessionUsage(t.Context(), "codex:"+forkReviewChild, true)
				require.NoError(t, err)
				require.NotNil(t, usage)
				assert.Equal(t, 5, usage.TotalOutputTokens)
				if tc.tracked {
					ordinal := 0
					if tc.shortened {
						ordinal = 1
					}
					assert.Contains(t, syncfixture.StoredRepositoryTouches(t, d, "codex:"+forkReviewChild)[ordinal], "example.com/app")
				}
				if tc.name == "full to usage shortened tracked" {
					date := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
					day, err := d.ExportReportingDay(t.Context(), exportdb.ReportingExportOptions{Date: date, Now: date.Add(24 * time.Hour), SchemaVersion: export.ReportingTouchSchemaVersion, ByMachine: true})
					require.NoError(t, err)
					require.Len(t, day.Hours[10].Usage.ByProject, 1)
					entry := day.Hours[10].Joint.Projects[day.Hours[10].Usage.ByProject[0].ProjectKey]
					require.NotNil(t, entry.Identity)
					assert.Equal(t, "example.com/app", entry.Identity.NormalizedRemote)
				}
			})
		}
	}
	t.Run("rebuild with saved touch", func(t *testing.T) {
		for _, stage := range []int64{1, 1 << 30} {
			t.Run(strconv.FormatInt(stage, 10), func(t *testing.T) {
				e, d, cp, pp, meta := forkReviewEngine(t, stage, parser.AgentCodex)
				d.SetArchiveContent(config.ArchiveContentUsage)
				require.NoError(t, d.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
				e.writer.DisableProjectDiscovery = false
				checkout := filepath.Join(t.TempDir(), "app")
				require.NoError(t, os.MkdirAll(filepath.Join(checkout, ".git"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(checkout, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/app.git\n"), 0o644))
				turn := testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", forkReviewTime)
				user := testjsonl.CodexMsgJSON("user", "work", forkReviewTime)
				call := testjsonl.CodexFunctionCallWithCallIDJSON("read_file", "call", fmt.Sprintf(`{"file_path":%q}`, filepath.Join(checkout, "file")), forkReviewTime)
				require.NoError(t, os.WriteFile(cp, []byte(meta+testjsonl.JoinJSONL(turn, user, call, testjsonl.CodexTokenCountJSON(forkReviewTime, 20, 5, 0))), 0o600))
				require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
				require.NoError(t, os.Remove(cp))
				stats := e.ResyncAll(t.Context(), nil)
				require.True(t, stats.ArchiveRebuilt)
				require.NoError(t, os.Remove(filepath.Join(checkout, ".git", "config")))
				require.NoError(t, os.Remove(filepath.Join(checkout, ".git")))
				require.NoError(t, os.Remove(checkout))
				require.NoError(t, os.WriteFile(cp, []byte(meta+testjsonl.JoinJSONL(turn, user)), 0o600))
				require.NoError(t, os.WriteFile(pp, []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(forkReviewParent, "/work/project", "user", forkReviewTime))), 0o600))
				require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+forkReviewChild))
				usage, err := d.GetSessionUsage(t.Context(), "codex:"+forkReviewChild, true)
				require.NoError(t, err)
				require.NotNil(t, usage)
				assert.Equal(t, 5, usage.TotalOutputTokens)
				assert.Contains(t, syncfixture.StoredRepositoryTouches(t, d, "codex:"+forkReviewChild)[1], "example.com/app")
			})
		}
	})
}

func TestCodexForkReviewBlockedRetainedResults(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		t.Run(strconv.FormatInt(stage, 10), func(t *testing.T) {
			t.Parallel()
			e, d, cp, _, meta := forkReviewEngine(t, stage, parser.AgentCodex)
			call := testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", forkReviewTime), testjsonl.CodexFunctionCallJSON("exec_command", "", forkReviewTime))
			require.NoError(t, os.WriteFile(cp, []byte(meta+call+testjsonl.JoinJSONL(testjsonl.CodexFunctionCallOutputJSON("call_test", "saved output", forkReviewTime))), 0o600))
			require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
			e.writer.BlockedResultCategories = map[string]bool{"Bash": true}
			for _, remaining := range []string{call, ""} {
				require.NoError(t, os.WriteFile(cp, []byte(meta+remaining), 0o600))
				require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+forkReviewChild))
				ms, err := d.GetAllMessages(t.Context(), "codex:"+forkReviewChild)
				require.NoError(t, err)
				require.Len(t, ms, 1)
				require.Len(t, ms[0].ToolCalls, 1)
				tc := ms[0].ToolCalls[0]
				assert.Empty(t, tc.ResultContent)
				assert.Equal(t, len("saved output"), tc.ResultContentLength)
				require.Len(t, tc.ResultEvents, 1)
				assert.Empty(t, tc.ResultEvents[0].Content)
				assert.Equal(t, len("saved output"), tc.ResultEvents[0].ContentLength)
			}
			require.NoError(t, os.WriteFile(cp, []byte(meta+call+testjsonl.JoinJSONL(testjsonl.CodexFunctionCallOutputJSON("call_test", "new", forkReviewTime))), 0o600))
			require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+forkReviewChild))
			ms, err := d.GetAllMessages(t.Context(), "codex:"+forkReviewChild)
			require.NoError(t, err)
			require.Len(t, ms, 1)
			require.Len(t, ms[0].ToolCalls, 1)
			assert.Empty(t, ms[0].ToolCalls[0].ResultContent)
			assert.Equal(t, len("new"), ms[0].ToolCalls[0].ResultContentLength)
			require.Len(t, ms[0].ToolCalls[0].ResultEvents, 2)
			assert.Empty(t, ms[0].ToolCalls[0].ResultEvents[1].Content)
			assert.Equal(t, len("new"), ms[0].ToolCalls[0].ResultEvents[1].ContentLength)
		})
	}
}
