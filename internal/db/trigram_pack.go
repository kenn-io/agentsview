package db

import (
	"runtime"
	"sync"

	"go.kenn.io/agentsview/internal/trigram"
)

// trigramPackMaxWorkers bounds parallel packing goroutines so memory stays
// small (each worker holds ~300 KiB of scratch tables).
const trigramPackMaxWorkers = 8

type toolSubstringRow struct {
	id      int64
	content string
}

// toolSubstringBuilder holds reusable per-worker trigram packing state across
// batches of a tool substring index build. Callers discard it when the build
// finishes so scratch memory is not retained.
type toolSubstringBuilder struct {
	packers      []*trigram.Packer
	raisedConfig [3]bool
}

func newToolSubstringBuilder() *toolSubstringBuilder {
	return &toolSubstringBuilder{}
}

func (b *toolSubstringBuilder) ensurePackers(n int) {
	for len(b.packers) < n {
		b.packers = append(b.packers, trigram.NewPacker())
	}
}

// packRows deduplicates trigrams for each row in parallel.
func (b *toolSubstringBuilder) packRows(rows []toolSubstringRow) []string {
	out := make([]string, len(rows))
	if len(rows) == 0 {
		return out
	}
	if len(rows) == 1 {
		b.ensurePackers(1)
		out[0] = b.packers[0].Pack(rows[0].content)
		return out
	}
	workers := min(runtime.GOMAXPROCS(0), trigramPackMaxWorkers, len(rows))
	b.ensurePackers(workers)
	jobs := make(chan int, len(rows))
	for i := range rows {
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := range workers {
		go func(pk *trigram.Packer) {
			defer wg.Done()
			for idx := range jobs {
				out[idx] = pk.Pack(rows[idx].content)
			}
		}(b.packers[w])
	}
	wg.Wait()
	return out
}
