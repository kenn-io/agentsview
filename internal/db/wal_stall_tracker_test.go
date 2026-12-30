package db

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWALStallTrackerRestartsCountWhenCheckpointMoves(t *testing.T) {
	for _, tc := range []struct {
		name string
		next walCheckpointProgress
	}{
		{"checkpoint moved further", walCheckpointProgress{logPages: 60, checkpointedPages: 30}},
		{"WAL started over", walCheckpointProgress{logPages: 25, checkpointedPages: 10}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pinned := walCheckpointProgress{logPages: 40, checkpointedPages: 10}
			var tracker walStallTracker
			var reported []bool
			for _, progress := range []walCheckpointProgress{
				pinned, pinned, tc.next, tc.next, tc.next,
			} {
				_, ok := tracker.observe(progress)
				reported = append(reported, ok)
			}
			assert.Equal(t, []bool{false, false, false, false, true}, reported)
		})
	}
}

func TestWALStallTrackerRestartsCountAfterDrain(t *testing.T) {
	t.Parallel()
	pinned := walCheckpointProgress{logPages: 40, checkpointedPages: 10}
	drained := walCheckpointProgress{logPages: 40, checkpointedPages: 40}

	var tracker walStallTracker
	var reported []bool
	for _, progress := range []walCheckpointProgress{
		pinned, pinned, drained, pinned, pinned, pinned, pinned,
	} {
		_, ok := tracker.observe(progress)
		reported = append(reported, ok)
	}
	assert.Equal(t,
		[]bool{false, false, false, false, false, true, true}, reported)

	stall, ok := tracker.observe(pinned)
	require.True(t, ok)
	assert.Equal(t, walStall{attempts: 5, logPages: 40, unmovedPages: 30}, stall)
}

func TestWALCheckpointProgressOutsideWALModeHasNoUnmovedPages(t *testing.T) {
	t.Parallel()
	// SQLite reports -1 for both counts when the database is not in WAL mode.
	progress := walCheckpointProgress{logPages: -1, checkpointedPages: -1}
	assert.Zero(t, progress.unmovedPages())
}

func TestReaderPoolWaitDelta(t *testing.T) {
	tests := []struct {
		name       string
		previous   sql.DBStats
		current    sql.DBStats
		wantWaits  int64
		wantWaited time.Duration
	}{
		{
			name:       "no new waits",
			previous:   sql.DBStats{WaitCount: 7, WaitDuration: 3 * time.Second},
			current:    sql.DBStats{WaitCount: 7, WaitDuration: 3 * time.Second},
			wantWaits:  0,
			wantWaited: 0,
		},
		{
			name:       "waits since the previous snapshot",
			previous:   sql.DBStats{WaitCount: 7, WaitDuration: 3 * time.Second},
			current:    sql.DBStats{WaitCount: 12, WaitDuration: 45 * time.Second},
			wantWaits:  5,
			wantWaited: 42 * time.Second,
		},
		{
			name:       "reopened pool restarts its counters",
			previous:   sql.DBStats{WaitCount: 7, WaitDuration: 3 * time.Second},
			current:    sql.DBStats{WaitCount: 2, WaitDuration: time.Second},
			wantWaits:  2,
			wantWaited: time.Second,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			waits, waited := readerPoolWaitDelta(tt.previous, tt.current)
			assert.Equal(t, tt.wantWaits, waits)
			assert.Equal(t, tt.wantWaited, waited)
		})
	}
}
