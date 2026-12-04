package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestVisualStudioCopilotHandoffAcrossTraceFiles(t *testing.T) {
	for _, mode := range []string{"session", "path"} {
		t.Run(mode, func(t *testing.T) {
			visualStudioCopilotHandoffAcrossTraceFiles(t, mode)
		})
	}
}

func visualStudioCopilotHandoffAcrossTraceFiles(t *testing.T, mode string) {
	t.Helper()
	root := t.TempDir()
	first := filepath.Join(root, "20260611T145205_aaaa1111_VSGitHubCopilot_traces.jsonl")
	second := filepath.Join(root, "20260612T145205_bbbb2222_VSGitHubCopilot_traces.jsonl")
	const conversation = "4a8f63f6-7626-4416-a874-fc7bd2c3f005"
	const sessionID = "visualstudio-copilot:" + conversation
	span := func(id, message, timestamp string) string {
		return fmt.Sprintf(`{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"trace","spanId":%q,"name":"chat gpt-5.5","startTimeUnixNano":%q,"endTimeUnixNano":%q,"attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":%q}},{"key":"gen_ai.operation.name","value":{"stringValue":"chat"}},{"key":"gen_ai.input.messages","value":{"stringValue":%q}}]}]}]}]}`+"\n", id, timestamp, timestamp, conversation, fmt.Sprintf(`[{"role":"user","parts":[{"type":"text","content":%q}]}]`, message))
	}
	require.NoError(t, os.WriteFile(first, []byte(span("first", "first", "1781293600000000000")), 0o644))
	require.NoError(t, os.WriteFile(second, []byte(span("second", "second", "1781293620000000000")), 0o644))
	old := time.Unix(1700000000, 0)
	require.NoError(t, os.Chtimes(first, old, old))
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentVSCopilot: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	require.Equal(t, parser.VisualStudioCopilotVirtualPath(second, conversation), database.GetSessionFilePath(t.Context(), sessionID))
	newest := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(first, newest, newest))
	ctx, closeCache, err := parser.WithReconciliationCache(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeCache()) })
	ctx = withHandoffPass(ctx)
	factory, ok := parser.ProviderFactoryByType(parser.AgentVSCopilot)
	require.True(t, ok)
	provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
	engine.syncMu.Lock()
	defer engine.syncMu.Unlock()
	var files []parser.DiscoveredFile
	err = provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, func(source parser.SourceRef) error {
		require.Equal(t, parser.VisualStudioCopilotVirtualPath(first, conversation), source.DisplayPath)
		updated := span("second", "newest", "1781293620000000000") + span("third", "new message", "1781293640000000000")
		require.NoError(t, os.WriteFile(second, []byte(updated), 0o644))
		done := make(chan error, 1)
		go func() {
			if mode == "path" {
				done <- engine.SyncPathsContext(t.Context(), []string{second})
				return
			}
			done <- engine.SyncSingleSessionContext(t.Context(), sessionID)
		}()
		require.Eventually(t, func() bool { return engine.syncMu.liveWaiting() }, 10*time.Second, time.Millisecond)
		require.True(t, engine.handoffLive(ctx))
		require.NoError(t, requireReceiveWithin(t, done, 10*time.Second))
		files = append(files, parser.DiscoveredFile{Agent: parser.AgentVSCopilot, Path: source.DisplayPath, ProviderSource: &source, ProviderProcess: true, ForceFullParse: true})
		return nil
	})
	require.NoError(t, err)
	require.Len(t, files, 1)
	results := engine.startWorkers(ctx, files)
	engine.collectAndBatchWithOptions(ctx, results, len(files), 1, nil, syncWriteDefault, collectAndBatchOptions{})
	messages, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	require.Len(t, messages, 3)
	assert.Equal(t, "newest", messages[1].Content)
	assert.Equal(t, "new message", messages[2].Content)
}
