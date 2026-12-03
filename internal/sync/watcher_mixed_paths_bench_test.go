package sync

import (
	"fmt"
	"testing"
)

func BenchmarkWatcherMixedPendingPaths(b *testing.B) {
	for _, n := range []int{32, 512, 4096} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			p := newPendingWatchBatch(8192, 2<<20)
			for i := 0; i < n; i++ {
				p.Add(fmt.Sprintf("/new/%05d.jsonl", i))
				path := fmt.Sprintf("/retry/%05d.jsonl", i)
				p.Add(path)
				p.orderedPaths[path] = struct{}{}
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				_ = p.independentPaths()
			}
		})
	}
}
