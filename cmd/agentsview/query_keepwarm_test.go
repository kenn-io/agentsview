package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestQueryKeepWarm(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint string
		fallback       bool
		warm           bool
	}{
		{"default port", "http://localhost:11434/v1", false, true},
		{"custom port", "http://127.0.0.1:1234/v1", true, true},
		{"ipv6", "http://[::1]:11434/v1", false, true},
		{"other provider", "http://localhost:1234/v1", false, false},
		{"remote ollama", "http://192.0.2.1:11434/v1", false, false},
		{"remote marked", "https://example.com/v1", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				var calls atomic.Int32
				enc := vectorEncoder{
					Endpoint: func(context.Context) (string, error) { return tc.endpoint, nil },
					Encode: func(_ context.Context, _ []string) ([][]float32, error) {
						calls.Add(1)
						return [][]float32{{1}}, nil
					},
				}
				query, done := keepQueryModelWarm(ctx, enc, tc.fallback)
				time.Sleep(queryKeepWarmInterval)
				synctest.Wait()
				assert.EqualValues(t, 0, calls.Load())
				_, err := query(ctx, []string{"query"})
				require.NoError(t, err)
				time.Sleep(2 * queryKeepWarmInterval)
				synctest.Wait()
				if tc.warm {
					assert.EqualValues(t, 3, calls.Load())
				} else {
					assert.EqualValues(t, 1, calls.Load())
				}
				cancel()
				<-done
				before := calls.Load()
				time.Sleep(queryKeepWarmInterval)
				assert.Equal(t, before, calls.Load())
			})
		})
	}
}

func TestQueryKeepWarmFailedQuery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		var calls atomic.Int32
		query, done := keepQueryModelWarm(ctx, vectorEncoder{
			Endpoint: func(context.Context) (string, error) { return "http://localhost:11434/v1", nil },
			Encode: func(context.Context, []string) ([][]float32, error) {
				calls.Add(1)
				return nil, errors.New("unavailable")
			},
		}, false)
		_, err := query(ctx, []string{"query"})
		require.Error(t, err)
		time.Sleep(queryKeepWarmInterval)
		synctest.Wait()
		assert.EqualValues(t, 1, calls.Load())
		cancel()
		<-done
	})
}
