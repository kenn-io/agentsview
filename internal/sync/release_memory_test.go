package sync

import (
	"os"
	"strings"

	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

// Test archives hold a few small sessions, so collecting garbage after each pass
// frees almost nothing, yet it took a fifth of this package's processor time.
// Benchmark runs keep the real function, because they measure time and memory.
func init() {
	for _, arg := range os.Args[1:] {
		if strings.HasPrefix(strings.TrimLeft(arg, "-"), "test.bench") {
			return
		}
	}
	sessionwrite.ReleaseMemory = func() {}
}
