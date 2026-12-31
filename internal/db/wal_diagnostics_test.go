package db_test

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestWALStallReportedWhileReaderHoldsSnapshot(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()

	reader := holdDiagnosticTransaction(t, d)

	var tracker db.WALStallTrackerForTest
	var reported []bool
	var stall db.WALStallForTest
	for attempt := range db.WALStallLogAttemptsForTest {
		coretest.InsertSession(t, d, fmt.Sprintf("pinned-%d", attempt), "proj")
		progress, err := d.CheckpointWALPassiveForTest(ctx)
		require.NoError(t, err)
		var ok bool
		stall, ok = tracker.Observe(progress)
		reported = append(reported, ok)
	}
	assert.Equal(t, []bool{false, false, true}, reported)
	assert.Equal(t, 3, stall.Attempts)
	assert.Positive(t, stall.UnmovedPages)
	assert.GreaterOrEqual(t, stall.LogPages, stall.UnmovedPages)

	require.NoError(t, reader.Rollback())

	progress, err := d.CheckpointWALPassiveForTest(ctx)
	require.NoError(t, err)
	assert.Zero(t, progress.UnmovedPages)
	_, ok := tracker.Observe(progress)
	assert.False(t, ok)
}

// A busy daemon always has a read in flight while writes land, so every
// checkpoint leaves the newest frames behind. When each read ends before the
// next checkpoint, the checkpoint keeps moving forward and no reader is
// holding the WAL.
func TestWALStallNotReportedWhileOverlappingReadsFinish(t *testing.T) {
	d := coretest.Open(t)
	ctx := t.Context()
	output := coretest.CaptureLog(t)

	var tracker db.WALStallTrackerForTest
	var diag db.WalDiagnostics
	previous := holdDiagnosticTransaction(t, d)
	var checkpointed []int
	for attempt := range db.WALStallLogAttemptsForTest + 2 {
		coretest.InsertSession(t, d, fmt.Sprintf("overlap-before-%d", attempt), "proj")
		next := holdDiagnosticTransaction(t, d)
		coretest.InsertSession(t, d, fmt.Sprintf("overlap-after-%d", attempt), "proj")
		require.NoError(t, previous.Rollback())
		previous = next

		progress, err := d.CheckpointWALPassiveForTest(ctx)
		require.NoError(t, err)
		require.Positive(t, progress.UnmovedPages,
			"the read that is still open must leave the newest frames behind")
		checkpointed = append(checkpointed, progress.CheckpointedPages)
		_, ok := tracker.Observe(progress)
		assert.False(t, ok, "attempt %d", attempt)

		d.WalMaintenanceTick(ctx, &diag)
	}
	assert.IsIncreasing(t, checkpointed)
	assert.NotContains(t, output.String(), "pages unmoved")
	assert.NotContains(t, output.String(), "sqlite wal goroutine dump")
}

// Between ticks the WAL can drain and start over. A new generation can stop
// at the same counts as the last one, but no read was open across both.
func TestWALStallNotReportedWhenWALStartsOverBetweenChecks(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()
	w := d.Writer()
	_, err := w.ExecContext(ctx, `CREATE TABLE wal_probe(id INTEGER PRIMARY KEY, v TEXT);
		INSERT INTO wal_probe(id, v) VALUES (1, '')`)
	require.NoError(t, err)
	update := func() {
		t.Helper()
		_, err := w.ExecContext(ctx,
			`UPDATE wal_probe SET v = hex(randomblob(64)) WHERE id = 1`)
		require.NoError(t, err)
	}
	drained, err := d.CheckpointWALPassiveForTest(ctx)
	require.NoError(t, err)
	require.Zero(t, drained.UnmovedPages)

	var tracker db.WALStallTrackerForTest
	var observed []db.WALProgressForTest
	for attempt := range db.WALStallLogAttemptsForTest + 1 {
		update() // The first write after a full drain starts the WAL over.
		reader := holdDiagnosticTransaction(t, d)
		update()
		progress, err := d.CheckpointWALPassiveForTest(ctx)
		require.NoError(t, err)
		observed = append(observed, progress)
		_, ok := tracker.Observe(progress)
		assert.False(t, ok, "attempt %d", attempt)

		require.NoError(t, reader.Rollback())
		drained, err := d.CheckpointWALPassiveForTest(ctx)
		require.NoError(t, err)
		require.Zero(t, drained.UnmovedPages)
	}
	generations := map[uint64]bool{}
	for _, progress := range observed {
		assert.Positive(t, progress.UnmovedPages)
		assert.Equal(t, observed[0].LogPages, progress.LogPages)
		assert.Equal(t, observed[0].CheckpointedPages, progress.CheckpointedPages)
		assert.NotZero(t, progress.Generation)
		generations[progress.Generation] = true
	}
	assert.Len(t, generations, len(observed))
}

// Named callers make the owner in the warning useful even after Query returns.
func holdDiagnosticTransaction(t *testing.T, d *db.DB) *sql.Tx {
	t.Helper()
	tx, err := d.Reader().BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	var n int
	require.NoError(t, tx.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM sessions").Scan(&n))
	t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func holdDiagnosticRows(t *testing.T, d *db.DB) *sql.Rows {
	t.Helper()
	rows, err := d.RawReader().QueryContext(t.Context(), "SELECT id FROM sessions")
	require.NoError(t, err)
	require.True(t, rows.Next())
	t.Cleanup(func() { _ = rows.Close() })
	return rows
}

func TestWALStallLogsOpenReadOwnersAndStacks(t *testing.T) {
	d := coretest.Open(t)
	reader := holdDiagnosticTransaction(t, d)
	output := coretest.CaptureLog(t)
	var diag db.WalDiagnostics
	for attempt := range db.WALStallLogAttemptsForTest {
		coretest.InsertSession(t, d, fmt.Sprintf("diagnostic-%d", attempt), "proj")
		d.WalMaintenanceTick(t.Context(), &diag)
	}
	text := output.String()
	assert.Contains(t, text, "pages unmoved after 3 consecutive attempts")
	assert.Contains(t, text, "sqlite open reads: 1")
	assert.Contains(t, text, "sqlite wal goroutine dump:\ngoroutine ")
	assert.Contains(t, text, "[running]:")
	assert.Equal(t, 1, strings.Count(text, "sqlite wal goroutine dump:"))

	for range 2 {
		d.WalMaintenanceTick(t.Context(), &diag)
	}
	text = output.String()
	assert.Equal(t, 3, strings.Count(text, "pages unmoved after"))
	assert.Equal(t, 3, strings.Count(text, "sqlite open reads: 1"))
	assert.Equal(t, 1, strings.Count(text, "sqlite wal goroutine dump:"))

	require.NoError(t, reader.Rollback())
	d.WalMaintenanceTick(t.Context(), &diag)

	holdDiagnosticTransaction(t, d)
	for attempt := range db.WALStallLogAttemptsForTest {
		coretest.InsertSession(t, d, fmt.Sprintf("diagnostic-again-%d", attempt), "proj")
		d.WalMaintenanceTick(t.Context(), &diag)
	}
	text = output.String()
	assert.Equal(t, 2, strings.Count(text, "sqlite wal goroutine dump:"))
}

func TestReadDiagnostics(t *testing.T) {
	for _, state := range []string{"rows", "commit", "rollback", "query error", "reopen", "exec"} {
		t.Run(state, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				d := coretest.Open(t)
				coretest.InsertSession(t, d, "before-read", "proj")
				output := coretest.CaptureLog(t)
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
					d.LogOpenReadsForTest()
					assert.Contains(t, output.String(), "sqlite open reads: 1")
					assert.Contains(t, output.String(), "age=3m0s owner=go.kenn.io/agentsview/internal/db_test."+owner+" (")
					require.NoError(t, finish())
				case "query error":
					var n int
					require.Error(t, d.Reader().QueryRowContext(t.Context(), "SELECT missing_column FROM sessions").Scan(&n))
				case "reopen":
					oldRows := holdDiagnosticRows(t, d)
					defer oldRows.Close()
					require.NoError(t, d.Reopen())
					newRows := holdDiagnosticRows(t, d)
					defer newRows.Close()
					d.LogOpenReadsForTest()
					assert.Contains(t, output.String(), "sqlite open reads: 2")
					require.NoError(t, oldRows.Err())
					require.NoError(t, newRows.Err())
					return
				case "exec":
					conn, err := d.Reader().Conn(t.Context())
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
					d.LogOpenReadsForTest()
					text := output.String()
					close(release)
					require.NoError(t, <-done)
					assert.Contains(t, text, "sqlite open reads: 1")
					assert.Contains(t, text, "owner=go.kenn.io/agentsview/internal/db_test.TestReadDiagnostics.")
				}
				output.Reset()
				d.LogOpenReadsForTest()
				assert.Contains(t, output.String(), "sqlite open reads: 0")
			})
		})
	}
}
