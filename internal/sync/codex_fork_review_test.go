package sync_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db/exportdb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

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
				e, d, cp, pp, meta := syncenv.NewCodexFork(t, stage, parser.AgentCodex)
				d.SetArchiveContent(tc.policy)
				checkout := filepath.Join(t.TempDir(), "app")
				if tc.tracked {
					require.NoError(t, d.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
					sync.EngineWriter(e).DisableProjectDiscovery = false
					require.NoError(t, os.MkdirAll(filepath.Join(checkout, ".git"), 0o755))
					require.NoError(t, os.WriteFile(filepath.Join(checkout, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/app.git\n"), 0o644))
				}
				turn := testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime)
				user := testjsonl.CodexMsgJSON("user", "work", syncenv.CodexForkTime)
				call := testjsonl.CodexFunctionCallWithCallIDJSON("read_file", tc.callID, fmt.Sprintf(`{"file_path":%q}`, filepath.Join(checkout, "file")), syncenv.CodexForkTime)
				if tc.patch {
					patch := fmt.Sprintf("*** Begin Patch\n*** Update File: %s\n@@\n-old\n+new\n*** Update File: %s\n@@\n-old\n+new\n*** End Patch", filepath.Join(t.TempDir(), "outside"), filepath.Join(checkout, "file"))
					call = testjsonl.CodexFunctionCallWithCallIDJSON("apply_patch", "", map[string]any{"patch": patch}, syncenv.CodexForkTime)
				}
				replay := ""
				child := testjsonl.JoinJSONL(turn, user, call, testjsonl.CodexTokenCountJSON(syncenv.CodexForkTime, 20, 5, 0))
				if !tc.shortened {
					replay = testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "parent-turn", syncenv.CodexForkTime), testjsonl.CodexMsgJSON("assistant", "parent answer", syncenv.CodexForkTime))
					child = testjsonl.JoinJSONL(turn, call, testjsonl.CodexTokenCountJSON(syncenv.CodexForkTime, 20, 5, 0))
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
					require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+syncenv.CodexForkChild))
					require.NoError(t, os.WriteFile(cp, []byte(meta+child), 0o600))
				}
				require.NoError(t, os.WriteFile(pp, []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime))+replay), 0o600))
				require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+syncenv.CodexForkChild))
				usage, err := d.GetSessionUsage(t.Context(), "codex:"+syncenv.CodexForkChild, true)
				require.NoError(t, err)
				require.NotNil(t, usage)
				assert.Equal(t, 5, usage.TotalOutputTokens)
				if tc.tracked {
					ordinal := 0
					if tc.shortened {
						ordinal = 1
					}
					assert.Contains(t, syncfixture.StoredRepositoryTouches(t, d, "codex:"+syncenv.CodexForkChild)[ordinal], "example.com/app")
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
				e, d, cp, pp, meta := syncenv.NewCodexFork(t, stage, parser.AgentCodex)
				d.SetArchiveContent(config.ArchiveContentUsage)
				require.NoError(t, d.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
				sync.EngineWriter(e).DisableProjectDiscovery = false
				checkout := filepath.Join(t.TempDir(), "app")
				require.NoError(t, os.MkdirAll(filepath.Join(checkout, ".git"), 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(checkout, ".git", "config"), []byte("[remote \"origin\"]\nurl = https://example.com/app.git\n"), 0o644))
				turn := testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime)
				user := testjsonl.CodexMsgJSON("user", "work", syncenv.CodexForkTime)
				call := testjsonl.CodexFunctionCallWithCallIDJSON("read_file", "call", fmt.Sprintf(`{"file_path":%q}`, filepath.Join(checkout, "file")), syncenv.CodexForkTime)
				require.NoError(t, os.WriteFile(cp, []byte(meta+testjsonl.JoinJSONL(turn, user, call, testjsonl.CodexTokenCountJSON(syncenv.CodexForkTime, 20, 5, 0))), 0o600))
				require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
				require.NoError(t, os.Remove(cp))
				stats := e.ResyncAll(t.Context(), nil)
				require.True(t, stats.ArchiveRebuilt)
				require.NoError(t, os.Remove(filepath.Join(checkout, ".git", "config")))
				require.NoError(t, os.Remove(filepath.Join(checkout, ".git")))
				require.NoError(t, os.Remove(checkout))
				require.NoError(t, os.WriteFile(cp, []byte(meta+testjsonl.JoinJSONL(turn, user)), 0o600))
				require.NoError(t, os.WriteFile(pp, []byte(testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(syncenv.CodexForkParent, "/work/project", "user", syncenv.CodexForkTime))), 0o600))
				require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+syncenv.CodexForkChild))
				usage, err := d.GetSessionUsage(t.Context(), "codex:"+syncenv.CodexForkChild, true)
				require.NoError(t, err)
				require.NotNil(t, usage)
				assert.Equal(t, 5, usage.TotalOutputTokens)
				assert.Contains(t, syncfixture.StoredRepositoryTouches(t, d, "codex:"+syncenv.CodexForkChild)[1], "example.com/app")
			})
		}
	})
}

func TestCodexForkReviewBlockedRetainedResults(t *testing.T) {
	t.Parallel()
	for _, stage := range []int64{1, 1 << 30} {
		t.Run(strconv.FormatInt(stage, 10), func(t *testing.T) {
			t.Parallel()
			e, d, cp, _, meta := syncenv.NewCodexFork(t, stage, parser.AgentCodex)
			call := testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime), testjsonl.CodexFunctionCallJSON("exec_command", "", syncenv.CodexForkTime))
			require.NoError(t, os.WriteFile(cp, []byte(meta+call+testjsonl.JoinJSONL(testjsonl.CodexFunctionCallOutputJSON("call_test", "saved output", syncenv.CodexForkTime))), 0o600))
			require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
			sync.EngineWriter(e).BlockedResultCategories = map[string]bool{"Bash": true}
			for _, remaining := range []string{call, ""} {
				require.NoError(t, os.WriteFile(cp, []byte(meta+remaining), 0o600))
				require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+syncenv.CodexForkChild))
				ms, err := d.GetAllMessages(t.Context(), "codex:"+syncenv.CodexForkChild)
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
			require.NoError(t, os.WriteFile(cp, []byte(meta+call+testjsonl.JoinJSONL(testjsonl.CodexFunctionCallOutputJSON("call_test", "new", syncenv.CodexForkTime))), 0o600))
			require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), "codex:"+syncenv.CodexForkChild))
			ms, err := d.GetAllMessages(t.Context(), "codex:"+syncenv.CodexForkChild)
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
