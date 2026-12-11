package main

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

func BenchmarkActiveAppend(b *testing.B) {
	for _, size := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("sessions=%d", size), func(b *testing.B) {
			o := options{Sessions: size, Turns: 4, Active: 8, ContentBytes: 512}
			var r report
			sources, database, engine, err := r.ingest(b.Context(), o, b.TempDir())
			require.NoError(b, err)
			b.Cleanup(func() {
				engine.Close()
				require.NoError(b, database.Close())
			})
			paths := make([]string, o.Active)
			for i := range o.Active {
				paths[i] = sources[i].Path
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				b.StopTimer()
				for i := range o.Active {
					require.NoError(b, sources[i].appendTurns(b.Context(), 1, o.ContentBytes))
				}
				b.StartTimer()
				require.NoError(b, engine.SyncPathsContext(b.Context(), paths))
			}
		})
	}
}
