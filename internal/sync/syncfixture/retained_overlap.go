package syncfixture

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/kit/stacktest"
)

// RetainedOverlapProbe holds reconciliation workers until target of them keep a
// member in memory at once, and records the most members and bytes held together.
type RetainedOverlapProbe struct {
	provider  parser.AgentType
	target    int
	arrived   chan struct{}
	release   chan struct{}
	active    atomic.Int32
	liveBytes atomic.Int64
	MaxActive atomic.Int32
	MaxBytes  atomic.Int64
}

func NewRetainedOverlapProbe(provider parser.AgentType, target int) *RetainedOverlapProbe {
	return &RetainedOverlapProbe{
		provider: provider, target: target,
		arrived: make(chan struct{}, target), release: make(chan struct{}),
	}
}

// Observe is the reconciliation retained member observer.
func (probe *RetainedOverlapProbe) Observe(provider parser.AgentType, retained int64) {
	if provider != probe.provider || retained <= 0 {
		return
	}
	active := probe.active.Add(1)
	liveBytes := probe.liveBytes.Add(retained)
	atomicMax(&probe.MaxActive, active)
	atomicMax(&probe.MaxBytes, liveBytes)
	select {
	case probe.arrived <- struct{}{}:
	case <-probe.release:
	}
	<-probe.release
	probe.liveBytes.Add(-retained)
	probe.active.Add(-1)
}

// WaitAndRelease waits until target members are held, then lets every worker go on.
func (probe *RetainedOverlapProbe) WaitAndRelease(t *testing.T) {
	t.Helper()
	defer func() {
		select {
		case <-probe.release:
		default:
			close(probe.release)
		}
	}()
	for range probe.target {
		select {
		case <-probe.arrived:
		case <-time.After(30 * time.Second):
			stacktest.Dump(t)
			require.FailNow(t, "timed out waiting for concurrent retained members")
		}
	}
	close(probe.release)
}

func atomicMax[T int32 | int64](value interface {
	Load() T
	CompareAndSwap(current, next T) bool
}, candidate T,
) {
	for current := value.Load(); candidate > current; current = value.Load() {
		if value.CompareAndSwap(current, candidate) {
			return
		}
	}
}
