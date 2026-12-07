package main

import (
	"context"
	"net/url"
	"sync/atomic"
	"time"

	kitvec "go.kenn.io/kit/vector"
)

const queryKeepWarmInterval = 4 * time.Minute

func isOllamaEndpoint(endpoint string, cpuFallback bool) bool {
	u, err := url.Parse(endpoint)
	return (err == nil && u.Port() == "11434") || cpuFallback
}

func keepQueryModelWarm(ctx context.Context, enc vectorEncoder, cpuFallback bool) (kitvec.EncodeFunc, <-chan struct{}) {
	var searched atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(queryKeepWarmInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !searched.Load() {
					continue
				}
				attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
				endpoint, err := enc.Endpoint(attempt)
				if err == nil && isOllamaEndpoint(endpoint, cpuFallback) {
					if u, err := url.Parse(endpoint); err == nil && isLoopbackHost(u.Hostname()) {
						_, _ = enc.Encode(attempt, []string{"search by meaning"})
					}
				}
				cancel()
			}
		}
	}()
	return func(ctx context.Context, texts []string) ([][]float32, error) {
		vectors, err := enc.Encode(ctx, texts)
		if err == nil {
			searched.Store(true)
		}
		return vectors, err
	}, done
}
