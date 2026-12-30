package recalldb

import (
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func BenchmarkRecallEvidenceWindowFiveAgentEventCalls(b *testing.B) {
	d := testDB(b)
	const msgs, callsPerMsg = 200, 3
	coretest.SeedBenchToolResultSession(b, d.DB, "bench-recall", msgs, callsPerMsg, 5)
	ctx := b.Context()
	b.ResetTimer()
	for b.Loop() {
		w, err := d.BuildRecallEvidenceWindow(ctx, "bench-recall", 0, msgs-1)
		if err != nil {
			require.NoError(b, err)
		}
		if len(w.Messages) != msgs || w.Messages[0].ToolCalls[0].ResultContent == "" {
			require.Len(b, w.Messages, msgs, "unexpected window")
			require.NotEmpty(b, w.Messages[0].ToolCalls, "unexpected window")
			require.NotEmpty(b, w.Messages[0].ToolCalls[0].ResultContent, "unexpected window")
		}
	}
}

func BenchmarkRecallEvidenceWindowSingleEventCallsColdPools(b *testing.B) {
	d := testDB(b)
	const msgs, callsPerMsg = 200, 3
	coretest.SeedBenchToolResultSession(b, d.DB, "bench-recall-1", msgs, callsPerMsg, 1)
	ctx := b.Context()
	b.ResetTimer()
	for b.Loop() {
		// Two collections evict both the primary and victim sync.Pool
		// caches. Keep them outside the measurement so every operation
		// measures the same cold-pool read instead of whichever pool state
		// the process happened to inherit from earlier benchmarks.
		b.StopTimer()
		runtime.GC()
		runtime.GC()
		b.StartTimer()
		w, err := d.BuildRecallEvidenceWindow(ctx, "bench-recall-1", 0, msgs-1)
		if err != nil {
			require.NoError(b, err)
		}
		if len(w.Messages) != msgs || w.Messages[0].ToolCalls[0].ResultContent == "" {
			require.Len(b, w.Messages, msgs, "unexpected window")
			require.NotEmpty(b, w.Messages[0].ToolCalls, "unexpected window")
			require.NotEmpty(b, w.Messages[0].ToolCalls[0].ResultContent, "unexpected window")
		}
	}
}
