package db_test

import (
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestMaintenanceStepsThatHoldTheWriter(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	d := coretest.OpenAt(t, path)
	require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "a", Project: "p", Machine: "m", Agent: "claude"}))
	_, err := d.Writer().ExecContext(ctx, `DELETE FROM stats WHERE key = ?`, db.DeferredMaintenanceStatsKeyForTest)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	daemon := coretest.OpenDaemonArchive(t, path)

	after := db.WriterHoldLogAfterForTest
	previous := *after
	t.Cleanup(func() { *after = previous })
	output := coretest.CaptureLog(t)
	*after = 0
	require.NoError(t, daemon.RunDeferredMaintenance(ctx))
	assert.Contains(t, output.String(), "step=idx_messages_reporting_hour")
	assert.Contains(t, output.String(), "step=idx_sessions_parent")
	assert.Contains(t, output.String(), "RunDeferredMaintenance")
}

func TestSearchRepairWriterStep(t *testing.T) {
	d := coretest.Open(t)
	require.NoError(t, d.DropFTS(t.Context()))
	d.MessageFTSRepairPending.Store(true)
	after := db.WriterHoldLogAfterForTest
	previous := *after
	t.Cleanup(func() { *after = previous })
	output := coretest.CaptureLog(t)
	*after = 0
	require.NoError(t, d.RepairMessageFTS(t.Context()))
	assert.Contains(t, output.String(), "step=message_fts ")
}

func TestOpenWriterStep(t *testing.T) {
	after := db.WriterHoldLogAfterForTest
	previous := *after
	t.Cleanup(func() { *after = previous })
	output := coretest.CaptureLog(t)
	*after = 0
	var steps []string
	d, err := db.OpenWithProgress(t.Context(), filepath.Join(t.TempDir(), "sessions.db"), config.ArchiveContentFull, func(p db.OpenProgress) {
		steps = append(steps, p.Detail)
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	assert.Subset(t, steps, []string{"Installing the secret scan index and database triggers", "Updating database indexes and triggers"})
	assert.Regexp(t, `archive writer held for .*: step=.+ callers=db\.\(\*DB\)\.init:`, output.String())
}

func TestWriterHoldDiagnostics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output := coretest.CaptureLog(t)
		var d db.DB
		d.Mu.Lock()
		time.Sleep(4 * time.Second)
		d.Mu.Unlock()
		assert.NotContains(t, output.String(), "archive writer")

		d.Mu.Lock()
		db.SetWriterStepForTest(&d.Mu, "build")
		time.Sleep(20 * time.Second)
		db.SetWriterStepForTest(&d.Mu, "optimize")
		time.Sleep(16 * time.Second)
		synctest.Wait()
		assert.Contains(t, output.String(), "still held after 5s: step=build")
		assert.Contains(t, output.String(), "still held after 35s: step=optimize")
		assert.NotContains(t, output.String(), "held for")
		d.Mu.Unlock()
		assert.Contains(t, output.String(), "held for 36s: step=build step_time=20s")

		output.Reset()
		d.Mu.Lock()
		time.Sleep(3 * time.Second)
		db.SetWriterStepForTest(&d.Mu, "optimize")
		time.Sleep(4 * time.Second)
		db.SetWriterStepForTest(&d.Mu, "")
		time.Sleep(3 * time.Second)
		d.Mu.Unlock()
		assert.Contains(t, output.String(), "held for 10s: callers=")
	})
}
