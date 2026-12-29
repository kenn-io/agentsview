package coretest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
)

func DropToolSubstringIndexForTest(t *testing.T, d *db.DB) {
	t.Helper()
	for _, stmt := range db.DropToolSubstringSQL() {
		_, err := d.Writer().ExecContext(t.Context(), stmt)
		require.NoError(t, err)
	}
	_, err := d.Writer().ExecContext(t.Context(), "DELETE FROM stats WHERE key=?", db.ToolSubstringStateKey)
	require.NoError(t, err)
}

func SeedToolSubstringRows(t *testing.T, d *db.DB, input, result, event string) {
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

// A pattern the index lists for few messages drives the search from the
// index; one it lists for more than a quarter of the scope's messages, and
// patterns or scopes the index cannot help, keep the scan.
func TestSubstringCandidates(t *testing.T, d *db.DB, ctx context.Context, f db.ContentSearchFilter, literals []string) (db.SubstringCandidateFilters, error) {
	t.Helper()
	snapshot, err := d.BeginMessageSnapshot(ctx)
	if err != nil {
		return db.SubstringCandidateFilters{}, err
	}
	defer snapshot.Close()
	return d.SubstringCandidates(ctx, snapshot.Tx, f, [][]string{literals}, db.SubstringMaterializeLimit, db.ToolSubstringCandidateLimit, 1024)
}
