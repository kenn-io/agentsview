package clickhouse

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStoreStartBackgroundDoesNotBlockCaller(t *testing.T) {
	store := NewStoreFromDB(nil, nil)
	store.scheduleServeMaintenance()

	maintStarted := make(chan struct{})
	maintRelease := make(chan struct{})
	warmStarted := make(chan struct{})
	warmRelease := make(chan struct{})

	var mu sync.Mutex
	var order []string
	var releaseOnce sync.Once
	releaseAll := func() {
		releaseOnce.Do(func() {
			close(maintRelease)
			close(warmRelease)
		})
	}
	t.Cleanup(releaseAll)

	store.backgroundMaintenanceFn = func(ctx context.Context, _ *sql.DB) error {
		mu.Lock()
		order = append(order, "maintenance")
		mu.Unlock()
		close(maintStarted)
		select {
		case <-maintRelease:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	store.backgroundWarmFn = func(ctx context.Context) error {
		mu.Lock()
		order = append(order, "warm")
		mu.Unlock()
		close(warmStarted)
		select {
		case <-warmRelease:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	assert.True(t, store.ServeMaintenancePending())
	store.StartBackground(t.Context())

	// StartBackground must return immediately while background maintenance is still blocked.
	select {
	case <-maintStarted:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "background maintenance did not start asynchronously")
	}
	assert.True(t, store.ServeMaintenancePending(), "maintenance must remain pending until released")

	releaseAll()
	select {
	case <-warmStarted:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "usage warm-up did not start after maintenance")
	}

	store.WaitBackground()
	assert.False(t, store.ServeMaintenancePending())

	mu.Lock()
	gotOrder := append([]string(nil), order...)
	mu.Unlock()
	assert.Equal(t, []string{"maintenance", "warm"}, gotOrder)
	store.stopBackground()
}
