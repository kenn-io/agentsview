package vector

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEndpointGateCoordinatesEncodesAndWarming(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const endpoint = "http://127.0.0.1:11434/v1"
		gate, err := endpointGate(endpoint)
		require.NoError(t, err)
		started := make(chan struct{}, 2)
		release := make(chan struct{})
		for range 2 {
			go func() {
				_, _ = encodeAtEndpoint(t.Context(), gate, func() ([][]float32, error) {
					started <- struct{}{}
					<-release
					return nil, nil
				})
			}()
		}
		<-started
		<-started
		_, _, ok := TryWarmEndpoint(t.Context(), endpoint)
		assert.False(t, ok)
		close(release)
		synctest.Wait()
		_, stopWarm, ok := TryWarmEndpoint(t.Context(), endpoint)
		require.True(t, ok)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		_, err = encodeAtEndpoint(ctx, gate, func() ([][]float32, error) { return nil, nil })
		require.ErrorIs(t, err, context.Canceled)
		resumed := make(chan struct{})
		go func() {
			_, _ = encodeAtEndpoint(t.Context(), gate, func() ([][]float32, error) {
				close(resumed)
				return nil, nil
			})
		}()
		synctest.Wait()
		select {
		case <-resumed:
			require.FailNow(t, "encode started while warming")
		default:
		}
		stopWarm()
		<-resumed
		_, err = encodeAtEndpoint(t.Context(), gate, func() ([][]float32, error) { return nil, nil })
		require.NoError(t, err)
	})
}
