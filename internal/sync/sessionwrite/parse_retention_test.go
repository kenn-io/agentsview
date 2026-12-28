package sessionwrite

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBulkParseRetentionBudgetBoundsConcurrentSourceWeight(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		budget := NewBulkParseRetentionBudget(DefaultBulkParseRetentionBytes)
		first, err := budget.Acquire(t.Context(), DefaultParseRetentionBytes)
		require.NoError(t, err)
		t.Cleanup(first.Release)

		acquired := make(chan *ParseRetentionLease, 1)
		go func() {
			second, acquireErr := budget.Acquire(
				t.Context(), DefaultParseRetentionBytes,
			)
			if acquireErr == nil {
				acquired <- second
			}
		}()

		synctest.Wait()
		assert.True(t, budget.UnderPressure(),
			"second bulk parse must wait for retained capacity")
		select {
		case second := <-acquired:
			second.Release()
			require.FailNow(t, "second bulk parse admitted above the retention limit")
		default:
		}

		first.Release()
		synctest.Wait()
		select {
		case second := <-acquired:
			second.Release()
		default:
			require.FailNow(t, "second bulk parse was not admitted after capacity was released")
		}
		assert.Equal(t, int64(2), budget.Acquired.Load())
	})
}

func TestBulkParseRetentionBudgetAdmitsWorkerPoolForMediumSources(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		budget := NewBulkParseRetentionBudget(DefaultBulkParseRetentionBytes)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		for range MaxWorkers {
			lease, err := budget.Acquire(ctx, 6<<20)
			require.NoError(t, err,
				"bulk admission must preserve the full worker pool for medium sources")
			t.Cleanup(lease.Release)
		}
	})
}

func TestBulkParseRetentionBudgetScavengesOncePerParseBearingPass(t *testing.T) {
	t.Parallel()
	budget := NewBulkParseRetentionBudget(DefaultBulkParseRetentionBytes)
	var scavenges int
	budget.Scavenge = func() { scavenges++ }

	budget.ScavengeIfNeeded()
	assert.Zero(t, scavenges, "a pass with no parses must not scavenge")

	lease, err := budget.Acquire(
		t.Context(), ParseRetentionScavengeThreshold,
	)
	require.NoError(t, err)
	lease.Release()
	budget.ScavengeIfNeeded()
	budget.ScavengeIfNeeded()
	assert.Equal(t, 1, scavenges,
		"one parse-bearing pass needs exactly one end-of-pass scavenge")
}

func TestBulkParseRetentionBudgetChargesUnknownSourceConservatively(t *testing.T) {
	t.Parallel()
	budget := NewBulkParseRetentionBudget(DefaultBulkParseRetentionBytes)
	lease, err := budget.Acquire(t.Context(), 0)
	require.NoError(t, err)
	t.Cleanup(lease.Release)

	assert.Equal(t, budget.Capacity, lease.Weight,
		"an unknown source must reserve all active parse capacity")
	assert.GreaterOrEqual(t, lease.RetainedBytes, budget.PendingCapacity,
		"an unknown source must trigger a standalone pending write")
}

func TestParseRetentionBudgetBoundsConcurrentSourceWeight(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		budget := NewParseRetentionBudget(DefaultParseRetentionBytes)
		first, err := budget.Acquire(t.Context(), 7<<20)
		require.NoError(t, err)
		second, err := budget.Acquire(t.Context(), 7<<20)
		require.NoError(t, err)
		t.Cleanup(first.Release)
		t.Cleanup(second.Release)

		acquired := make(chan *ParseRetentionLease, 1)
		go func() {
			lease, acquireErr := budget.Acquire(t.Context(), 7<<20)
			if acquireErr == nil {
				acquired <- lease
			}
		}()

		synctest.Wait()
		select {
		case lease := <-acquired:
			lease.Release()
			require.FailNow(t, "third parse admitted above the weighted retention limit")
		default:
		}

		first.Release()
		synctest.Wait()
		select {
		case lease := <-acquired:
			lease.Release()
		default:
			require.FailNow(t, "third parse was not admitted after capacity was released")
		}
	})
}

func TestParseRetentionBudgetRunsOversizedSourceExclusively(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		budget := NewParseRetentionBudget(DefaultParseRetentionBytes)
		oversized, err := budget.Acquire(t.Context(), DefaultParseRetentionBytes)
		require.NoError(t, err)
		t.Cleanup(oversized.Release)

		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		acquired := make(chan error, 1)
		go func() {
			_, acquireErr := budget.Acquire(ctx, 1)
			acquired <- acquireErr
		}()
		synctest.Sleep(50 * time.Millisecond)
		synctest.Wait()
		select {
		case err = <-acquired:
		default:
			require.FailNow(t, "oversized source admission did not reach its deadline")
		}
		require.ErrorIs(t, err, context.DeadlineExceeded)

		oversized.Release()
		lease, err := budget.Acquire(t.Context(), 1)
		require.NoError(t, err)
		lease.Release()
	})
}

func TestParseRetentionBudgetScavengesOnceAfterKnownLargeSource(t *testing.T) {
	t.Parallel()
	budget := NewParseRetentionBudget(DefaultParseRetentionBytes)
	var scavenges int
	budget.Scavenge = func() { scavenges++ }

	unknown, err := budget.Acquire(t.Context(), 0)
	require.NoError(t, err)
	unknown.Release()
	budget.ScavengeIfNeeded()
	assert.Zero(t, scavenges, "unknown sources must not force GC on every virtual event")

	large, err := budget.Acquire(t.Context(), ParseRetentionScavengeThreshold)
	require.NoError(t, err)
	large.Release()
	budget.ScavengeIfNeeded()
	budget.ScavengeIfNeeded()
	assert.Equal(t, 1, scavenges, "one large batch needs one post-write scavenge")
}

func TestParseRetentionBudgetAdmissionWeights(t *testing.T) {
	t.Parallel()
	bulk := NewBulkParseRetentionBudget(DefaultBulkParseRetentionBytes)
	daemon := NewParseRetentionBudget(DefaultParseRetentionBytes)
	for _, tc := range []struct {
		name         string
		budget       *ParseRetentionBudget
		sourceBytes  int64
		wantWeight   int64
		wantRetained int64
	}{
		{"bulk_one_byte", bulk, 1, 65540, 65540},
		{"bulk_six_mib", bulk, 6291456, 25231360, 25231360},
		{"bulk_below_clamp", bulk, 67092479, 268435452, 268435452},
		{"bulk_at_clamp", bulk, 67092480, 268435456, 268435456},
		{"bulk_saturated", bulk, 134217728, 268435456, 268435456},
		{"bulk_unknown", bulk, 0, 268435456, 268435456},
		{"bulk_negative", bulk, -1, 268435456, 268435456},
		{"daemon_sixty_four_mib", daemon, 67108864, 67108864, 67108864},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.wantWeight, tc.budget.Weight(tc.sourceBytes))
			assert.Equal(t, tc.wantRetained, tc.budget.RetainedBytes(tc.sourceBytes))
		})
	}
}
