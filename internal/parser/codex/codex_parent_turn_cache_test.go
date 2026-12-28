package codex

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func codexParentTurnsFixture(tb testing.TB, pages, turns int) (parser.ProviderFactory, parser.ProviderConfig, parser.SourceRef) {
	tb.Helper()
	factory, cfg, source := codexForkInventoryFixture(tb, 0)
	for page := range pages {
		var content strings.Builder
		for turn := range turns {
			fmt.Fprintf(&content, "{\"type\":\"turn_context\",\"payload\":{\"turn_id\":\"page-%d-turn-%d\"}}\n", page, turn)
		}
		name := fmt.Sprintf("rollout-2026-09-01T12-00-00-%s_00000000-0000-4000-8000-%012d.jsonl", revertThread, page)
		require.NoError(tb, os.WriteFile(filepath.Join(cfg.Roots[0], name), []byte(content.String()), 0o600))
	}
	return factory, cfg, source
}

func TestCodexForkParentTurnsCombinesPages(t *testing.T) {
	t.Parallel()
	const (
		pages = 2
		turns = 4
	)
	factory, cfg, source := codexParentTurnsFixture(t, pages, turns)
	p := factory.NewProvider(cfg).(*codexProvider)
	ids, ok := p.parentTurnResolver(t.Context(), source.Opaque.(codexSource).Path)(revertThread, false)
	require.True(t, ok)
	require.Len(t, ids.turnIDs, pages*turns+1)
	_, hasHead := ids.turnIDs["head-turn"]
	_, hasPage := ids.turnIDs["page-0-turn-0"]
	assert.True(t, hasHead)
	assert.True(t, hasPage)
}

func BenchmarkCodexForkParentTurns(b *testing.B) {
	for _, pages := range []int{2, 80} {
		b.Run(strconv.Itoa(pages), func(b *testing.B) {
			factory, cfg, source := codexParentTurnsFixture(b, pages, 2000)
			out, err := factory.NewProvider(cfg).Parse(b.Context(), parser.ParseRequest{Source: source})
			require.NoError(b, err)
			require.Len(b, out.Results, 1)
			require.Len(b, out.Results[0].Result.Messages, 1)
			require.Equal(b, "new answer", out.Results[0].Result.Messages[0].Content)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				out, err := factory.NewProvider(cfg).Parse(b.Context(), parser.ParseRequest{Source: source})
				require.NoError(b, err)
				require.Len(b, out.Results, 1)
				require.Len(b, out.Results[0].Result.Messages, 1)
			}
		})
	}
}

func TestCodexParentTurnCache(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "parent.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("one\n"), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err)
	key := codexParentTurnCacheKeyFor(path, info)
	turns := map[string]struct{}{"opaque-turn": {}}

	cache := newCodexParentTurnCache(1)
	cache.Put([]codexParentTurnCacheKey{key}, codexParentHistory{turnIDs: turns})
	got, ok := cache.Get([]codexParentTurnCacheKey{key})
	require.True(t, ok)
	assert.Equal(t, turns, got.turnIDs)

	other := key
	other.path = filepath.Join(filepath.Dir(path), "other.jsonl")
	cache.Put([]codexParentTurnCacheKey{other}, codexParentHistory{turnIDs: map[string]struct{}{"other": {}}})
	_, kept := cache.Get([]codexParentTurnCacheKey{key})
	assert.False(t, kept)
}

func writeCodexTurnContextFixture(tb testing.TB, turns, paddingRepeats int) (root, childPath, parentID string) {
	tb.Helper()
	root = tb.TempDir()
	dayDir := filepath.Join(root, "2026", "11", "01")
	require.NoError(tb, os.MkdirAll(dayDir, 0o755))

	parentID = "20000000-0000-4000-8000-000000000001"
	const childID = "30000000-0000-4000-8000-000000000001"
	padding := strings.Repeat("instruction text ", paddingRepeats)

	var parentBuf strings.Builder
	fmt.Fprintf(&parentBuf, `{"timestamp":"2026-11-01T00:00:00Z","type":"session_meta","payload":{"id":%q,"cwd":"/tmp/repro"}}`+"\n", parentID)
	for i := range turns {
		fmt.Fprintf(&parentBuf, `{"timestamp":"2026-11-01T00:00:01Z","type":"turn_context","payload":{"turn_id":"turn-%d","model":"gpt-5","effort":"high","developer_instructions":%q}}`+"\n", i, padding)
	}
	parentPath := filepath.Join(dayDir, "rollout-2026-11-01T00-00-00-"+parentID+".jsonl")
	require.NoError(tb, os.WriteFile(parentPath, []byte(parentBuf.String()), 0o600))

	childPath = filepath.Join(dayDir, "rollout-2026-11-01T00-01-00-"+childID+".jsonl")
	childContent := strings.Join([]string{
		fmt.Sprintf(`{"timestamp":"2026-11-01T00:01:00Z","type":"session_meta","payload":{"id":%q,"forked_from_id":%q,"cwd":"/tmp/repro","git":{"branch":"main"}}}`, childID, parentID),
		fmt.Sprintf(`{"timestamp":"2026-11-01T00:01:01Z","type":"turn_context","payload":{"turn_id":"child-turn","model":"gpt-5","effort":"high","developer_instructions":%q}}`, padding),
		`{"timestamp":"2026-11-01T00:01:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}}`,
		`{"timestamp":"2026-11-01T00:01:03Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"world"}]}}`,
	}, "\n") + "\n"
	require.NoError(tb, os.WriteFile(childPath, []byte(childContent), 0o600))
	return root, childPath, parentID
}

func assertStringNotAliasingLine(t *testing.T, line, got, label string) {
	t.Helper()
	require.NotEmpty(t, got, label)
	lineStart := uintptr(unsafe.Pointer(unsafe.StringData(line)))
	lineEnd := lineStart + uintptr(len(line))
	gotPtr := uintptr(unsafe.Pointer(unsafe.StringData(got)))
	assert.False(t, gotPtr >= lineStart && gotPtr < lineEnd,
		"%s must be cloned rather than aliasing the raw JSONL line", label)
}

func TestCodexParentTurnCacheClonesKeysAndMetadata(t *testing.T) {
	t.Parallel()
	const turns = 10
	root, childPath, parentID := writeCodexTurnContextFixture(t, turns, 16)

	// Verify turn_id extraction and turn_context metadata fields clone strings
	// instead of pinning the raw JSONL line buffer.
	rawLine := fmt.Sprintf(
		`{"timestamp":"2026-11-01T00:00:01Z","type":"turn_context","payload":{"turn_id":"turn-0","model":"gpt-5","effort":"high","developer_instructions":%q}}`,
		strings.Repeat("x", 1024),
	)
	turnID, ok := codexTurnContextID(rawLine)
	require.True(t, ok)
	assert.Equal(t, "turn-0", turnID)
	assertStringNotAliasingLine(t, rawLine, turnID, "parent turn_id")

	var builder codexSessionBuilder
	_, err := builder.processLine(t.Context(), rawLine)
	require.NoError(t, err)
	assert.Equal(t, "turn-0", builder.sourceTurnID)
	assert.Equal(t, "gpt-5", builder.Model)
	assert.Equal(t, "high", builder.ReasoningEffort)
	assertStringNotAliasingLine(t, rawLine, builder.sourceTurnID, "sourceTurnID")
	assertStringNotAliasingLine(t, rawLine, builder.Model, "model")
	assertStringNotAliasingLine(t, rawLine, builder.ReasoningEffort, "reasoningEffort")

	factory, ok := testFactoryFor(parser.AgentCodex)
	require.True(t, ok)
	p := factory.NewProvider(parser.ProviderConfig{Roots: []string{root}}).(*codexProvider)

	ids, resolved := p.parentTurnResolver(t.Context(), childPath)(parentID, true)
	require.True(t, resolved)
	require.Len(t, ids.turnIDs, turns)

	// Verify parsed message metadata reuses constant strings rather than slicing lines.
	childRef, found, err := p.FindSource(t.Context(), parser.FindSourceRequest{StoredFilePath: childPath})
	require.NoError(t, err)
	require.True(t, found)
	out, err := p.Parse(t.Context(), parser.ParseRequest{Source: childRef})
	require.NoError(t, err)
	require.Len(t, out.Results, 1)
	require.Len(t, out.Results[0].Result.Messages, 2)
	assistant := out.Results[0].Result.Messages[1]
	assert.Equal(t, parser.RoleAssistant, assistant.Role)
	assert.Equal(t, "gpt-5", assistant.Model)
	assert.Equal(t, "high", assistant.ReasoningEffort)
	assert.Equal(t, unsafe.StringData(string(parser.RoleAssistant)), unsafe.StringData(string(assistant.Role)),
		"role should reuse the constant string rather than slicing the JSONL line")
}

func BenchmarkCodexParentTurnResolver(b *testing.B) {
	const turns = 200
	root, childPath, parentID := writeCodexTurnContextFixture(b, turns, 4096)
	factory, ok := testFactoryFor(parser.AgentCodex)
	require.True(b, ok)

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		// New provider per iteration exercises the cold parent-turn scan rather than hitting the cache.
		p := NewProviderFactory(factory.Definition()).NewProvider(parser.ProviderConfig{Roots: []string{root}}).(*codexProvider)
		ids, resolved := p.parentTurnResolver(b.Context(), childPath)(parentID, true)
		require.True(b, resolved)
		require.Len(b, ids.turnIDs, turns)
	}
}

func BenchmarkCodexParentTokenCountResolver(b *testing.B) {
	for _, counts := range []int{1000, 5000, 50000} {
		b.Run(strconv.Itoa(counts), func(b *testing.B) {
			root, childPath, parentID := writeCodexTurnContextFixture(b, 0, 0)
			parentPath := filepath.Join(filepath.Dir(childPath), "rollout-2026-11-01T00-00-00-"+parentID+".jsonl")
			f, err := os.OpenFile(parentPath, os.O_APPEND|os.O_WRONLY, 0o600)
			require.NoError(b, err)
			var records strings.Builder
			for i := range counts {
				fmt.Fprintf(&records, `{"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":%d,"output_tokens":%d,"total_tokens":%d},"last_token_usage":{"input_tokens":80,"output_tokens":20,"total_tokens":100},"model_context_window":272000}}}`+"\n", (i+1)*80, (i+1)*20, (i+1)*100)
			}
			_, err = f.WriteString(records.String())
			require.NoError(b, err)
			require.NoError(b, f.Close())
			factory, ok := testFactoryFor(parser.AgentCodex)
			require.True(b, ok)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				p := NewProviderFactory(factory.Definition()).NewProvider(parser.ProviderConfig{Roots: []string{root}}).(*codexProvider)
				history, resolved := p.parentTurnResolver(b.Context(), childPath)(parentID, true)
				require.True(b, resolved)
				require.Len(b, history.tokenCounts, counts)
			}
		})
	}
}
