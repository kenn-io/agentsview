package sync

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSkipPersistenceRetainsMutationsAcrossRestart(t *testing.T) {
	t.Parallel()
	const size = 8
	database := openTestDB(t)
	engine := NewEngine(t.Context(), database, EngineConfig{})
	t.Cleanup(engine.Close)
	entries := make(map[string]int64, size)
	for i := range size {
		entries[fmt.Sprintf("/archive/session-%d.jsonl", i)] = 42
	}
	engine.InjectSkipCache(entries)
	require.Equal(t, size, engine.files.PersistSkipCache(t.Context()))
	require.Equal(t, size, engine.files.PersistSkipCache(t.Context()))
	got, err := database.LoadSkippedFiles(t.Context())
	require.NoError(t, err)
	assert.Equal(t, entries, got)
	// A removed source must not return on the next flush or engine restart.
	engine.files.ClearSkip(t.Context(), "/archive/session-0.jsonl")
	delete(entries, "/archive/session-0.jsonl")
	engine.writer.CacheSkip("/archive/new.jsonl", 84)
	entries["/archive/new.jsonl"] = 84
	engine.files.PersistSkipCache(t.Context())
	restarted := NewEngine(t.Context(), database, EngineConfig{})
	t.Cleanup(restarted.Close)
	assert.Equal(t, entries, restarted.SnapshotSkipCache())
}

func BenchmarkPersistUnchangedSkipCache(b *testing.B) {
	routeBenchLogs(b)
	engine, database := openBenchEngine(b, b.TempDir())
	entries := make(map[string]int64, 10000)
	for i := range 10000 {
		entries[fmt.Sprintf("/archive/session-%d.jsonl", i)] = 42
	}
	engine.InjectSkipCache(entries)
	require.Equal(b, 10000, engine.files.PersistSkipCache(b.Context()))
	got, err := database.LoadSkippedFiles(b.Context())
	require.NoError(b, err)
	require.Len(b, got, 10000)
	b.ReportAllocs()
	for b.Loop() {
		require.Equal(b, 10000, engine.files.PersistSkipCache(b.Context()))
	}
}
