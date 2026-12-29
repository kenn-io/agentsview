package db_test

import (
	"database/sql"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	*after = time.Hour
	require.NoError(t, daemon.RunDeferredStartupRepairs(ctx))
	assert.NotContains(t, output.String(), "archive writer")
	*after = 0
	require.NoError(t, daemon.RunDeferredMaintenance(ctx))
	for _, want := range []string{
		"step=idx_messages_reporting_hour", "step=idx_sessions_parent", "RunDeferredMaintenance",
		"step=backfill_tool_call_fields", "step=backfill_commit_links", "step=repair_token_coverage",
		"step=backfill_session_git_branch", "step=dedupe_dialogue",
	} {
		assert.Contains(t, output.String(), want)
	}
	output.Reset()
	require.NoError(t, daemon.Update(ctx, func(*sql.Tx) error { return nil }))
	assert.Contains(t, output.String(), "db.(*DB).Update:")
}

func TestNoticeWhileCallbacksHoldTheWriter(t *testing.T) {
	d := coretest.Open(t)
	synctest.Test(t, func(t *testing.T) {
		output := coretest.CaptureLog(t)
		err := db.RunDeferredWriterStepForTest(d, t.Context(), "startup_repair", func(*db.WriteHandle) error {
			time.Sleep(6 * time.Second)
			synctest.Wait()
			assert.Contains(t, output.String(), "archive writer still held after 5s: step=startup_repair")
			assert.Contains(t, output.String(), "runDeferredWriterStep")
			assert.NotContains(t, output.String(), "held for")
			return nil
		})
		require.NoError(t, err)
		assert.Contains(t, output.String(), "archive writer held for 6s")
	})
}

func TestLongestStepsThatHoldTheWriterAreNamed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output := coretest.CaptureLog(t)
		var d db.DB
		d.Mu.Lock()
		db.SetWriterStepForTest(&d.Mu, "build")
		time.Sleep(4 * time.Second)
		db.SetWriterStepForTest(&d.Mu, "optimize")
		time.Sleep(2 * time.Second)
		d.Mu.Unlock()
		assert.Contains(t, output.String(), "still held after 5s: step=optimize")
		assert.Contains(t, output.String(), "held for 6s: step=build")
	})
}

func TestLaterStepsThatHoldTheWriterAreLogged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output := coretest.CaptureLog(t)
		var d db.DB
		d.Mu.Lock()
		db.SetWriterStepForTest(&d.Mu, "build")
		time.Sleep(6 * time.Second)
		db.SetWriterStepForTest(&d.Mu, "optimize")
		time.Sleep(30 * time.Second)
		synctest.Wait()
		assert.Contains(t, output.String(), "still held after 5s: step=build")
		assert.Contains(t, output.String(), "still held after 35s: step=optimize")
		d.Mu.Unlock()
	})
}

func TestUnnamedStepsThatHoldTheWriter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		output := coretest.CaptureLog(t)
		var d db.DB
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
