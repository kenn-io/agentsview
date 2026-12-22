package sync

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureWatcherLogs redirects the standard logger into a goroutine-safe
// buffer with no date prefix, restoring it when the test ends.
func captureWatcherLogs(t *testing.T) *watcherLogBuffer {
	t.Helper()
	output, flags := log.Writer(), log.Flags()
	buffer := &watcherLogBuffer{}
	log.SetOutput(buffer)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(output)
		log.SetFlags(flags)
	})
	return buffer
}

type watcherLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *watcherLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *watcherLogBuffer) take() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestWatcherFullSyncLogsCauseWithoutPendingOverflow(t *testing.T) {
	for _, tc := range []struct {
		name        string
		reasons     WatchSyncReasons
		wantReasons WatchSyncReasons
		wantLabels  string
	}{
		{name: "backend event loss", wantReasons: watchReasonBackendEventLoss, wantLabels: "backend_event_loss"},
		{name: "fallback", reasons: watchReasonFallbackStarted | watchReasonStreamStart, wantReasons: watchReasonFallbackStarted | watchReasonStreamStart, wantLabels: "fallback_started,stream_start_failed"},
		{name: "native recovery", reasons: watchReasonNativeRecovery, wantReasons: watchReasonNativeRecovery, wantLabels: "native_recovery"},
		{name: "fallback buffer", reasons: watchReasonFallbackBuffer, wantReasons: watchReasonFallbackBuffer, wantLabels: "fallback_buffer_overflow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureWatcherLogs(t)
			backend := newFakeWatchBackend()
			calls := make(chan WatchBatch, 1)
			watcher, err := newWatcherWithBackend(0, 0, func(_ context.Context, batch WatchBatch) error {
				calls <- batch
				return nil
			}, backend, 8, 1_000)
			require.NoError(t, err)
			watcher.Start()
			t.Cleanup(watcher.Stop)
			backend.sendBackendEvent(t, backendEvent{Op: backendOpFullSync, Reasons: tc.reasons})
			assert.Equal(t, WatchBatch{FullSync: true, LostEvents: true, Reasons: tc.wantReasons}, receiveWatchBatch(t, calls))
			var fullSyncLogs []string
			for line := range strings.SplitSeq(logs.take(), "\n") {
				if strings.HasPrefix(line, "watcher: authoritative full sync requested") {
					fullSyncLogs = append(fullSyncLogs, line)
				}
			}
			assert.Equal(t, []string{
				"watcher: authoritative full sync requested (pending overflows=0 lost_events=true reasons=" + tc.wantLabels + ")",
			}, fullSyncLogs)
		})
	}
}

func TestWatchReasonsSurviveOverflowAndNativeHandoff(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		entries    int
		bytes      int
		wantReason WatchSyncReasons
	}{
		{name: "entries", entries: 1, bytes: 1000, wantReason: watchReasonPendingEntries},
		{name: "bytes", entries: 8, bytes: len("/one"), wantReason: watchReasonPendingBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sink := newWatchEventSink(tc.entries, tc.bytes)
			sink.Add(backendEvent{Path: "/one", Op: backendOpWrite})
			sink.Add(backendEvent{Path: "/two", Op: backendOpWrite})
			sink.RetainAuthoritative(backendLifecycleToken{}, watchReasonNativeRecovery)
			batch, ok := sink.Take(nil)
			require.True(t, ok)
			assert.Equal(t, WatchBatch{
				FullSync: true, LostEvents: true, Reasons: tc.wantReason | watchReasonNativeRecovery,
			}, batch)
			assert.Equal(t, uint32(1), sink.overflows.Load())
			sink.Add(backendEvent{Path: "/new", Op: backendOpWrite})
			batch, ok = sink.Take(nil)
			require.True(t, ok)
			assert.Equal(t, WatchBatch{Paths: []string{"/new"}, Renames: []WatchRename{}, ReconcileRoots: []string{}}, batch)
		})
	}
}

func TestWatchAccumulatorMergesReasonsAfterFullPromotion(t *testing.T) {
	t.Parallel()
	accumulator := NewWatchBatchAccumulator(nil)
	accumulator.Add(WatchBatch{FullSync: true, LostEvents: true, Reasons: watchReasonFallbackStarted})
	accumulator.Add(WatchBatch{FullSync: true, LostEvents: true, Reasons: watchReasonNativeRecovery})
	batch, ok := accumulator.Take()
	require.True(t, ok)
	assert.Equal(t, WatchBatch{
		FullSync: true, LostEvents: true, Reasons: watchReasonFallbackStarted | watchReasonNativeRecovery,
	}, batch)
	accumulator.Add(WatchBatch{Paths: []string{"/sessions/new.jsonl"}})
	batch, ok = accumulator.Take()
	require.True(t, ok)
	assert.Equal(t, WatchBatch{Paths: []string{"/sessions/new.jsonl"}, Renames: []WatchRename{}, ReconcileRoots: []string{}}, batch)
}

func TestWatchReasonsSurviveNarrowedRetry(t *testing.T) {
	t.Parallel()
	backend := newFakeWatchBackend()
	calls := make(chan WatchBatch, 2)
	attempt := 0
	watcher, err := newWatcherWithBackend(0, 0, func(_ context.Context, batch WatchBatch) error {
		attempt++
		calls <- batch
		if attempt == 1 {
			return &watchBatchApplyError{
				cause: errors.New("retry this scope"),
				retry: WatchBatch{ReconcileRoots: []string{"/sessions"}, LostEvents: true},
			}
		}
		return nil
	}, backend, 8, 1_000)
	require.NoError(t, err)
	watcher.Start()
	t.Cleanup(watcher.Stop)
	backend.sendBackendEvent(t, backendEvent{Op: backendOpFullSync, Reasons: watchReasonNativeRecovery})
	assert.Equal(t, WatchBatch{FullSync: true, LostEvents: true, Reasons: watchReasonNativeRecovery}, receiveWatchBatch(t, calls))
	assert.Equal(t, WatchBatch{
		Paths: []string{}, Renames: []WatchRename{}, ReconcileRoots: []string{"/sessions"}, LostEvents: true,
		Reasons: watchReasonNativeRecovery | watchReasonCallbackRetry,
	}, receiveWatchBatch(t, calls))
}

func TestWatchRetryReasonsPreserveErrorIdentity(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("scope unavailable")
	original := &watchBatchApplyError{cause: sentinel, retry: WatchBatch{
		ReconcileRoots: []string{"/sessions"}, Reasons: watchReasonNativeRecovery,
	}}
	err := watchBatchErrorWithReasons(original, watchReasonCallbackRetry)
	require.ErrorIs(t, err, sentinel)
	retry, ok := callbackRetryBatch(err)
	require.True(t, ok)
	assert.Equal(t, WatchBatch{
		ReconcileRoots: []string{"/sessions"}, Reasons: watchReasonNativeRecovery | watchReasonCallbackRetry,
	}, retry)
	assert.Equal(t, WatchBatch{
		ReconcileRoots: []string{"/sessions"}, Reasons: watchReasonNativeRecovery,
	}, original.WatchRetryBatch())
}

func TestWatchRetryReasonsPreserveDeferOnlyClassification(t *testing.T) {
	t.Parallel()
	for _, deferOnly := range []bool{true, false} {
		original := &watchBatchApplyError{cause: errors.New("source deferred"), retry: WatchBatch{
			ReconcileRoots: []string{"/sessions"},
		}, deferOnly: deferOnly}
		err := watchBatchErrorWithReasons(original, watchReasonNativeRecovery)
		assert.Equal(t, deferOnly, watchBatchDeferOnlyError(err))
		retry, ok := callbackRetryBatch(err)
		require.True(t, ok)
		assert.Equal(t, watchReasonNativeRecovery, retry.Reasons)
	}
}

func TestWatchReasonLabelsAreStableAndBounded(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		reasons WatchSyncReasons
		want    string
	}{
		{0, "none"},
		{watchReasonNativeRecovery | watchReasonCallbackRetry, "native_recovery,callback_retry"},
		{watchReasonShallowStart, "shallow_start_failed"},
		{WatchSyncReasons(1 << 31), "unknown_reason"},
		{^WatchSyncReasons(0), "pending_entries,pending_path_bytes,backend_event_loss,fallback_buffer_overflow,fallback_started,native_recovery,stream_create_failed,stream_start_failed,native_events_dropped,root_lifecycle,callback_retry,ambiguous_rename,caller_request,shallow_start_failed,unknown_reason"},
	} {
		assert.Equal(t, tc.want, tc.reasons.String())
	}
}

var _ io.Writer = (*watcherLogBuffer)(nil)
