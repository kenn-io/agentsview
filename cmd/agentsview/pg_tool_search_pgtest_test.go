//go:build pgtest

package main

import (
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPGToolSearchIndexCommand(t *testing.T) {
	cfg, admin := hostedRuntimeConfig(t)
	t.Setenv("AGENTSVIEW_DATA_DIR", cfg.DataDir)
	t.Setenv("AGENTSVIEW_PG_URL", "")
	t.Setenv("AGENTSVIEW_PG_SCHEMA", "")
	writeTestConfig(t, cfg.DataDir, fmt.Sprintf("[pg.owner]\nurl = %q\nschema = %q\nraw_tenant = %q\nallow_insecure = true\n", os.Getenv("TEST_PG_URL"), cfg.PG.Schema, cfg.PG.RawTenant))
	output, err := executeCommand(newPGToolSearchIndexCommand(), "owner")
	require.NoError(t, err, output)
	var count int
	require.NoError(t, admin.QueryRowContext(t.Context(), `SELECT count(*) FROM pg_indexes WHERE schemaname=$1 AND indexname IN ('idx_tool_calls_input_trgm','idx_tool_calls_result_trgm','idx_tool_result_events_content_trgm')`, cfg.PG.Schema).Scan(&count))
	require.Equal(t, 3, count)
	_, err = executeCommand(newPGToolSearchIndexCommand(), "owner")
	require.NoError(t, err)
}
