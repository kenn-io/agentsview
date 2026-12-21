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
	const batchSize = 3
	ids := make([]string, batchSize+1)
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
	for _, count := range []int{batchSize, batchSize + 1} {
		recorder.reads.Store(0)
		revisions, err := d.sessionSourceRevisions(ctx, ids[:count], batchSize)
		require.NoError(t, err)
		assert.Len(t, revisions, count)
		for _, id := range ids[:count] {
			assert.Equal(t, want[id], revisions[id], id)
		}
		chunks := (count + batchSize - 1) / batchSize
		assert.Equal(t, int64(chunks+2), recorder.reads.Load(), "read archive and database identity once, and session revisions once per chunk")
	}
}

func BenchmarkSessionSourceRevisions(b *testing.B) {
	for _, count := range []int{3, sessionFingerprintBatchSize + 1} {
		b.Run(fmt.Sprintf("sessions-%d", count), func(b *testing.B) {
			d := testDB(b)
			ctx := b.Context()
			require.NoError(b, d.SetDatabaseIDForTest(ctx, "source-revisions-bench"))
			ids := make([]string, count)
			for i := range ids {
				ids[i] = fmt.Sprintf("source-%d", i)
				require.NoError(b, d.UpsertSession(ctx, Session{ID: ids[i], Project: "demo", Machine: defaultMachine, Agent: defaultAgent, MessageCount: 1}))
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				revisions, err := d.SessionSourceRevisions(ctx, ids)
				require.NoError(b, err)
				require.Len(b, revisions, count)
			}
		})
	}
}
