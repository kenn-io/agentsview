package db_test

import (
	"database/sql"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

type countedRows struct {
	steps *atomic.Int64
	count int64
}

func (a *countedRows) Step()       { a.steps.Add(1); a.count++ }
func (a *countedRows) Done() int64 { return a.count }

func TestToolSubstringSelectivityBoundsSizing(t *testing.T) {
	d := coretest.Open(t)
	ctx := t.Context()
	coretest.SeedSearchSession(t, d, "s", "project", [][2]string{{"assistant", "running"}})
	_, err := d.Writer().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<100)
 INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json,result_content)
 SELECT m.id,m.session_id,'Read','Read',CASE WHEN i=1 THEN 'needle' WHEN i<=6 THEN 'review agent' ELSE 'other' END,CASE WHEN i=1 THEN 'needle' ELSE 'other' END FROM messages m,n WHERE m.session_id='s'`)
	require.NoError(t, err)
	_, err = d.Writer().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<100)
 INSERT INTO tool_result_events(session_id,tool_call_message_ordinal,tool_use_id,source,status,content,content_length,event_index)
 SELECT 's',0,'','stdout','success',CASE WHEN i=1 THEN 'needle' ELSE 'other' END,6,i FROM n`)
	require.NoError(t, err)
	reader := d.RawReader()
	reader.SetMaxOpenConns(1)
	conn, err := reader.Conn(ctx)
	require.NoError(t, err)
	var steps atomic.Int64
	require.NoError(t, conn.Raw(func(raw any) error {
		return raw.(*db.DiagnosticReaderConn).RegisterAggregator("count", func() *countedRows { return &countedRows{steps: &steps} }, true)
	}))
	require.NoError(t, conn.Close())
	for _, source := range []string{"tool_input", "tool_result"} {
		steps.Store(0)
		f := db.ContentSearchFilter{Pattern: "needle", Sources: []string{source}}
		candidates, err := coretest.TestSubstringCandidates(t, d, ctx, f, []string{f.Pattern})
		require.NoError(t, err)
		if source == "tool_input" {
			require.NotEmpty(t, candidates.ToolInput.SQL)
			assert.LessOrEqual(t, steps.Load(), int64(5))
		} else {
			require.NotEmpty(t, candidates.ToolResult.SQL)
			require.NotEmpty(t, candidates.ToolEvent.SQL)
			assert.LessOrEqual(t, steps.Load(), int64(10))
		}
	}
	steps.Store(0)
	f := db.ContentSearchFilter{Pattern: "review agent", Sources: []string{"tool_input"}}
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	candidates, err := d.SubstringCandidates(ctx, snapshot.Tx, f, [][]string{{f.Pattern}}, 2, 64, 4)
	require.NoError(t, err)
	require.NotEmpty(t, candidates.ToolInput.SQL)
	// Sizing must inspect much less than the 100-row scope.
	require.Less(t, steps.Load(), int64(50))
	require.NoError(t, snapshot.Close())
}

func TestToolSubstringGrowthRespectsKnownScope(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()
	coretest.SeedSearchSession(t, d, "local", "local", [][2]string{{"assistant", "running"}})
	coretest.SeedSearchSession(t, d, "remote", "remote", [][2]string{{"assistant", "running"}})
	_, err := d.Writer().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<30)
INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json,result_content)
SELECT m.id,m.session_id,'Read','Read',CASE WHEN m.session_id='local' AND i<=6 THEN 'needle' ELSE 'other' END,CASE WHEN m.session_id='remote' OR i<=5 THEN 'needle' ELSE 'other' END FROM messages m,n WHERE m.session_id='remote' OR i<=20`)
	require.NoError(t, err)
	f := db.ContentSearchFilter{Pattern: "needle", Project: "local", Sources: []string{"tool_input", "tool_result"}, Limit: 2}
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()
	_, err = d.SubstringCandidates(ctx, snapshot.Tx, f, [][]string{{f.Pattern}}, 2, 64, 4)
	require.NoError(t, err)
	var cached int
	require.NoError(t, snapshot.Tx.QueryRowContext(ctx, "SELECT count(*) FROM content_sub_cands_tr").Scan(&cached))
	require.Equal(t, 6, cached)
}

func TestToolSubstringGrowthCountsScopeBeforeFill(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()
	coretest.SeedSearchSession(t, d, "local", "local", [][2]string{{"assistant", "running"}})
	coretest.SeedSearchSession(t, d, "remote", "remote", [][2]string{{"assistant", "running"}})
	_, err := d.Writer().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<20)
INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
SELECT m.id,m.session_id,'Read','Read',CASE WHEN m.session_id='remote' OR i<=2 THEN 'needle' ELSE 'other' END FROM messages m,n WHERE m.session_id='remote' OR i<=10`)
	require.NoError(t, err)
	f := db.ContentSearchFilter{Pattern: "needle", Project: "local", Sources: []string{"tool_input"}, Limit: 1}
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()
	_, err = d.SubstringCandidates(ctx, snapshot.Tx, f, [][]string{{f.Pattern}}, 1, 64, 1)
	require.NoError(t, err)
	var cached int
	require.NoError(t, snapshot.Tx.QueryRowContext(ctx, "SELECT count(*) FROM content_sub_cands_ti").Scan(&cached))
	require.Equal(t, 3, cached)
}

func TestToolSubstringSelectivityThreshold(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rows       int
		wantInput  bool
		wantResult bool
	}{
		{"below quarter", 3, false, false},
		{"at quarter", 4, true, false},
		{"below quarter for two matches", 7, true, false},
		{"at quarter for two matches", 8, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := coretest.Open(t)
			ctx := t.Context()
			coretest.SeedSearchSession(t, d, "s", "project", [][2]string{{"assistant", "running"}})
			_, err := d.Writer().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json,result_content)
 SELECT m.id,m.session_id,'Read','Read',CASE WHEN i=1 THEN 'needle' ELSE 'other' END,CASE WHEN i<=2 THEN 'needle' ELSE 'other' END FROM messages m,n WHERE m.session_id='s'`, tc.rows)
			require.NoError(t, err)
			f := db.ContentSearchFilter{Pattern: "needle", Sources: []string{"tool_input", "tool_result"}}
			candidates, err := coretest.TestSubstringCandidates(t, d, ctx, f, []string{f.Pattern})
			require.NoError(t, err)
			assert.Equal(t, tc.wantInput, candidates.ToolInput.SQL != "")
			assert.Equal(t, tc.wantResult, candidates.ToolResult.SQL != "")
		})
	}
}

func TestSubstringIndexQueryReachesLaterLiterals(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	common := "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	coretest.InsertSession(t, d, "suffix", "proj", func(s *db.Session) { s.MessageCount = 8; s.UserMessageCount = 4 })
	for i := range 8 {
		body := common
		if i == 3 {
			body += " rare-needle"
		}
		coretest.InsertMessages(t, d, coretest.AsstMsg("suffix", i, body))
	}
	literals := []string{common, "rare-needle"}
	query, ok := db.SubstringIndexQuery(literals...)
	require.True(t, ok)
	assert.Contains(t, query, `"rar"`)
	candidates, err := coretest.TestSubstringCandidates(t, d, t.Context(), db.ContentSearchFilter{Sources: []string{"messages"}}, literals)
	require.NoError(t, err)
	require.NotEmpty(t, candidates.Message.SQL)
	query, ok = db.SubstringIndexQuery(strings.Repeat("0", 40) + "needle")
	require.True(t, ok)
	assert.Contains(t, query, `"nee"`)
}

func TestToolSubstringBuildBatchBounds(t *testing.T) {
	t.Run("large row", func(t *testing.T) {
		t.Cleanup(db.SetToolSubstringLargeBatchBytesForTest(1 << 20))

		d := coretest.Open(t)
		ctx := t.Context()
		coretest.SeedSearchSession(t, d, "s", "proj", [][2]string{{"assistant", "running"}})
		_, err := d.Writer().ExecContext(ctx, `INSERT INTO tool_calls(message_id, session_id, tool_name, category, input_json)
	 SELECT id, session_id, 'Read', 'Read', ? FROM messages WHERE session_id='s'`, "small")
		require.NoError(t, err)
		_, err = d.Writer().ExecContext(ctx, `INSERT INTO tool_calls(message_id, session_id, tool_name, category, input_json)
	 SELECT id, session_id, 'Read', 'Read', ? FROM messages WHERE session_id='s'`, strings.Repeat("x", (1<<20)+1))
		require.NoError(t, err)
		coretest.DropToolSubstringIndexForTest(t, d)
		pending, err := db.PrepareToolSubstringIndex(ctx, d.Writer())
		require.NoError(t, err)
		require.True(t, pending)
		done, err := db.BuildToolSubstringBatch(ctx, d.Writer(), db.NewToolSubstringBuilder())
		require.NoError(t, err)
		require.False(t, done)
		var cursor string
		require.NoError(t, d.Reader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", db.ToolSubstringStateKey).Scan(&cursor))
		assert.Equal(t, "2:0:1", cursor)
		done, err = db.BuildToolSubstringBatch(ctx, d.Writer(), db.NewToolSubstringBuilder())
		require.NoError(t, err)
		require.False(t, done)
		require.NoError(t, d.Reader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", db.ToolSubstringStateKey).Scan(&cursor))
		assert.Equal(t, "2:0:2", cursor)
	})
	t.Run("large rows packed byte bound", func(t *testing.T) {
		t.Cleanup(db.SetToolSubstringPackedBatchBytesForTest(128 << 10))

		d := coretest.Open(t)
		ctx := t.Context()
		coretest.SeedSearchSession(t, d, "s", "proj", [][2]string{{"assistant", "running"}})
		// Random text over 64 symbols has almost no repeated trigrams, so
		// packing keeps each 8 KiB row as is. 16 rows reach the 128 KiB packed
		// budget; the 64 MiB raw bound alone would take all 20.
		const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ-_"
		rng := rand.New(rand.NewPCG(1, 2))
		body := make([]byte, 8192)
		for range 20 {
			for i := range body {
				body[i] = alphabet[rng.IntN(len(alphabet))]
			}
			_, err := d.Writer().ExecContext(ctx, `INSERT INTO tool_calls(message_id, session_id, tool_name, category, input_json)
	 SELECT id, session_id, 'Read', 'Read', ? FROM messages WHERE session_id='s'`, string(body))
			require.NoError(t, err)
		}
		coretest.DropToolSubstringIndexForTest(t, d)
		pending, err := db.PrepareToolSubstringIndex(ctx, d.Writer())
		require.NoError(t, err)
		require.True(t, pending)
		builder := db.NewToolSubstringBuilder()
		var cursor string
		for _, want := range []string{"2:0:16", "2:0:20"} {
			done, err := db.BuildToolSubstringBatch(ctx, d.Writer(), builder)
			require.NoError(t, err)
			require.False(t, done)
			require.NoError(t, d.Reader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", db.ToolSubstringStateKey).Scan(&cursor))
			assert.Equal(t, want, cursor)
		}
	})
	t.Run("small rows byte bound", func(t *testing.T) {
		t.Cleanup(db.SetToolSubstringSmallBatchBytesForTest(8))
		d := coretest.Open(t)
		ctx := t.Context()
		coretest.SeedSearchSession(t, d, "s", "proj", [][2]string{{"assistant", "running"}})
		// Two four-byte rows fill the batch exactly.
		_, err := d.Writer().ExecContext(ctx, `WITH n(i) AS (VALUES(1),(2),(3))
	 INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
	 SELECT m.id,m.session_id,'Read','Read','abcd' FROM messages m,n WHERE m.session_id='s'`)
		require.NoError(t, err)
		coretest.DropToolSubstringIndexForTest(t, d)
		pending, err := db.PrepareToolSubstringIndex(ctx, d.Writer())
		require.NoError(t, err)
		require.True(t, pending)
		done, err := db.BuildToolSubstringBatch(ctx, d.Writer(), db.NewToolSubstringBuilder())
		require.NoError(t, err)
		require.False(t, done)
		var cursor string
		require.NoError(t, d.Reader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", db.ToolSubstringStateKey).Scan(&cursor))
		assert.Equal(t, "2:0:2", cursor)
		done, err = db.BuildToolSubstringBatch(ctx, d.Writer(), db.NewToolSubstringBuilder())
		require.NoError(t, err)
		require.False(t, done)
		require.NoError(t, d.Reader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", db.ToolSubstringStateKey).Scan(&cursor))
		assert.Equal(t, "2:0:3", cursor)
	})
	t.Run("empty rows", func(t *testing.T) {
		t.Cleanup(db.SetToolSubstringBatchRowsForTest(2))
		d := coretest.Open(t)
		ctx := t.Context()
		coretest.SeedSearchSession(t, d, "s", "project", [][2]string{{"assistant", "running"}})
		_, err := d.Writer().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?)
	 INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
	 SELECT m.id,m.session_id,'Read','Read',CASE WHEN i%2=0 THEN NULL ELSE '' END FROM messages m,n WHERE m.session_id='s'`, db.ToolSubstringBatchRows+1)
		require.NoError(t, err)
		coretest.DropToolSubstringIndexForTest(t, d)
		pending, err := db.PrepareToolSubstringIndex(ctx, d.Writer())
		require.NoError(t, err)
		require.True(t, pending)
		done, err := db.BuildToolSubstringBatch(ctx, d.Writer(), db.NewToolSubstringBuilder())
		require.NoError(t, err)
		require.False(t, done)
		var cursor string
		require.NoError(t, d.Reader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", db.ToolSubstringStateKey).Scan(&cursor))
		assert.Equal(t, fmt.Sprintf("2:0:%d", db.ToolSubstringBatchRows), cursor)
		done, err = db.BuildToolSubstringBatch(ctx, d.Writer(), db.NewToolSubstringBuilder())
		require.NoError(t, err)
		require.False(t, done)
		require.NoError(t, d.Reader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", db.ToolSubstringStateKey).Scan(&cursor))
		assert.Equal(t, fmt.Sprintf("2:0:%d", db.ToolSubstringBatchRows+1), cursor)
	})
}

func TestToolSubstringUpgradeRetry(t *testing.T) {
	for _, tc := range []struct {
		name, trigger, triggerName string
		pending, repairPending     bool
	}{
		{"preparation", `CREATE TRIGGER fail_tool_state BEFORE INSERT ON stats WHEN new.key='tool_substring_index_ready' BEGIN SELECT RAISE(FAIL,'injected'); END`, "fail_tool_state", true, false},
		{"repair", `CREATE TRIGGER fail_tool_ready BEFORE UPDATE ON stats WHEN new.key='tool_substring_index_ready' AND new.value='2:ready' BEGIN SELECT RAISE(FAIL,'injected'); END`, "fail_tool_ready", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			d := coretest.Open(t)
			coretest.SeedSearchSession(t, d, "s", "proj", [][2]string{{"assistant", "running"}})
			require.NoError(t, d.SetSessionDataVersion(ctx, "s", 193))
			_, err := d.Writer().ExecContext(ctx, `INSERT INTO tool_result_events(session_id,tool_call_message_ordinal,tool_use_id,source,status,content,content_length,event_index) VALUES('s',0,'','stdout','success','needle',6,0)`)
			require.NoError(t, err)
			require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
				if err := db.WriteUserVersion(ctx, tx, 193); err != nil {
					return err
				}
				return db.AdvanceDataVersion(ctx, tx, 194)
			}))
			// Older builds dropped the index during a scoped upgrade.
			coretest.DropToolSubstringIndexForTest(t, d)
			_, err = d.Writer().ExecContext(ctx, tc.trigger)
			require.NoError(t, err)
			require.ErrorContains(t, d.CompleteScopedUpgrade(ctx), "injected")
			pending, err := d.ScopedUpgradePending(ctx)
			require.NoError(t, err)
			assert.Equal(t, tc.pending, pending)
			assert.Equal(t, tc.repairPending, d.SearchRepairPending())
			_, err = d.Writer().ExecContext(ctx, "DROP TRIGGER "+tc.triggerName)
			require.NoError(t, err)
			require.NoError(t, d.CompleteScopedUpgrade(ctx))
			assert.True(t, db.HasToolSubstringIndex(ctx, d.Reader()))
			assert.False(t, d.SearchRepairPending())
		})
	}
}

func TestToolSubstringDeferredUpgradeResumesBatch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := coretest.OpenUnmanaged(t, path, "source")
	coretest.SeedSearchSession(t, d, "tools", "proj", [][2]string{{"assistant", "running"}})
	coretest.SeedToolSubstringRows(t, d, "needle input", "needle result", "needle event")
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if err := db.WriteUserVersion(ctx, tx, 240); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE stats SET value='1:ready' WHERE key=?", db.ToolSubstringStateKey)
		return err
	}))
	require.NoError(t, d.Close())
	d, err := db.OpenWithProgress(ctx, path, config.ArchiveContentFull, nil, db.WithDeferredToolIndex())
	require.NoError(t, err)
	select {
	case <-d.SearchRepairQueued():
		require.FailNow(t, "repair was queued before scoped completion")
	default:
	}
	require.NoError(t, d.CompleteScopedUpgrade(ctx))
	select {
	case <-d.SearchRepairQueued():
	default:
		require.FailNow(t, "scoped completion did not queue repair")
	}
	require.NotEmpty(t, coretest.ArchiveSchema(t, d)["table tool_event_trigram_fts_retired_data"])
	var cursor string
	readCursor := func() {
		require.NoError(t, d.Reader().QueryRow(ctx, "SELECT value FROM stats WHERE key=?", db.ToolSubstringStateKey).Scan(&cursor))
	}
	readCursor()
	start := cursor
	builder := db.NewToolSubstringBuilder()
	for batch := 0; cursor == start; batch++ {
		require.Less(t, batch, 20)
		done, err := db.BuildToolSubstringBatch(ctx, d.Writer(), builder)
		require.NoError(t, err)
		require.False(t, done)
		readCursor()
	}
	require.NoError(t, d.Close())
	d, err = db.OpenWithProgress(ctx, path, config.ArchiveContentFull, nil, db.WithDeferredToolIndex())
	require.NoError(t, err)
	defer d.Close()
	var resumed string
	require.NoError(t, d.Reader().QueryRow(ctx, "SELECT value FROM stats WHERE key=?", db.ToolSubstringStateKey).Scan(&resumed))
	assert.Equal(t, cursor, resumed)
	require.NoError(t, d.RepairMessageFTS(ctx))
	assert.True(t, db.HasToolSubstringIndex(ctx, d.Reader()))
}

func TestToolSubstringCandidateScope(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()
	coretest.SeedSearchSession(t, d, "local", "local", [][2]string{{"assistant", "running"}})
	coretest.SeedSearchSession(t, d, "remote", "remote", [][2]string{{"assistant", "running"}})
	_, err := d.Writer().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<20)
INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
SELECT m.id,m.session_id,'Read','Read',CASE WHEN m.session_id='local' AND i<=2 THEN 'review agent' ELSE 'other' END FROM messages m,n WHERE m.session_id='remote' OR i<=4`)
	require.NoError(t, err)
	f := db.ContentSearchFilter{Pattern: "review agent", Project: "local", Sources: []string{"tool_input"}}
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()
	candidates, err := d.SubstringCandidates(ctx, snapshot.Tx, f, [][]string{{f.Pattern}}, 3, db.ToolSubstringCandidateLimit, 1024)
	require.NoError(t, err)
	require.Empty(t, candidates.ToolInput.SQL)
}
