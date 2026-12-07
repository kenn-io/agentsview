package vector

import (
	"context"
	"math"
	"sync"

	"go.kenn.io/kit/embedconfig"
	"golang.org/x/sync/semaphore"
)

var embeddingEndpointGates sync.Map

func endpointGate(endpoint string) (*semaphore.Weighted, error) {
	canonical, err := embedconfig.CanonicalEndpoint(endpoint, true)
	if err != nil {
		return nil, err
	}
	gate, _ := embeddingEndpointGates.LoadOrStore(canonical, semaphore.NewWeighted(math.MaxInt64))
	return gate.(*semaphore.Weighted), nil
}

// TryWarmEndpoint reserves an endpoint only when no encode is in progress.
func TryWarmEndpoint(endpoint string) (func(), bool) {
	gate, err := endpointGate(endpoint)
	if err != nil || !gate.TryAcquire(math.MaxInt64) {
		return nil, false
	}
	return func() { gate.Release(math.MaxInt64) }, true
}

func encodeAtEndpoint(ctx context.Context, gate *semaphore.Weighted, encode func() ([][]float32, error)) ([][]float32, error) {
	if err := gate.Acquire(ctx, 1); err != nil {
		return nil, err
	}
	defer gate.Release(1)
	return encode()
}
