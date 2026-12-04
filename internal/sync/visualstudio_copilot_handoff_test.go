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

func TestHandoffTouchedSourceDefersStaleDiscovery(t *testing.T) {
	for _, mode := range []string{"aider", "visual-studio-session", "visual-studio-path"} {
		t.Run(mode, func(t *testing.T) {
			testHandoffTouchedSourceDefersStaleDiscovery(t, mode)
		})
	}
}

func testHandoffTouchedSourceDefersStaleDiscovery(t *testing.T, mode string) {
	t.Helper()
	root := t.TempDir()
	var agent parser.AgentType
	var sessionID, retryPath string
	var update func()
	var wantMessages []string
	var expectedSource string
	if mode == "aider" {
		agent = parser.AgentAider
		path := filepath.Join(root, parser.AiderHistoryFileName())
		initial := "# aider chat started at 2026-06-09 14:01:00\n#### prompt\nanswer\n"
		require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))
		id, ok := parser.AiderRawIDAt(path, 0)
		require.True(t, ok)
		sessionID = "aider:" + id
		retryPath = path
		update = func() {
			require.NoError(t, os.WriteFile(path, []byte(initial+"#### middle prompt\nmiddle answer\n#### new prompt\nnew answer\n"), 0o644))
		}
		wantMessages = []string{"new prompt", "new answer"}
	} else {
		agent = parser.AgentVSCopilot
		first := filepath.Join(root, "20260611T145205_aaaa1111_VSGitHubCopilot_traces.jsonl")
		second := filepath.Join(root, "20260612T145205_bbbb2222_VSGitHubCopilot_traces.jsonl")
		const conversation = "4a8f63f6-7626-4416-a874-fc7bd2c3f005"
		sessionID = "visualstudio-copilot:" + conversation
		span := func(id, message, timestamp string) string {
			return fmt.Sprintf(`{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"trace","spanId":%q,"name":"chat gpt-5.5","startTimeUnixNano":%q,"endTimeUnixNano":%q,"attributes":[{"key":"gen_ai.conversation.id","value":{"stringValue":%q}},{"key":"gen_ai.operation.name","value":{"stringValue":"chat"}},{"key":"gen_ai.input.messages","value":{"stringValue":%q}}]}]}]}]}`+"\n", id, timestamp, timestamp, conversation, fmt.Sprintf(`[{"role":"user","parts":[{"type":"text","content":%q}]}]`, message))
		}
		require.NoError(t, os.WriteFile(first, []byte(span("first", "first", "1781293600000000000")), 0o644))
		require.NoError(t, os.WriteFile(second, []byte(span("second", "second", "1781293620000000000")), 0o644))
		old := time.Unix(1700000000, 0)
		require.NoError(t, os.Chtimes(first, old, old))
		retryPath = second
		expectedSource = parser.VisualStudioCopilotVirtualPath(first, conversation)
		update = func() {
			updated := span("second", "newest", "1781293620000000000") + span("third", "new message", "1781293640000000000")
			require.NoError(t, os.WriteFile(second, []byte(updated), 0o644))
		}
		wantMessages = []string{"newest", "new message"}
	}
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{AgentDirs: map[parser.AgentType][]string{agent: {root}}, Machine: "local"})
	t.Cleanup(engine.Close)
	require.Equal(t, 1, engine.SyncAll(t.Context(), nil).Synced)
	if mode == "aider" {
		initial := "# aider chat started at 2026-06-09 14:01:00\n#### prompt\nanswer\n#### middle prompt\nmiddle answer\n"
		require.NoError(t, os.WriteFile(retryPath, []byte(initial), 0o644))
	} else {
		require.Equal(t, parser.VisualStudioCopilotVirtualPath(retryPath, "4a8f63f6-7626-4416-a874-fc7bd2c3f005"), database.GetSessionFilePath(t.Context(), sessionID))
		first, _, ok := parser.SplitVisualStudioCopilotVirtualPath(expectedSource)
		require.True(t, ok)
		newest := time.Now().Add(time.Minute)
		require.NoError(t, os.Chtimes(first, newest, newest))
	}
	ctx, closeCache, err := parser.WithReconciliationCache(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, closeCache()) })
	ctx = withHandoffPass(ctx)
	factory, ok := parser.ProviderFactoryByType(agent)
	require.True(t, ok)
	provider := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}, Machine: "local"})
	engine.syncMu.Lock()
	defer engine.syncMu.Unlock()
	var files []parser.DiscoveredFile
	err = provider.(parser.StreamingDiscoverer).DiscoverEach(ctx, func(source parser.SourceRef) error {
		if expectedSource != "" {
			require.Equal(t, expectedSource, source.DisplayPath)
		}
		update()
		done := make(chan error, 1)
		go func() {
			if mode == "visual-studio-path" {
				done <- engine.SyncPathsContext(t.Context(), []string{retryPath})
			} else {
				done <- engine.SyncSingleSessionContext(t.Context(), sessionID)
			}
		}()
		require.Eventually(t, func() bool { return engine.syncMu.liveWaiting() }, 10*time.Second, time.Millisecond)
		require.True(t, engine.handoffLive(ctx))
		require.NoError(t, requireReceiveWithin(t, done, 10*time.Second))
		files = append(files, parser.DiscoveredFile{Agent: agent, Path: source.DisplayPath, ProviderSource: &source, ProviderProcess: true, ForceFullParse: true})
		return nil
	})
	require.NoError(t, err)
	require.Len(t, files, 1)
	results := engine.startWorkers(ctx, files)
	stats := engine.collectAndBatchWithOptions(ctx, results, len(files), 1, nil, syncWriteDefault, collectAndBatchOptions{})
	if mode == "aider" {
		assert.Equal(t, 1, stats.Deferred)
		assert.Equal(t, []string{retryPath}, stats.deferredRetryPaths)
	}
	messages, err := database.GetAllMessages(t.Context(), sessionID)
	require.NoError(t, err)
	if mode == "aider" {
		require.Len(t, messages, 6)
	} else {
		require.Len(t, messages, 3)
	}
	assert.Equal(t, wantMessages[0], messages[len(messages)-2].Content)
	assert.Equal(t, wantMessages[1], messages[len(messages)-1].Content)
}
