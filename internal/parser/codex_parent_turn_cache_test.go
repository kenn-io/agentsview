package parser

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func codexParentTurnsFixture(tb testing.TB, pages, turns int) (ProviderFactory, ProviderConfig, SourceRef) {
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

func TestCodexForkParentTurnsReuseCombinedSet(t *testing.T) {
	for _, pages := range []int{2, 80} {
		t.Run(strconv.Itoa(pages), func(t *testing.T) {
			var allocations []float64
			for _, turns := range []int{1, 2000} {
				factory, cfg, source := codexParentTurnsFixture(t, pages, turns)
				allocations = append(allocations, testing.AllocsPerRun(3, func() {
					p := factory.NewProvider(cfg).(*codexProvider)
					ids, ok := p.parentTurnResolver(t.Context(), source.Opaque.(codexSource).Path)(revertThread)
					require.True(t, ok)
					require.Len(t, ids, pages*turns+1)
					_, hasHead := ids["head-turn"]
					_, hasPage := ids["page-0-turn-0"]
					require.True(t, hasHead)
					require.True(t, hasPage)
				}))
			}
			t.Logf("warm allocations for 1 and 2000 turns per page: %v", allocations)
			assert.Less(t, allocations[1], 2*allocations[0], "unchanged parent turns must not be read or copied per fork")
		})
	}
}

func BenchmarkCodexForkParentTurns(b *testing.B) {
	for _, pages := range []int{2, 80} {
		b.Run(strconv.Itoa(pages), func(b *testing.B) {
			factory, cfg, source := codexParentTurnsFixture(b, pages, 2000)
			out, err := factory.NewProvider(cfg).Parse(b.Context(), ParseRequest{Source: source})
			require.NoError(b, err)
			require.Len(b, out.Results, 1)
			require.Len(b, out.Results[0].Result.Messages, 1)
			require.Equal(b, "new answer", out.Results[0].Result.Messages[0].Content)
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				out, err := factory.NewProvider(cfg).Parse(b.Context(), ParseRequest{Source: source})
				require.NoError(b, err)
				require.Len(b, out.Results, 1)
				require.Len(b, out.Results[0].Result.Messages, 1)
			}
		})
	}
}

func TestCodexParentTurnCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "parent.jsonl")
	require.NoError(t, os.WriteFile(path, []byte("one\n"), 0o600))
	info, err := os.Stat(path)
	require.NoError(t, err)
	key := codexParentTurnCacheKeyFor(path, info)
	turns := map[string]struct{}{"opaque-turn": {}}

	cache := newCodexParentTurnCache(1)
	cache.Put([]codexParentTurnCacheKey{key}, turns)
	got, ok := cache.Get([]codexParentTurnCacheKey{key})
	require.True(t, ok)
	assert.Equal(t, turns, got)

	other := key
	other.path = filepath.Join(filepath.Dir(path), "other.jsonl")
	cache.Put([]codexParentTurnCacheKey{other}, map[string]struct{}{"other": {}})
	_, kept := cache.Get([]codexParentTurnCacheKey{key})
	assert.False(t, kept)
}

func TestCodexParentTurnCacheDoesNotPinTurnContextLines(t *testing.T) {
	root := t.TempDir()
	dayDir := filepath.Join(root, "2026", "11", "01")
	require.NoError(t, os.MkdirAll(dayDir, 0o755))

	const (
		parentID = "20000000-0000-4000-8000-000000000001"
		childID  = "30000000-0000-4000-8000-000000000001"
		turns    = 200
	)
	padding := strings.Repeat("instruction text ", 4096) // ~69 KiB per turn_context (~13.8 MiB total)

	var parentBuf strings.Builder
	fmt.Fprintf(&parentBuf, `{"timestamp":"2026-11-01T00:00:00Z","type":"session_meta","payload":{"id":%q,"cwd":"/tmp/repro"}}`+"\n", parentID)
	for i := range turns {
		fmt.Fprintf(&parentBuf, `{"timestamp":"2026-11-01T00:00:01Z","type":"turn_context","payload":{"turn_id":"turn-%d","model":"gpt-5","effort":"high","developer_instructions":%q}}`+"\n", i, padding)
	}
	parentPath := filepath.Join(dayDir, "rollout-2026-11-01T00-00-00-"+parentID+".jsonl")
	require.NoError(t, os.WriteFile(parentPath, []byte(parentBuf.String()), 0o600))

	childPath := filepath.Join(dayDir, "rollout-2026-11-01T00-01-00-"+childID+".jsonl")
	childContent := strings.Join([]string{
		fmt.Sprintf(`{"timestamp":"2026-11-01T00:01:00Z","type":"session_meta","payload":{"id":%q,"forked_from_id":%q,"cwd":"/tmp/repro","git":{"branch":"main"}}}`, childID, parentID),
		fmt.Sprintf(`{"timestamp":"2026-11-01T00:01:01Z","type":"turn_context","payload":{"turn_id":"child-turn","model":"gpt-5","effort":"high","developer_instructions":%q}}`, padding),
		`{"timestamp":"2026-11-01T00:01:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}}`,
		`{"timestamp":"2026-11-01T00:01:03Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"world"}]}}`,
	}, "\n") + "\n"
	require.NoError(t, os.WriteFile(childPath, []byte(childContent), 0o600))

	factory, ok := ProviderFactoryByType(AgentCodex)
	require.True(t, ok)
	p := factory.NewProvider(ProviderConfig{Roots: []string{root}}).(*codexProvider)

	runtime.GC()
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	ids, resolved := p.parentTurnResolver(t.Context(), childPath)(parentID)
	require.True(t, resolved)
	require.Len(t, ids, turns)

	runtime.GC()
	runtime.GC()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(ids)

	// Without cloning turn_id keys, the 200 ~69 KiB turn_context lines remain
	// pinned (~13.8 MiB). With cloning, retained heap growth is well under 2 MiB.
	var retained int64
	if after.HeapAlloc > before.HeapAlloc {
		retained = int64(after.HeapAlloc - before.HeapAlloc)
	}
	assert.Less(t, retained, int64(4<<20),
		"parentTurnCache must not pin full turn_context lines (retained=%d bytes)", retained)

	// Also verify parsed message metadata does not pin turn_context lines.
	childRef, found, err := p.FindSource(t.Context(), FindSourceRequest{StoredFilePath: childPath})
	require.NoError(t, err)
	require.True(t, found)
	out, err := p.Parse(t.Context(), ParseRequest{Source: childRef})
	require.NoError(t, err)
	require.Len(t, out.Results, 1)
	require.Len(t, out.Results[0].Result.Messages, 2)
	assistant := out.Results[0].Result.Messages[1]
	assert.Equal(t, RoleAssistant, assistant.Role)
	assert.Equal(t, "gpt-5", assistant.Model)
	assert.Equal(t, "high", assistant.ReasoningEffort)
	assert.Equal(t, unsafe.StringData(string(RoleAssistant)), unsafe.StringData(string(assistant.Role)),
		"role should reuse the constant string rather than slicing the JSONL line")
}
