package sourcefile

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/parser/providers"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// TestCodexStagedBlockedCategorySignalParity pins the blocked-category
// parity: a blocked Bash call whose status-less output contains a failure
// marker must not be classified as a content failure. The legacy path
// blanks the summary before computing signals, so the staged summary
// resolver must evaluate its verdict against empty content too.
func TestCodexStagedBlockedCategorySignalParity(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122b09"
	blocked := map[string]bool{"Bash": true}
	content := testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(
			uuid, "/workspace/project-a", "codex_cli_rs",
			"2024-01-01T10:00:00Z",
		),
		testjsonl.CodexMsgJSON("user", "run it", "2024-01-01T10:00:01Z"),
		testjsonl.CodexFunctionCallWithCallIDJSON(
			"exec_command", "call_a", nil, "2024-01-01T10:00:02Z",
		),
		testjsonl.CodexFunctionCallOutputJSON(
			"call_a", "command not found", "2024-01-01T10:00:03Z",
		),
	)

	root := t.TempDir()
	day := filepath.Join(root, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(day, 0o755))
	path := filepath.Join(
		day, "rollout-2024-01-01T10-00-00-"+uuid+".jsonl",
	)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	cfg := parser.ProviderConfig{Roots: []string{root}, Machine: "local"}
	provider, ok := providers.New(parser.AgentCodex, cfg)
	require.True(t, ok)
	source, found, err := provider.FindSource(
		t.Context(), parser.FindSourceRequest{
			FullSessionID: "codex:" + uuid,
		},
	)
	require.NoError(t, err)
	require.True(t, found)

	// Legacy collecting parse: the blocked map blanks Bash content, so the
	// status-less "command not found" output is not a content failure.
	legacySink := codex.NewCodexCollectingSink(0)
	legacySess, legacyMsgs, _, _, _, _, err := codex.ParseCodexSessionStreaming(t.Context(), syncfixture.NewCodexTestProvider(t, cfg), cfg.Machine, source, legacySink)
	require.NoError(t, err)
	require.NotNil(t, legacySess)
	legacyDBMsgs := sessionwrite.ToDBMessages(sessionwrite.PendingWrite{
		Sess: *legacySess, Msgs: legacyMsgs,
	}, blocked)
	legacyUpdate, _ := sessionwrite.ComputeSignalsAndSecrets(
		db.Session{ID: legacySess.ID}, legacyDBMsgs,
	)

	// Staging parse with the same blocked map; resolving summaries records
	// the per-call content-failure verdicts the publish transaction folds.
	stagedSink, err := sessionwrite.NewCodexStagingSink(t.Context(), "", blocked)
	require.NoError(t, err)
	defer func() { require.NoError(t, stagedSink.Close()) }()
	stagedSess, stagedMsgs, _, _, _, _, err := codex.ParseCodexSessionStreaming(t.Context(), syncfixture.NewCodexTestProvider(t, cfg), cfg.Machine, source, stagedSink)
	require.NoError(t, err)
	require.NotNil(t, stagedSess)
	stagedDBMsgs := sessionwrite.ToDBMessages(sessionwrite.PendingWrite{
		Sess: *stagedSess, Msgs: stagedMsgs,
	}, blocked)
	for _, m := range stagedDBMsgs {
		for _, tc := range m.ToolCalls {
			if tc.ToolUseID == "" {
				continue
			}
			key := db.StagedToolCallKey(tc.ToolUseID, 0)
			_, _, err := stagedSink.ResolveSummary(t.Context(), stagedSink.Scratch, key)
			require.NoError(t, err)
		}
	}
	verdict, ok := stagedSink.ContentFailures()[db.StagedToolCallKey("call_a", 0)]
	require.True(t, ok)
	assert.False(t, verdict.Failure)
	stagedUpdate, _ := sessionwrite.ComputeSignalsAndSecretsWithContentFailures(
		db.Session{ID: stagedSess.ID}, stagedDBMsgs,
		stagedSink.ContentFailures(),
	)

	assert.Equal(t, legacyUpdate.ToolFailureSignalCount,
		stagedUpdate.ToolFailureSignalCount,
		"blocked-category failure signals must match the legacy path")
	assert.Zero(t, legacyUpdate.ToolFailureSignalCount,
		"a blocked output with a failure marker must never be a content failure")
}

func TestCodexStagedParseCancellation(t *testing.T) {
	t.Parallel()
	const uuid = "019eb791-cf7d-75c1-8439-9ed74c122d03"
	fixture := testjsonl.NewSessionBuilder().AddCodexMeta("2026-07-10T07:00:00Z", uuid, "/workspace/project-a", "codex_cli_rs").AddCodexMessage("2026-07-10T07:00:01Z", "user", "run the command")
	for i := range 3 {
		id := fmt.Sprintf("call_%d", i)
		fixture.AddRaw(testjsonl.CodexFunctionCallWithCallIDJSON("exec_command", id, nil, "2026-07-10T07:00:02Z"))
		fixture.AddRaw(testjsonl.CodexFunctionCallOutputJSON(id, "command finished", "2026-07-10T07:00:03Z"))
	}
	root := syncfixture.WriteCodexTranscriptRoot(t, uuid, fixture.String())
	paths, err := filepath.Glob(filepath.Join(root, "2024", "01", "01", "*.jsonl"))
	require.NoError(t, err)
	require.Len(t, paths, 1)
	info, err := os.Stat(paths[0])
	require.NoError(t, err)
	stage := t.TempDir()
	processor := newTestProcessor(t, dbtest.OpenTestDB(t), testConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}},
		Machine:   "local", Ephemeral: true, StagedCodexParseMinBytes: 1,
		CodexStagingDir: stage, DisableFilesystemProjectDiscovery: true,
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	storedEvents := 0
	processor.codexStagedEventHook = func() {
		storedEvents++
		if storedEvents == 1 {
			cancel()
		}
	}
	result := processor.Process(ctx, parser.DiscoveredFile{Agent: parser.AgentCodex, Path: paths[0], SourceSize: info.Size()})
	defer result.ReleaseStaged()
	defer result.RetentionLease.Release()
	require.Equal(t, 1, storedEvents, "cancel after the parser stores its first result event")
	require.ErrorIs(t, result.Err, context.Canceled)
	entries, err := os.ReadDir(stage)
	require.NoError(t, err)
	assert.Empty(t, entries, "cancellation releases scratch storage")
}
