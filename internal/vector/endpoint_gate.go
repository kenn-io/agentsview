package vector

import (
	"context"
	"math"
	"sync"

	"go.kenn.io/kit/embedconfig"
	"golang.org/x/sync/semaphore"
)

type embeddingEndpointGate struct {
	mu         sync.Mutex
	gate       *semaphore.Weighted
	cancelWarm context.CancelFunc
}

var embeddingEndpointGates sync.Map

func endpointGate(endpoint string) (*embeddingEndpointGate, error) {
	canonical, err := embedconfig.CanonicalEndpoint(endpoint, true)
	if err != nil {
		return nil, err
	}
	gate, _ := embeddingEndpointGates.LoadOrStore(canonical, &embeddingEndpointGate{gate: semaphore.NewWeighted(math.MaxInt64)})
	return gate.(*embeddingEndpointGate), nil
}

// TryWarmEndpoint reserves an idle endpoint until the warmer releases it.
// A foreground encode cancels the returned context before waiting for release.
func TryWarmEndpoint(ctx context.Context, endpoint string) (context.Context, func(), bool) {
	gate, err := endpointGate(endpoint)
	if err != nil {
		return nil, nil, false
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if !gate.gate.TryAcquire(math.MaxInt64) {
		return nil, nil, false
	}
	warmCtx, cancel := context.WithCancel(ctx)
	gate.cancelWarm = cancel
	return warmCtx, func() {
		gate.mu.Lock()
		gate.cancelWarm = nil
		cancel()
		gate.gate.Release(math.MaxInt64)
		gate.mu.Unlock()
	}, true
}

func encodeAtEndpoint(ctx context.Context, gate *embeddingEndpointGate, encode func() ([][]float32, error)) ([][]float32, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	gate.mu.Lock()
	acquired := gate.gate.TryAcquire(1)
	if !acquired && gate.cancelWarm != nil {
		gate.cancelWarm()
	}
	gate.mu.Unlock()
	if !acquired {
		if err := gate.gate.Acquire(ctx, 1); err != nil {
			return nil, err
		}
	}
	defer gate.gate.Release(1)
	return encode()
}
