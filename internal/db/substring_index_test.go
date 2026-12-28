package db

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"go.kenn.io/agentsview/internal/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func dropToolSubstringIndexForTest(t *testing.T, d *DB) {
	t.Helper()
	for _, stmt := range DropToolSubstringSQL() {
		_, err := d.Writer().ExecContext(t.Context(), stmt)
		require.NoError(t, err)
	}
	_, err := d.Writer().ExecContext(t.Context(), "DELETE FROM stats WHERE key=?", ToolSubstringStateKey)
	require.NoError(t, err)
}

type countedRows struct {
	steps *atomic.Int64
	count int64
}

func (a *countedRows) Step()       { a.steps.Add(1); a.count++ }
func (a *countedRows) Done() int64 { return a.count }

func TestToolSubstringSelectivityBoundsSizing(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	seedSearchSession(t, d, "s", "project", [][2]string{{"assistant", "running"}})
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
		return raw.(*DiagnosticReaderConn).RegisterAggregator("count", func() *countedRows { return &countedRows{steps: &steps} }, true)
	}))
	require.NoError(t, conn.Close())
	for _, source := range []string{"tool_input", "tool_result"} {
		steps.Store(0)
		f := ContentSearchFilter{Pattern: "needle", Sources: []string{source}}
		candidates, err := testSubstringCandidates(t, d, ctx, f, []string{f.Pattern})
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
	f := ContentSearchFilter{Pattern: "review agent", Sources: []string{"tool_input"}}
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
	d := testDB(t)
	ctx := t.Context()
	seedSearchSession(t, d, "local", "local", [][2]string{{"assistant", "running"}})
	seedSearchSession(t, d, "remote", "remote", [][2]string{{"assistant", "running"}})
	_, err := d.Writer().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<30)
INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json,result_content)
SELECT m.id,m.session_id,'Read','Read',CASE WHEN m.session_id='local' AND i<=6 THEN 'needle' ELSE 'other' END,CASE WHEN m.session_id='remote' OR i<=5 THEN 'needle' ELSE 'other' END FROM messages m,n WHERE m.session_id='remote' OR i<=20`)
	require.NoError(t, err)
	f := ContentSearchFilter{Pattern: "needle", Project: "local", Sources: []string{"tool_input", "tool_result"}, Limit: 2}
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
	d := testDB(t)
	ctx := t.Context()
	seedSearchSession(t, d, "local", "local", [][2]string{{"assistant", "running"}})
	seedSearchSession(t, d, "remote", "remote", [][2]string{{"assistant", "running"}})
	_, err := d.Writer().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<20)
INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
SELECT m.id,m.session_id,'Read','Read',CASE WHEN m.session_id='remote' OR i<=2 THEN 'needle' ELSE 'other' END FROM messages m,n WHERE m.session_id='remote' OR i<=10`)
	require.NoError(t, err)
	f := ContentSearchFilter{Pattern: "needle", Project: "local", Sources: []string{"tool_input"}, Limit: 1}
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
			d := testDB(t)
			ctx := t.Context()
			seedSearchSession(t, d, "s", "project", [][2]string{{"assistant", "running"}})
			_, err := d.Writer().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?)
 INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json,result_content)
 SELECT m.id,m.session_id,'Read','Read',CASE WHEN i=1 THEN 'needle' ELSE 'other' END,CASE WHEN i<=2 THEN 'needle' ELSE 'other' END FROM messages m,n WHERE m.session_id='s'`, tc.rows)
			require.NoError(t, err)
			f := ContentSearchFilter{Pattern: "needle", Sources: []string{"tool_input", "tool_result"}}
			candidates, err := testSubstringCandidates(t, d, ctx, f, []string{f.Pattern})
			require.NoError(t, err)
			assert.Equal(t, tc.wantInput, candidates.ToolInput.SQL != "")
			assert.Equal(t, tc.wantResult, candidates.ToolResult.SQL != "")
		})
	}
}

// A pattern the index lists for few messages drives the search from the
// index; one it lists for more than a quarter of the scope's messages, and
// patterns or scopes the index cannot help, keep the scan.
func testSubstringCandidates(t *testing.T, d *DB, ctx context.Context, f ContentSearchFilter, literals []string) (SubstringCandidateFilters, error) {
	t.Helper()
	snapshot, err := d.BeginMessageSnapshot(ctx)
	if err != nil {
		return SubstringCandidateFilters{}, err
	}
	defer snapshot.Close()
	return d.SubstringCandidates(ctx, snapshot.Tx, f, [][]string{literals}, SubstringMaterializeLimit, ToolSubstringCandidateLimit, 1024)
}

func TestSubstringIndexQueryReachesLaterLiterals(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	common := "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	insertSession(t, d, "suffix", "proj", func(s *Session) { s.MessageCount = 8; s.UserMessageCount = 4 })
	for i := range 8 {
		body := common
		if i == 3 {
			body += " rare-needle"
		}
		insertMessages(t, d, asstMsg("suffix", i, body))
	}
	literals := []string{common, "rare-needle"}
	query, ok := SubstringIndexQuery(literals...)
	require.True(t, ok)
	assert.Contains(t, query, `"rar"`)
	candidates, err := testSubstringCandidates(t, d, t.Context(), ContentSearchFilter{Sources: []string{"messages"}}, literals)
	require.NoError(t, err)
	require.NotEmpty(t, candidates.Message.SQL)
	query, ok = SubstringIndexQuery(strings.Repeat("0", 40) + "needle")
	require.True(t, ok)
	assert.Contains(t, query, `"nee"`)
}

func seedToolSubstringRows(t *testing.T, d *DB, input, result, event string) {
	t.Helper()
	ctx := t.Context()
	_, err := d.Writer().ExecContext(ctx, `WITH n(i) AS (VALUES(0),(1),(2),(3))
	 INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json,result_content)
	 SELECT m.id,m.session_id,'Read','Read',CASE WHEN i=0 THEN ? ELSE 'other' END,
	 CASE WHEN i=0 THEN ? ELSE 'other' END FROM messages m,n WHERE m.session_id='tools'`, input, result)
	require.NoError(t, err)
	_, err = d.Writer().ExecContext(ctx, `WITH n(i) AS (VALUES(0),(1),(2),(3))
	 INSERT INTO tool_result_events(session_id,tool_call_message_ordinal,tool_use_id,source,status,content,content_length,event_index)
	 SELECT 'tools',0,'','stdout','success',CASE WHEN i=0 THEN ? ELSE 'other' END,
	 CASE WHEN i=0 THEN length(CAST(? AS BLOB)) ELSE 5 END,i FROM n`, event, event)
	require.NoError(t, err)
}

func TestToolSubstringBuildBatchBounds(t *testing.T) {
	t.Run("large row", func(t *testing.T) {
		origLarge := toolSubstringLargeBatchBytes
		toolSubstringLargeBatchBytes = 1 << 20
		t.Cleanup(func() { toolSubstringLargeBatchBytes = origLarge })

		d := testDB(t)
		ctx := t.Context()
		seedSearchSession(t, d, "s", "proj", [][2]string{{"assistant", "running"}})
		_, err := d.Writer().ExecContext(ctx, `INSERT INTO tool_calls(message_id, session_id, tool_name, category, input_json)
	 SELECT id, session_id, 'Read', 'Read', ? FROM messages WHERE session_id='s'`, "small")
		require.NoError(t, err)
		_, err = d.Writer().ExecContext(ctx, `INSERT INTO tool_calls(message_id, session_id, tool_name, category, input_json)
	 SELECT id, session_id, 'Read', 'Read', ? FROM messages WHERE session_id='s'`, strings.Repeat("x", (1<<20)+1))
		require.NoError(t, err)
		dropToolSubstringIndexForTest(t, d)
		pending, err := PrepareToolSubstringIndex(ctx, d.Writer())
		require.NoError(t, err)
		require.True(t, pending)
		done, err := BuildToolSubstringBatch(ctx, d.Writer(), NewToolSubstringBuilder())
		require.NoError(t, err)
		require.False(t, done)
		var cursor string
		require.NoError(t, d.Reader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", ToolSubstringStateKey).Scan(&cursor))
		assert.Equal(t, "1:0:1", cursor)
		done, err = BuildToolSubstringBatch(ctx, d.Writer(), NewToolSubstringBuilder())
		require.NoError(t, err)
		require.False(t, done)
		require.NoError(t, d.Reader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", ToolSubstringStateKey).Scan(&cursor))
		assert.Equal(t, "1:0:2", cursor)
	})
	t.Run("large rows packed byte bound", func(t *testing.T) {
		origPacked := toolSubstringPackedBatchBytes
		toolSubstringPackedBatchBytes = 128 << 10
		t.Cleanup(func() { toolSubstringPackedBatchBytes = origPacked })

		d := testDB(t)
		ctx := t.Context()
		seedSearchSession(t, d, "s", "proj", [][2]string{{"assistant", "running"}})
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
		dropToolSubstringIndexForTest(t, d)
		pending, err := PrepareToolSubstringIndex(ctx, d.Writer())
		require.NoError(t, err)
		require.True(t, pending)
		builder := NewToolSubstringBuilder()
		var cursor string
		for _, want := range []string{"1:0:16", "1:0:20"} {
			done, err := BuildToolSubstringBatch(ctx, d.Writer(), builder)
			require.NoError(t, err)
			require.False(t, done)
			require.NoError(t, d.Reader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", ToolSubstringStateKey).Scan(&cursor))
			assert.Equal(t, want, cursor)
		}
	})
	t.Run("small rows byte bound", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		seedSearchSession(t, d, "s", "proj", [][2]string{{"assistant", "running"}})
		body := strings.Repeat("a", 4096)
		// 257 * 4 KiB = 1 MiB + 4 KiB: first batch takes 256 rows (1 MiB), second takes row 257.
		_, err := d.Writer().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<257)
	 INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
	 SELECT m.id,m.session_id,'Read','Read',? FROM messages m,n WHERE m.session_id='s'`, body)
		require.NoError(t, err)
		dropToolSubstringIndexForTest(t, d)
		pending, err := PrepareToolSubstringIndex(ctx, d.Writer())
		require.NoError(t, err)
		require.True(t, pending)
		done, err := BuildToolSubstringBatch(ctx, d.Writer(), NewToolSubstringBuilder())
		require.NoError(t, err)
		require.False(t, done)
		var cursor string
		require.NoError(t, d.Reader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", ToolSubstringStateKey).Scan(&cursor))
		assert.Equal(t, "1:0:256", cursor)
		done, err = BuildToolSubstringBatch(ctx, d.Writer(), NewToolSubstringBuilder())
		require.NoError(t, err)
		require.False(t, done)
		require.NoError(t, d.Reader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", ToolSubstringStateKey).Scan(&cursor))
		assert.Equal(t, "1:0:257", cursor)
	})
	t.Run("empty rows", func(t *testing.T) {
		d := testDB(t)
		ctx := t.Context()
		seedSearchSession(t, d, "s", "project", [][2]string{{"assistant", "running"}})
		_, err := d.Writer().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<?)
	 INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
	 SELECT m.id,m.session_id,'Read','Read',CASE WHEN i%2=0 THEN NULL ELSE '' END FROM messages m,n WHERE m.session_id='s'`, ToolSubstringBatchRows+1)
		require.NoError(t, err)
		dropToolSubstringIndexForTest(t, d)
		pending, err := PrepareToolSubstringIndex(ctx, d.Writer())
		require.NoError(t, err)
		require.True(t, pending)
		done, err := BuildToolSubstringBatch(ctx, d.Writer(), NewToolSubstringBuilder())
		require.NoError(t, err)
		require.False(t, done)
		var cursor string
		require.NoError(t, d.Reader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", ToolSubstringStateKey).Scan(&cursor))
		assert.Equal(t, fmt.Sprintf("1:0:%d", ToolSubstringBatchRows), cursor)
		done, err = BuildToolSubstringBatch(ctx, d.Writer(), NewToolSubstringBuilder())
		require.NoError(t, err)
		require.False(t, done)
		require.NoError(t, d.Reader().QueryRow(ctx, "SELECT CAST(value AS TEXT) FROM stats WHERE key=?", ToolSubstringStateKey).Scan(&cursor))
		assert.Equal(t, fmt.Sprintf("1:0:%d", ToolSubstringBatchRows+1), cursor)
	})
}

func TestToolSubstringUpgradeRetry(t *testing.T) {
	for _, tc := range []struct {
		name, trigger, triggerName string
		pending, repairPending     bool
	}{
		{"preparation", `CREATE TRIGGER fail_tool_state BEFORE INSERT ON stats WHEN new.key='tool_substring_index_ready' BEGIN SELECT RAISE(FAIL,'injected'); END`, "fail_tool_state", true, false},
		{"repair", `CREATE TRIGGER fail_tool_ready BEFORE UPDATE ON stats WHEN new.key='tool_substring_index_ready' AND new.value='1:ready' BEGIN SELECT RAISE(FAIL,'injected'); END`, "fail_tool_ready", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			d := testDB(t)
			seedSearchSession(t, d, "s", "proj", [][2]string{{"assistant", "running"}})
			require.NoError(t, d.SetSessionDataVersion(ctx, "s", 193))
			_, err := d.Writer().ExecContext(ctx, `INSERT INTO tool_result_events(session_id,tool_call_message_ordinal,tool_use_id,source,status,content,content_length,event_index) VALUES('s',0,'','stdout','success','needle',6,0)`)
			require.NoError(t, err)
			require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
				if err := WriteUserVersion(ctx, tx, 193); err != nil {
					return err
				}
				return AdvanceDataVersion(ctx, tx, 194)
			}))
			// Older builds dropped the index during a scoped upgrade.
			dropToolSubstringIndexForTest(t, d)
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
			assert.True(t, HasToolSubstringIndex(ctx, d.Reader()))
			assert.False(t, d.SearchRepairPending())
		})
	}
}

func TestToolSubstringDeferredUpgradeResumesBatch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := testDBAtPath(t, path, "source")
	seedSearchSession(t, d, "tools", "proj", [][2]string{{"assistant", "running"}})
	seedToolSubstringRows(t, d, "needle input", "needle result", "needle event")
	dropToolSubstringIndexForTest(t, d)
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if err := WriteUserVersion(ctx, tx, 193); err != nil {
			return err
		}
		return AdvanceDataVersion(ctx, tx, 194)
	}))
	require.NoError(t, d.Close())
	d, err := OpenWithProgress(ctx, path, config.ArchiveContentFull, nil, WithDeferredToolIndex())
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
	done, err := BuildToolSubstringBatch(ctx, d.Writer(), NewToolSubstringBuilder())
	require.NoError(t, err)
	require.False(t, done)
	var cursor string
	require.NoError(t, d.Reader().QueryRow(ctx, "SELECT value FROM stats WHERE key=?", ToolSubstringStateKey).Scan(&cursor))
	require.NoError(t, d.Close())
	d, err = OpenWithProgress(ctx, path, config.ArchiveContentFull, nil, WithDeferredToolIndex())
	require.NoError(t, err)
	defer d.Close()
	var resumed string
	require.NoError(t, d.Reader().QueryRow(ctx, "SELECT value FROM stats WHERE key=?", ToolSubstringStateKey).Scan(&resumed))
	assert.Equal(t, cursor, resumed)
	require.NoError(t, d.RepairMessageFTS(ctx))
	assert.True(t, HasToolSubstringIndex(ctx, d.Reader()))
}

func TestToolSubstringCandidateScope(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	seedSearchSession(t, d, "local", "local", [][2]string{{"assistant", "running"}})
	seedSearchSession(t, d, "remote", "remote", [][2]string{{"assistant", "running"}})
	_, err := d.Writer().ExecContext(ctx, `WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i<20)
INSERT INTO tool_calls(message_id,session_id,tool_name,category,input_json)
SELECT m.id,m.session_id,'Read','Read',CASE WHEN m.session_id='local' AND i<=2 THEN 'review agent' ELSE 'other' END FROM messages m,n WHERE m.session_id='remote' OR i<=4`)
	require.NoError(t, err)
	f := ContentSearchFilter{Pattern: "review agent", Project: "local", Sources: []string{"tool_input"}}
	snapshot, err := d.BeginMessageSnapshot(ctx)
	require.NoError(t, err)
	defer snapshot.Close()
	candidates, err := d.SubstringCandidates(ctx, snapshot.Tx, f, [][]string{{f.Pattern}}, 3, ToolSubstringCandidateLimit, 1024)
	require.NoError(t, err)
	require.Empty(t, candidates.ToolInput.SQL)
}
