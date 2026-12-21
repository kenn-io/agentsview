//go:build fts5

package db

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSessionSourceRevisionBatchQueryCost(t *testing.T) {
	d := testSessionExportDB(t)
	ctx := t.Context()
	ids := make([]string, sessionFingerprintBatchSize+1)
	want := make(map[string]string, len(ids))
	for i := range ids {
		ids[i] = fmt.Sprintf("source-%d", i)
		insertExportSession(t, d, Session{ID: ids[i], Project: "demo"})
		revision, found, err := d.SessionSourceRevision(ctx, ids[i])
		require.NoError(t, err)
		require.True(t, found)
		want[ids[i]] = revision
	}
	original := d.reader.Load()
	recorder := &readinessConnector{
		dsn:   makeDSN(d.path, false),
		match: func(string, []driver.NamedValue) bool { return true },
	}
	reader := sql.OpenDB(recorder)
	reader.SetMaxOpenConns(1)
	d.reader.Store(reader)
	t.Cleanup(func() {
		d.reader.Store(original)
		require.NoError(t, reader.Close())
	})
	for _, count := range []int{3, sessionFingerprintBatchSize + 1} {
		recorder.reads.Store(0)
		revisions, err := d.SessionSourceRevisions(ctx, ids[:count])
		require.NoError(t, err)
		assert.Len(t, revisions, count)
		for _, id := range ids[:count] {
			assert.Equal(t, want[id], revisions[id], id)
		}
		chunks := (count + sessionFingerprintBatchSize - 1) / sessionFingerprintBatchSize
		assert.LessOrEqual(t, recorder.reads.Load(), int64(chunks+2), "read archive and database identity once, and session revisions once per chunk")
	}
}
