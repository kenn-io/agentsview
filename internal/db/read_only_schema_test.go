package db

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadOnlySchemaCompatibilityRejectsMissingReadColumn(t *testing.T) {
	tests := []struct {
		name   string
		table  string
		column string
	}{
		{"session", "sessions", "session_name"},
		{"session file identity", "sessions", "file_inode"},
		{"session file device", "sessions", "file_device"},
		{"session file hash", "sessions", "file_hash"},
		{"session local modified", "sessions", "local_modified_at"},
		{"message", "messages", "source_subtype"},
		{"tool call", "tool_calls", "result_content"},
		{"repository touches", "tool_calls", "repository_touches"},
		{"tool result event", "tool_result_events", "content"},
		{"insight", "insights", "template_id"},
		{"pinned message", "pinned_messages", "note"},
		{"starred session", "starred_sessions", "created_at"},
		{"excluded session", "excluded_sessions", "created_at"},
		{"worktree mapping", "worktree_project_mappings", "updated_at"},
		{"pg sync state", "pg_sync_state", "value"},
		{"model pricing", "model_pricing", "updated_at"},
		{"pricing 1h rate", "model_pricing", "cache_creation_1h_microdollars_per_mtok"},
		{"pricing band", "model_pricing_bands", "input_microdollars_per_mtok"},
		{"GenAI pricing", "genai_pricing", "data_json"},
		{"secret finding", "secret_findings", "rules_version"},
		{"recall entry", "recall_entries", "uncertainty"},
		{"recall evidence", "recall_evidence", "snippet"},
		{"extract generation", "recall_extract_generations", "state"},
		{
			"extract progress stamp", "recall_extract_progress",
			"content_stamped_at",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			conn := openReadOnlySchemaProbe(t)
			_, err := conn.ExecContext(t.Context(),
				"ALTER TABLE "+tt.table+" DROP COLUMN "+tt.column)
			require.NoError(t, err)
			requireReadOnlySchemaCompatibilityFails(t, conn,
				"schema missing "+tt.table+"."+tt.column)
		})
	}
}

func TestReadOnlyRequiredSchemaDerivedFromSchemaDDL(t *testing.T) {
	t.Parallel()
	required, err := readOnlyRequiredSchema(t.Context())
	require.NoError(t, err)

	conn, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	err = execSchemaBatches(t.Context(), conn.ExecContext)
	require.NoError(t, err)

	want := make(map[string][]string, len(readOnlyRequiredTables))
	for _, table := range readOnlyRequiredTables {
		want[table] = readOnlyTableColumns(t, conn, table)
	}

	assert.Equal(t, want, required)
}

func readOnlyTableColumns(
	t *testing.T,
	conn *sql.DB,
	table string,
) []string {
	t.Helper()

	rows, err := conn.QueryContext(t.Context(),
		"SELECT name FROM pragma_table_info(?) ORDER BY cid", table,
	)
	require.NoError(t, err)
	defer rows.Close()
	var columns []string
	for rows.Next() {
		var name string
		require.NoError(t, rows.Scan(&name))
		columns = append(columns, name)
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, columns)
	return columns
}

func openReadOnlySchemaProbe(t *testing.T) *sql.DB {
	t.Helper()
	conn, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	err = execSchemaBatches(t.Context(), conn.ExecContext)
	require.NoError(t, err)
	return conn
}

func requireReadOnlySchemaCompatibilityFails(
	t *testing.T,
	conn *sql.DB,
	contains string,
) {
	t.Helper()
	err := checkReadOnlySchemaCompatibility(t.Context(), conn)
	require.Error(t, err)
	assert.Contains(t, err.Error(), contains)
}

func TestReadOnlySchemaAfterInitialCancellation(t *testing.T) {
	t.Parallel()
	// A separate process ensures no earlier open has initialized the schema cache.
	if os.Getenv("AGENTSVIEW_TEST_SCHEMA_CANCELLATION") != "1" {
		exe, err := os.Executable()
		require.NoError(t, err)
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestReadOnlySchemaAfterInitialCancellation$")
		cmd.Env = append(os.Environ(), "AGENTSVIEW_TEST_SCHEMA_CANCELLATION=1")
		output, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", output)
		return
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := readOnlyRequiredSchema(ctx)
	require.ErrorIs(t, err, context.Canceled)
	required, err := readOnlyRequiredSchema(t.Context())
	require.NoError(t, err)
	assert.Contains(t, required["sessions"], "id")
}
