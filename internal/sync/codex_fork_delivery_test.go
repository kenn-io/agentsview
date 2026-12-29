package sync_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncenv"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestCodexForkStagedPreservesOptionalResultMetadata(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		events bool
		images config.ToolResultImages
	}{
		{"summary/keep", false, config.ToolResultImagesKeep},
		{"summary/offload", false, config.ToolResultImagesOffload},
		{"events/keep", true, config.ToolResultImagesKeep},
		{"events/offload", true, config.ToolResultImagesOffload},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, d, cp, _, meta := syncenv.NewCodexFork(t, 1, parser.AgentCodex)
			sync.EngineWriter(e).ToolResultImages = tc.images
			require.NoError(t, os.WriteFile(cp, []byte(meta+testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime), testjsonl.CodexFunctionCallJSON("exec_command", "", syncenv.CodexForkTime))), 0o600))
			require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
			id := "codex:" + syncenv.CodexForkChild
			messages, err := d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, messages, 1)
			require.Len(t, messages[0].ToolCalls, 1)
			const text = "AKIA7QHWN2DKR4FYPLJM saved output"
			call := &messages[0].ToolCalls[0]
			call.ResultContent, call.ResultContentLength = text, len(text)
			if tc.events {
				call.ResultEvents = []db.ToolResultEvent{{ToolUseID: call.ToolUseID, Source: "function_call_output", Content: text, ContentLength: len(text)}}
			}
			// The normalized archive accepts summary-only results and optional
			// raw metadata. A fork retry must preserve both supported shapes.
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, messages))
			require.NoError(t, os.WriteFile(cp, []byte(meta), 0o600))
			require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), id))
			stored, err := d.GetAllMessages(t.Context(), id)
			require.NoError(t, err)
			require.Len(t, stored, 1)
			require.Len(t, stored[0].ToolCalls, 1)
			assert.Equal(t, text, stored[0].ToolCalls[0].ResultContent)
			if tc.events {
				require.Len(t, stored[0].ToolCalls[0].ResultEvents, 1)
				assert.Nil(t, stored[0].ToolCalls[0].ResultEvents[0].RawContentDigest)
				assert.Nil(t, stored[0].ToolCalls[0].ResultEvents[0].SummaryParticipates)
			}
			s, err := d.GetSessionFull(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, s)
			assert.Equal(t, 1, s.SecretLeakCount)
		})
	}
}

func TestCodexForkStagedRetryKeepsPayloadsInScratch(t *testing.T) {
	t.Parallel()
	for _, threshold := range []int64{1, 64 << 10} {
		t.Run(strconv.FormatInt(threshold, 10), func(t *testing.T) {
			t.Parallel()
			e, d, cp, _, meta := syncenv.NewCodexFork(t, threshold, parser.AgentCodex)
			var body strings.Builder
			body.WriteString(meta)
			body.WriteString(testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime)))
			for i := range 4 {
				id := "call-" + strconv.Itoa(i)
				body.WriteString(testjsonl.JoinJSONL(testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", id, map[string]any{"cmd": "echo fixture"}, syncenv.CodexForkTime), testjsonl.CodexFunctionCallOutputJSON(id, strings.Repeat("x", 32<<10), syncenv.CodexForkTime)))
			}
			require.NoError(t, os.WriteFile(cp, []byte(body.String()), 0o600))
			require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
			// The retry source now falls below the threshold, but its retained
			// archive still contains the four large result bodies.
			require.NoError(t, os.WriteFile(cp, []byte(meta), 0o600))
			e.Close()
			e = sync.NewEngine(t.Context(), d, sync.EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {filepath.Dir(cp)}}, Machine: "local", DisableFilesystemProjectDiscovery: true, StagedCodexParseMinBytes: threshold})
			t.Cleanup(e.Close)
			info, err := os.Stat(cp)
			require.NoError(t, err)
			result := sync.EngineProcessor(e).Process(t.Context(), parser.DiscoveredFile{Agent: parser.AgentCodex, Path: cp, SourceSize: info.Size(), ForceParse: true})
			defer result.ReleaseStaged()
			defer result.RetentionLease.Release()
			require.NoError(t, result.Err)
			require.Len(t, result.Results, 1)
			assert.NotNil(t, result.Staged, "retained fork history requires scratch staging even after source shortening")
			before := d.MessagesLoads.Load()
			prepared, verdict, err := sync.EngineWriter(e).PrepareSessionNormalizedContext(t.Context(), sessionwrite.PendingWrite{Sess: result.Results[0].Session, Msgs: result.Results[0].Messages, Staged: result.Staged}, nil, false)
			require.NoError(t, err)
			require.Equal(t, sessionwrite.OK, verdict)
			assert.Equal(t, before, d.MessagesLoads.Load(), "staging must not hydrate all archived results")
			bytes := 0
			for _, m := range prepared.Messages {
				for _, call := range m.ToolCalls {
					bytes += len(call.ResultContent)
					for _, event := range call.ResultEvents {
						bytes += len(event.Content)
					}
				}
			}
			assert.Less(t, bytes, 128, "reconciled staged rows must retain metadata rather than the 128 KiB payload")
			for _, rebuild := range []bool{false, true} {
				before := d.MessagesLoads.Load()
				if rebuild {
					stats := e.ResyncAll(t.Context(), nil)
					require.True(t, stats.ArchiveRebuilt)
					require.Zero(t, stats.Failed)
				} else {
					require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
				}
				assert.Equal(t, before, d.MessagesLoads.Load(), "retries and rebuilds must not hydrate all archived results")
				stored, err := d.GetAllMessages(t.Context(), "codex:"+syncenv.CodexForkChild)
				require.NoError(t, err)
				require.Len(t, stored, 4)
				for _, m := range stored {
					require.Len(t, m.ToolCalls, 1)
					assert.Equal(t, strings.Repeat("x", 32<<10), m.ToolCalls[0].ResultContent)
				}
			}
		})
	}
}

func TestCodexForkStagedRetainedResultsKeepImagesUnderDrop(t *testing.T) {
	t.Parallel()
	e, d, cp, _, meta := syncenv.NewCodexFork(t, 1, parser.AgentCodex)
	sync.EngineWriter(e).ToolResultImages = config.ToolResultImagesKeep
	prefix := meta + testjsonl.JoinJSONL(testjsonl.CodexTurnContextWithIDJSON("gpt-5", "child-turn", syncenv.CodexForkTime), testjsonl.CodexFunctionCallJSON("exec_command", "", syncenv.CodexForkTime))
	const image = `[{"type":"input_image","image_url":"data:image/png;base64,AAEC"}]`
	require.NoError(t, os.WriteFile(cp, []byte(prefix+testjsonl.JoinJSONL(testjsonl.CodexFunctionCallOutputJSON("call_test", image, syncenv.CodexForkTime))), 0o600))
	require.Equal(t, 1, e.SyncAll(t.Context(), nil).Deferred)
	id := "codex:" + syncenv.CodexForkChild
	before, err := d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, before, 1)
	require.Contains(t, before[0].ToolCalls[0].ResultContent, "data:image/png")
	sync.EngineWriter(e).ToolResultImages = config.ToolResultImagesDrop
	require.NoError(t, os.WriteFile(cp, []byte(prefix), 0o600))
	require.NoError(t, e.TrySyncSessionWithSubagentsContext(t.Context(), id))
	stored, err := d.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	require.Len(t, stored, 1)
	require.Len(t, stored[0].ToolCalls, 1)
	assert.Contains(t, stored[0].ToolCalls[0].ResultContent, "data:image/png")
	require.Len(t, stored[0].ToolCalls[0].ResultEvents, 1)
	assert.Contains(t, stored[0].ToolCalls[0].ResultEvents[0].Content, "data:image/png")
}
