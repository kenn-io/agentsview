package db

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReaderLaneWaitDiagnostics(t *testing.T) {
	type waitCase struct {
		name          string
		cancel        bool
		wait          time.Duration
		wantLog       bool
		crossTick     bool
		checkDuration bool
	}
	type waitLane struct {
		name    string
		slots   int
		acquire func(*DB, context.Context) (func(), error)
		lane    func(*DB) *readerLane
		stats   func(*walDiagnostics) *sql.DBStats
		cases   []waitCase
	}
	lanes := []waitLane{
		{
			name:  "bulk read",
			slots: bulkReadSlots,
			acquire: func(d *DB, ctx context.Context) (func(), error) {
				return d.acquireBulkRead(ctx)
			},
			lane:  func(d *DB) *readerLane { return &d.bulkReads },
			stats: func(diag *walDiagnostics) *sql.DBStats { return &diag.bulkStats },
			cases: []waitCase{
				{"admitted wait", false, 2 * time.Second, true, false, true},
				{"canceled wait", true, 2 * time.Second, true, false, true},
				{"below threshold", true, 500 * time.Millisecond, false, false, true}, //nolint:kennlint // deadlinetest: the case advances only the synctest clock to check absence of a wait diagnostic
				{"admitted wait crosses tick", false, 2 * time.Second, true, true, true},
				{"canceled wait crosses tick", true, 2 * time.Second, true, true, true},
			},
		},
		{
			name:  "content scan",
			slots: contentScanSlots,
			acquire: func(d *DB, ctx context.Context) (func(), error) {
				return d.acquireContentScanLane(ctx)
			},
			lane:  func(d *DB) *readerLane { return &d.contentScans },
			stats: func(diag *walDiagnostics) *sql.DBStats { return &diag.contentStats },
			cases: []waitCase{
				{"admitted wait", false, 2 * time.Second, true, false, false},
				{"canceled wait", true, 2 * time.Second, true, false, false},
			},
		},
	}
	for _, lane := range lanes {
		for _, tc := range lane.cases {
			t.Run(lane.name+"/"+tc.name, func(t *testing.T) {
				d := testDB(t)
				var output bytes.Buffer
				previous := log.Writer()
				log.SetOutput(&output)
				defer log.SetOutput(previous)
				var diag walDiagnostics
				synctest.Test(t, func(t *testing.T) {
					var releases []func()
					for range lane.slots {
						release, err := lane.acquire(d, t.Context())
						require.NoError(t, err)
						releases = append(releases, release)
					}
					defer func() {
						for _, release := range releases {
							release()
						}
					}()
					ctx, cancel := context.WithCancel(WithContentScanBudget(t.Context()))
					defer cancel()
					done := make(chan error, 1)
					go func() {
						release, err := lane.acquire(d, ctx)
						if release != nil {
							release()
						}
						done <- err
					}()
					synctest.Wait()
					time.Sleep(tc.wait)
					if tc.crossTick {
						d.walMaintenanceTick(t.Context(), &diag)
						stats := lane.stats(&diag)
						assert.Zero(t, stats.WaitCount)
						assert.Zero(t, stats.WaitDuration)
						assert.NotContains(t, output.String(), lane.name+" slots")
						output.Reset()
					}
					if tc.cancel {
						cancel()
						require.ErrorIs(t, <-done, context.Canceled)
					} else {
						releases[0]()
						releases = releases[1:]
						require.NoError(t, <-done)
					}
					assert.Equal(t, tc.wait, ContentScanWait(ctx))
					activeLane := lane.lane(d)
					activeLane.waitMu.Lock()
					waitCount, waitDuration := activeLane.waitCount, activeLane.waitDuration
					activeLane.waitMu.Unlock()
					assert.EqualValues(t, 1, waitCount)
					if tc.checkDuration {
						assert.Equal(t, tc.wait, waitDuration)
					}
				})
				d.walMaintenanceTick(t.Context(), &diag)
				slotDescription := fmt.Sprintf("one of %d %s slots", lane.slots, lane.name)
				if tc.wantLog {
					assert.Contains(t, output.String(), "sqlite reader pool: 1 requests waited")
					assert.Contains(t, output.String(), slotDescription)
					if tc.checkDuration {
						assert.Contains(t, output.String(), tc.wait.Round(time.Millisecond).String())
					}
				} else {
					assert.NotContains(t, output.String(), slotDescription)
				}
				if lane.name == "bulk read" {
					output.Reset()
					d.walMaintenanceTick(t.Context(), &diag)
					assert.NotContains(t, output.String(), slotDescription)
				}
			})
		}
	}
}

func TestFTSLaneContentScanWait(t *testing.T) {
	d := testDB(t)
	synctest.Test(t, func(t *testing.T) {
		var releases []func()
		for range ftsSearchSlots {
			release, err := d.acquireFTSLane(t.Context())
			require.NoError(t, err)
			releases = append(releases, release)
		}
		defer func() {
			for _, release := range releases {
				release()
			}
		}()
		ctx := WithContentScanBudget(t.Context())
		done := make(chan error, 1)
		go func() {
			release, err := d.acquireFTSLane(ctx)
			if release != nil {
				release()
			}
			done <- err
		}()
		synctest.Wait()
		time.Sleep(2 * time.Second)
		releases[0]()
		releases = releases[1:]
		require.NoError(t, <-done)
		assert.Equal(t, 2*time.Second, ContentScanWait(ctx))
	})
}

func TestWALStallReportedWhileReaderHoldsSnapshot(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	reader := holdDiagnosticTransaction(t, d)

	var tracker walStallTracker
	var reported []bool
	var stall walStall
	for attempt := range walStallLogAttempts {
		insertSession(t, d, fmt.Sprintf("pinned-%d", attempt), "proj")
		progress, err := d.checkpointWALPassive(ctx)
		require.NoError(t, err)
		var ok bool
		stall, ok = tracker.observe(progress)
		reported = append(reported, ok)
	}
	assert.Equal(t, []bool{false, false, true}, reported)
	assert.Equal(t, 3, stall.attempts)
	assert.Positive(t, stall.unmovedPages)
	assert.GreaterOrEqual(t, stall.logPages, stall.unmovedPages)

	require.NoError(t, reader.Rollback())

	progress, err := d.checkpointWALPassive(ctx)
	require.NoError(t, err)
	assert.Zero(t, progress.unmovedPages())
	_, ok := tracker.observe(progress)
	assert.False(t, ok)
}

// A busy daemon always has a read in flight while writes land, so every
// checkpoint leaves the newest frames behind. When each read ends before the
// next checkpoint, the checkpoint keeps moving forward and no reader is
// holding the WAL.
func TestWALStallNotReportedWhileOverlappingReadsFinish(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	output := captureLog(t)

	var tracker walStallTracker
	var diag walDiagnostics
	previous := holdDiagnosticTransaction(t, d)
	var checkpointed []int
	for attempt := range walStallLogAttempts + 2 {
		insertSession(t, d, fmt.Sprintf("overlap-before-%d", attempt), "proj")
		next := holdDiagnosticTransaction(t, d)
		insertSession(t, d, fmt.Sprintf("overlap-after-%d", attempt), "proj")
		require.NoError(t, previous.Rollback())
		previous = next

		progress, err := d.checkpointWALPassive(ctx)
		require.NoError(t, err)
		require.Positive(t, progress.unmovedPages(),
			"the read that is still open must leave the newest frames behind")
		checkpointed = append(checkpointed, progress.checkpointedPages)
		_, ok := tracker.observe(progress)
		assert.False(t, ok, "attempt %d", attempt)

		d.walMaintenanceTick(ctx, &diag)
	}
	assert.IsIncreasing(t, checkpointed)
	assert.NotContains(t, output.String(), "pages unmoved")
	assert.NotContains(t, output.String(), "sqlite wal goroutine dump")
}

// Between ticks the WAL can drain and start over. A new generation can stop
// at the same counts as the last one, but no read was open across both.
func TestWALStallNotReportedWhenWALStartsOverBetweenChecks(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	w := d.getWriter()
	_, err := w.ExecContext(ctx, `CREATE TABLE wal_probe(id INTEGER PRIMARY KEY, v TEXT);
		INSERT INTO wal_probe(id, v) VALUES (1, '')`)
	require.NoError(t, err)
	update := func() {
		t.Helper()
		_, err := w.ExecContext(ctx,
			`UPDATE wal_probe SET v = hex(randomblob(64)) WHERE id = 1`)
		require.NoError(t, err)
	}
	drained, err := d.checkpointWALPassive(ctx)
	require.NoError(t, err)
	require.Zero(t, drained.unmovedPages())

	var tracker walStallTracker
	var observed []walCheckpointProgress
	for attempt := range walStallLogAttempts + 1 {
		update() // The first write after a full drain starts the WAL over.
		reader := holdDiagnosticTransaction(t, d)
		update()
		progress, err := d.checkpointWALPassive(ctx)
		require.NoError(t, err)
		observed = append(observed, progress)
		_, ok := tracker.observe(progress)
		assert.False(t, ok, "attempt %d", attempt)

		require.NoError(t, reader.Rollback())
		drained, err := d.checkpointWALPassive(ctx)
		require.NoError(t, err)
		require.Zero(t, drained.unmovedPages())
	}
	generations := map[uint64]bool{}
	for _, progress := range observed {
		assert.Positive(t, progress.unmovedPages())
		assert.Equal(t, observed[0].logPages, progress.logPages)
		assert.Equal(t, observed[0].checkpointedPages, progress.checkpointedPages)
		assert.NotZero(t, progress.generation)
		generations[progress.generation] = true
	}
	assert.Len(t, generations, len(observed))
}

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

// Named callers make the owner in the warning useful even after Query returns.
func holdDiagnosticTransaction(t *testing.T, d *DB) *sql.Tx {
	t.Helper()
	tx, err := d.getReader().BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	var n int
	require.NoError(t, tx.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM sessions").Scan(&n))
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func holdDiagnosticRows(t *testing.T, d *DB) *sql.Rows {
	t.Helper()
	rows, err := d.rawReader().QueryContext(t.Context(), "SELECT id FROM sessions")
	require.NoError(t, err)
	require.True(t, rows.Next())
	t.Cleanup(func() { _ = rows.Close() })
	return rows
}

func TestWALStallLogsOpenReadOwnersAndStacks(t *testing.T) {
	d := testDB(t)
	reader := holdDiagnosticTransaction(t, d)
	output := captureLog(t)
	var diag walDiagnostics
	for attempt := range walStallLogAttempts {
		insertSession(t, d, fmt.Sprintf("diagnostic-%d", attempt), "proj")
		d.walMaintenanceTick(t.Context(), &diag)
	}
	text := output.String()
	assert.Contains(t, text, "pages unmoved after 3 consecutive attempts")
	assert.Contains(t, text, "sqlite open reads: 1")
	assert.Contains(t, text, "sqlite wal goroutine dump:\ngoroutine ")
	assert.Contains(t, text, "[running]:")
	assert.Equal(t, 1, strings.Count(text, "sqlite wal goroutine dump:"))

	for range 2 {
		d.walMaintenanceTick(t.Context(), &diag)
	}
	text = output.String()
	assert.Equal(t, 3, strings.Count(text, "pages unmoved after"))
	assert.Equal(t, 3, strings.Count(text, "sqlite open reads: 1"))
	assert.Equal(t, 1, strings.Count(text, "sqlite wal goroutine dump:"))

	require.NoError(t, reader.Rollback())
	d.walMaintenanceTick(t.Context(), &diag)

	holdDiagnosticTransaction(t, d)
	for attempt := range walStallLogAttempts {
		insertSession(t, d, fmt.Sprintf("diagnostic-again-%d", attempt), "proj")
		d.walMaintenanceTick(t.Context(), &diag)
	}
	text = output.String()
	assert.Equal(t, 2, strings.Count(text, "sqlite wal goroutine dump:"))
}

func TestReadDiagnostics(t *testing.T) {
	for _, state := range []string{"rows", "commit", "rollback", "query error", "reopen", "exec"} {
		t.Run(state, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := testDB(t)
				insertSession(t, d, "before-read", "proj")
				output := captureLog(t)
				switch state {
				case "commit", "rollback", "rows":
					var finish func() error
					owner := "holdDiagnosticTransaction"
					switch state {
					case "rows":
						rows := holdDiagnosticRows(t, d)
						defer rows.Close()
						require.NoError(t, rows.Err())
						finish, owner = rows.Close, "holdDiagnosticRows"
					default:
						tx := holdDiagnosticTransaction(t, d)
						finish = tx.Rollback
						if state == "commit" {
							finish = tx.Commit
						}
					}
					defer func() { _ = finish() }()
					time.Sleep(3 * time.Minute)
					d.reads.logOpenReads()
					assert.Contains(t, output.String(), "sqlite open reads: 1")
					assert.Contains(t, output.String(), "age=3m0s owner=go.kenn.io/agentsview/internal/db."+owner+" (")
					require.NoError(t, finish())
				case "query error":
					var n int
					require.Error(t, d.getReader().QueryRowContext(t.Context(), "SELECT missing_column FROM sessions").Scan(&n))
				case "reopen":
					oldRows := holdDiagnosticRows(t, d)
					defer oldRows.Close()
					require.NoError(t, d.Reopen())
					newRows := holdDiagnosticRows(t, d)
					defer newRows.Close()
					d.reads.logOpenReads()
					assert.Contains(t, output.String(), "sqlite open reads: 2")
					require.NoError(t, oldRows.Err())
					require.NoError(t, newRows.Err())
					return
				case "exec":
					conn, err := d.getReader().Conn(t.Context())
					require.NoError(t, err)
					defer conn.Close()
					entered, release := make(chan struct{}), make(chan struct{})
					require.NoError(t, conn.Raw(func(raw any) error {
						return raw.(interface{ RegisterFunc(string, any, bool) error }).RegisterFunc("wait_for_diagnostics", func() int {
							close(entered)
							<-release
							return 1
						}, false)
					}))
					done := make(chan error, 1)
					go func() {
						_, err := conn.ExecContext(t.Context(), "SELECT wait_for_diagnostics()")
						done <- err
					}()
					<-entered
					d.reads.logOpenReads()
					text := output.String()
					close(release)
					require.NoError(t, <-done)
					assert.Contains(t, text, "sqlite open reads: 1")
					assert.Contains(t, text, "owner=go.kenn.io/agentsview/internal/db.TestReadDiagnostics.")
				}
				output.Reset()
				d.reads.logOpenReads()
				assert.Contains(t, output.String(), "sqlite open reads: 0")
			})
		})
	}
}
