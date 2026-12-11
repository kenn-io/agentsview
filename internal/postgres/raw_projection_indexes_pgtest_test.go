//go:build pgtest

package postgres

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	smallProofFixtureSize = 32
	largeProofFixtureSize = 8192
)

func TestRawProjectionProofLookupsStayBounded(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	m, receipt := f.accept(t, "device-a", "indexed-a", "")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, projectionOutcome("indexed")))
	source := rawSourceID(m)
	for _, size := range []int{smallProofFixtureSize, largeProofFixtureSize} {
		identity, err := f.sink.Resolve(t.Context(), "codex:portable")
		require.NoError(t, err)
		seedRawUnrelatedProof(t, f, source, identity.SessionID, size)
		_, err = f.admin.ExecContext(t.Context(), `ANALYZE session_sources; ANALYZE sessions; ANALYZE raw_session_branches`)
		require.NoError(t, err)
		for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
			cases := []struct {
				name, query, arg, column, returning string
				write                               bool
			}{
				{"source", rawSourceProofDeleteSQL, source, "source_id", " RETURNING source_id, session_id, content_revision", true},
				{"content", rawSourceProofAttachSQL, identity.SessionID, "session_id", " RETURNING p.source_id, p.session_id, p.content_revision", true},
				{"physical", rawSourceProofDetachSQL, identity.SessionID, "physical_session_id", " RETURNING source_id, session_id, content_revision", true},
				{"group", rawGroupContentsSQL, identity.GroupID, "raw_group_id", "", false},
			}
			for _, tc := range cases {
				t.Run(fmt.Sprintf("%d/%s/%s", size, mode, tc.name), func(t *testing.T) {
					plan := rawLookupPlan(t, f.runtime, mode, tc.query, tc.arg)
					var rows float64
					if tc.write {
						// Writes without RETURNING report matched rows in their input nodes.
						children, ok := plan["Plans"].([]any)
						require.True(t, ok)
						for _, child := range children {
							childPlan, ok := child.(map[string]any)
							require.True(t, ok)
							childRows, ok := childPlan["Actual Rows"].(float64)
							require.True(t, ok)
							rows += childRows
						}
					} else {
						var ok bool
						rows, ok = plan["Actual Rows"].(float64)
						require.True(t, ok)
					}
					assert.Equal(t, float64(1), rows, "lookup must match the fixture: %v", plan)
					want := [][]string{{identity.SessionID, identity.ContentRevision}}
					if tc.write {
						want = [][]string{{source, identity.SessionID, identity.ContentRevision}}
					}
					assert.Equal(t, want, rawLookupRows(t, f.runtime, tc.query+tc.returning, tc.arg))
					var indexed bool
					var visit func(map[string]any)
					visit = func(node map[string]any) {
						if cond, ok := node["Index Cond"].(string); ok && strings.Contains(cond, tc.column+" =") {
							indexed = true
						}
						if removed, ok := node["Rows Removed by Filter"].(float64); ok {
							assert.LessOrEqual(t, removed, float64(2), "unrelated proof scanned: %v", node)
						}
						if scans, ok := node["Plans"].([]any); ok {
							for _, v := range scans {
								visit(v.(map[string]any))
							}
						}
					}
					// The small fixture checks results and pages; the large fixture checks selective indexes.
					if size == largeProofFixtureSize {
						visit(plan)
						assert.True(t, indexed, "missing selective index predicate: %v", plan)
					}
					// Heap/index work stays bounded even with 256x more unrelated proof.
					blocks, _ := plan["Shared Hit Blocks"].(float64)
					reads, _ := plan["Shared Read Blocks"].(float64)
					assert.Less(t, blocks+reads, float64(100), "changed-source lookup touched unrelated pages: %v", plan)
				})
			}
		}
		// Exercise the same predicates through equal receipts and actual removal /
		// reactivation while the unrelated population remains present.
		m, receipt = f.accept(t, "device-a", fmt.Sprintf("equal-%d", size), receipt.Receipt)
		require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, projectionOutcome("indexed")))
		empty := projectionOutcome("unused")
		empty.Outcome.Results = nil
		m, receipt = f.accept(t, "device-a", fmt.Sprintf("remove-%d", size), receipt.Receipt)
		require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, empty))
		m, receipt = f.accept(t, "device-a", fmt.Sprintf("return-%d", size), receipt.Receipt)
		require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, projectionOutcome("indexed")))
		var count int
		require.NoError(t, f.runtime.QueryRowContext(t.Context(), `SELECT count(*) FROM session_sources`).Scan(&count))
		assert.Equal(t, size+1, count)
	}
}

func rawLookupRows(t *testing.T, pg *sql.DB, query, arg string) [][]string {
	t.Helper()
	tx, err := pg.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer tx.Rollback()
	rows, err := tx.QueryContext(t.Context(), query, arg)
	require.NoError(t, err)
	defer rows.Close()
	columns, err := rows.Columns()
	require.NoError(t, err)
	var result [][]string
	for rows.Next() {
		values := make([]string, len(columns))
		dest := make([]any, len(columns))
		for i := range values {
			dest[i] = &values[i]
		}
		require.NoError(t, rows.Scan(dest...))
		result = append(result, values)
	}
	require.NoError(t, rows.Err())
	return result
}

func TestRawLookupPlanPreservesWriteFixture(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	_, err := f.runtime.ExecContext(t.Context(), `INSERT INTO sessions(id,project,machine,agent) VALUES ('lookup-write','synthetic','fixture','codex')`)
	require.NoError(t, err)
	plan := rawLookupPlan(t, f.runtime, "force_custom_plan", `DELETE FROM sessions WHERE id=$1 RETURNING id`, "lookup-write")
	// The measured delete must still find the row after the warm-up delete.
	assert.Equal(t, float64(1), plan["Actual Rows"])
	var remaining int
	require.NoError(t, f.runtime.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions WHERE id='lookup-write'`).Scan(&remaining))
	// The measured delete must not persist after the helper returns.
	assert.Equal(t, 1, remaining, "plan measurement must leave the fixture intact")
}

func rawLookupPlan(t *testing.T, pg *sql.DB, mode, query, arg string) map[string]any {
	t.Helper()
	conn, err := pg.Conn(t.Context())
	require.NoError(t, err)
	defer conn.Close()
	tx, err := conn.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer tx.Rollback()
	_, err = tx.ExecContext(t.Context(), `SET LOCAL plan_cache_mode=`+mode)
	require.NoError(t, err)
	_, err = tx.ExecContext(t.Context(), `PREPARE raw_lookup(text) AS `+query)
	require.NoError(t, err)
	explain := `EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) EXECUTE raw_lookup('` + strings.ReplaceAll(arg, "'", "''") + `')`
	// First execution can read system catalogs while initializing sort support.
	// Warm that session cache before measuring accesses to the fixture's data.
	// Some callers measure writes, so undo their effects before the measured run.
	_, err = tx.ExecContext(t.Context(), `SAVEPOINT warm_lookup`)
	require.NoError(t, err)
	var data []byte
	require.NoError(t, tx.QueryRowContext(t.Context(), explain).Scan(&data))
	_, err = tx.ExecContext(t.Context(), `ROLLBACK TO SAVEPOINT warm_lookup`)
	require.NoError(t, err)
	require.NoError(t, tx.QueryRowContext(t.Context(), explain).Scan(&data))
	_, err = tx.ExecContext(t.Context(), `DEALLOCATE raw_lookup`)
	require.NoError(t, err)
	var result []struct{ Plan map[string]any }
	require.NoError(t, json.Unmarshal(data, &result))
	require.Len(t, result, 1)
	return result[0].Plan
}

func seedRawUnrelatedProof(t *testing.T, f projectionFixture, source, id string, size int) {
	t.Helper()
	statements := []string{
		`INSERT INTO raw_source_projections(source_id,device_id,provider,configured_root_id,source_key_sha256,selected_manifest_id,processing_version,projection_generation,selected_job_id) SELECT 'filler-source-'||n,p.device_id,p.provider,p.configured_root_id,p.source_key_sha256,p.selected_manifest_id,p.processing_version,p.projection_generation,p.selected_job_id FROM raw_source_projections p CROSS JOIN generate_series(1,$3::int)n WHERE p.source_id=$1 ON CONFLICT DO NOTHING`,
		`INSERT INTO raw_session_groups(group_id,provider,logical_key,base_alias) SELECT 'filler-group-'||n,'codex','filler-key-'||n,'filler-alias-'||n FROM generate_series(1,$3::int)n ON CONFLICT DO NOTHING`,
		`INSERT INTO raw_content_revisions(session_id,group_id,content_revision,payload) SELECT 'filler-row-'||n,'filler-group-'||n,'filler-revision-'||n,p.payload FROM raw_content_revisions p CROSS JOIN generate_series(1,$3::int)n WHERE p.session_id=$2 ON CONFLICT DO NOTHING`,
		`INSERT INTO sessions(id,project,machine,agent,raw_group_id) SELECT 'filler-row-'||n,'synthetic','fixture','codex','filler-group-'||n FROM generate_series(1,$3::int)n ON CONFLICT DO NOTHING`,
		`INSERT INTO raw_session_branches(branch_id,source_id,group_id,member_id,session_id,content_revision,manifest_id,processing_version,projection_generation,active,prior_payload,captured_session_id) SELECT 'filler-branch-'||n,'filler-source-'||n,'filler-group-'||n,'filler-member-'||n,'filler-row-'||n,'filler-revision-'||n,p.selected_manifest_id,p.processing_version,p.projection_generation,true,''::bytea,'filler-row-'||n FROM raw_source_projections p CROSS JOIN generate_series(1,$3::int)n WHERE p.source_id=$1 ON CONFLICT DO NOTHING`,
		`INSERT INTO session_sources(branch_id,group_id,source_id,session_id,physical_session_id,manifest_id,content_revision,processing_version,projection_generation) SELECT branch_id,group_id,source_id,session_id,session_id,manifest_id,content_revision,processing_version,projection_generation FROM raw_session_branches WHERE branch_id LIKE 'filler-branch-%' ON CONFLICT DO NOTHING`,
	}
	for _, statement := range statements {
		// Explicit parameter casts keep unused positions well-typed in statements
		// which need only one of the fixture keys.
		statement = `WITH fixture_parameters AS (SELECT $1::text,$2::text,$3::int) ` + statement
		_, err := f.runtime.ExecContext(t.Context(), statement, source, id, size)
		require.NoError(t, err)
	}
}
