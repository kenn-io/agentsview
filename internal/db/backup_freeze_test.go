package db_test

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestFreezeForBackupHoldsWritesAndReadsUntilRelease(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "before", "project")

	release, err := d.FreezeForBackup(t.Context())
	require.NoError(t, err)
	t.Cleanup(release)
	wal, err := os.Stat(d.Path() + "-wal")
	require.NoError(t, err)
	assert.Zero(t, wal.Size(), "every committed write must be in the database file")

	wrote, read := make(chan error, 1), make(chan error, 1)
	go func() {
		wrote <- d.UpsertSession(t.Context(), db.Session{ID: "during", Project: "project", Machine: "m", Agent: "claude"})
	}()
	go func() {
		var n int
		read <- d.Reader().QueryRow(t.Context(), "SELECT count(*) FROM sessions").Scan(&n)
	}()
	//nolint:kennlint // deadlinetest: the timer shows that neither call returns while the freeze holds
	select {
	case <-wrote:
		require.FailNow(t, "a write finished during the freeze")
	case <-read:
		require.FailNow(t, "a read finished during the freeze")
	case <-time.After(100 * time.Millisecond):
	}

	release()
	require.NoError(t, <-wrote)
	require.NoError(t, <-read)
	again, err := d.FreezeForBackup(t.Context())
	require.NoError(t, err)
	again()
}

func TestFreezeForBackupGivesUpOnARunningReadAndServesAgain(t *testing.T) {
	db.ShortenBackupDrainForTest(t)
	d := coretest.Open(t)
	coretest.InsertSession(t, d, "first", "project")
	rows, err := d.Reader().Query(t.Context(), "SELECT id FROM sessions")
	require.NoError(t, err)
	t.Cleanup(func() { _ = rows.Close() })
	require.True(t, rows.Next())
	require.NoError(t, rows.Err())
	coretest.InsertSession(t, d, "second", "project")

	_, err = d.FreezeForBackup(t.Context())
	require.ErrorIs(t, err, db.ErrWALCheckpointBusy)

	coretest.InsertSession(t, d, "third", "project")
	var n int
	require.NoError(t, d.Reader().QueryRow(t.Context(), "SELECT count(*) FROM sessions").Scan(&n))
	assert.Equal(t, 3, n)
	require.NoError(t, rows.Close())
	release, err := d.FreezeForBackup(t.Context())
	require.NoError(t, err)
	release()
}
