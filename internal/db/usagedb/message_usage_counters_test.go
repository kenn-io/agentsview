package usagedb

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestUsageCounterFillYieldsToUsage(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		d := testDB(t)
		coretest.InsertSession(t, d.DB, "s", "proj")
		m := coretest.AsstMsg("s", 0, "reply")
		m.Model = "claude-sonnet-4-20250514"
		m.TokenUsage = jsontext.Value(`{"output_tokens":7}`)
		coretest.InsertMessages(t, d.DB, m)
		_, err := d.Writer().Exec(t.Context(), `UPDATE messages SET usage_output_tokens=0; INSERT INTO stats(key, value) VALUES('usage_counter_fill_cursor', 0)`)
		require.NoError(t, err)
		require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error { return db.SetUsageCounterFillVersion(t.Context(), tx, true) }))
		started, release := make(chan struct{}, 1), make(chan struct{})
		d.SetUsageWindowPrepareForTest(func(ctx context.Context) {
			select {
			case started <- struct{}{}:
			default:
			}
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
		// Start the Usage read while the counter fill is waiting for a save.
		endSave := d.HoldSearchRepair()
		repairDone := make(chan error, 1)
		go func() { repairDone <- d.RepairMessageFTS(t.Context()) }()
		synctest.Wait()
		usageDone := make(chan error, 1)
		go func() { _, err := d.GetDailyUsageUncached(t.Context(), UsageFilter{}); usageDone <- err }()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			endSave()
			close(release)
			require.FailNow(t, "usage did not start")
		}
		endSave()
		synctest.Wait()
		var repairErr error
		finished := false
		select {
		case repairErr = <-repairDone:
			finished = true
		default:
		}
		assert.False(t, finished, "counter fill ran during a Usage rollup")
		close(release)
		select {
		case err := <-usageDone:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "usage did not finish")
		}
		if !finished {
			select {
			case repairErr = <-repairDone:
			case <-time.After(5 * time.Second):
				require.FailNow(t, "counter fill did not resume")
			}
		}
		require.NoError(t, repairErr)
		assert.Equal(t, []coretest.StoredUsageCounters{{OutputTokens: 7}}, coretest.ReadStoredUsageCounters(t, d.DB, "s"))
	})
}

func TestUsageCounterFillYieldsToDailyUsageAssembly(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "s", "proj")
	m := coretest.AsstMsg("s", 0, "reply")
	m.Model = "claude-sonnet-4-20250514"
	m.TokenUsage = jsontext.Value(`{"output_tokens":7}`)
	coretest.InsertMessages(t, d.DB, m)
	_, err := d.Writer().Exec(t.Context(), `UPDATE messages SET usage_output_tokens=0; INSERT INTO stats(key, value) VALUES('usage_counter_fill_cursor', 0)`)
	require.NoError(t, err)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error { return db.SetUsageCounterFillVersion(t.Context(), tx, true) }))
	started, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	var armed atomic.Bool
	d.UsageCache.usageWindowObserver.afterRead = func(bool) { armed.Store(true) }
	d.RawReader().SetMaxOpenConns(2)
	conn1, err := d.RawReader().Conn(t.Context())
	require.NoError(t, err)
	conn2, err := d.RawReader().Conn(t.Context())
	require.NoError(t, err)
	for _, conn := range []*sql.Conn{conn1, conn2} {
		require.NoError(t, conn.Raw(func(raw any) error {
			raw.(interface {
				RegisterAuthorizer(func(int, string, string, string) int)
			}).RegisterAuthorizer(func(op int, table, _, _ string) int {
				if op == sqlite3.SQLITE_READ && table == "project_identity_observations" && armed.CompareAndSwap(true, false) {
					close(started)
					<-release
				}
				return sqlite3.SQLITE_OK
			})
			return nil
		}))
		require.NoError(t, conn.Close())
	}
	usageDone := make(chan error, 1)
	go func() { _, err := d.GetDailyUsage(t.Context(), UsageFilter{}); usageDone <- err }()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		require.FailNow(t, "usage did not reach result assembly")
	}
	repairDone := make(chan error, 1)
	go func() { repairDone <- d.RepairMessageFTS(t.Context()) }()
	var repairErr error
	finished := false
	select {
	case repairErr = <-repairDone:
		finished = true
	case <-time.After(250 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check; the held usage read keeps the fill waiting
	}
	assert.False(t, finished, "counter fill ran during daily usage assembly")
	unblock()
	select {
	case err := <-usageDone:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		require.FailNow(t, "usage did not finish")
	}
	if !finished {
		select {
		case repairErr = <-repairDone:
		case <-time.After(10 * time.Second):
			require.FailNow(t, "counter fill did not resume")
		}
	}
	require.NoError(t, repairErr)
	assert.Equal(t, []coretest.StoredUsageCounters{{OutputTokens: 7}}, coretest.ReadStoredUsageCounters(t, d.DB, "s"))
}
