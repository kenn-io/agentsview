package sourcedb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestAgentScopedSourceQueriesSeekByFilePath(t *testing.T) {
	database := testDB(t)

	tests := []struct {
		name  string
		query string
	}{
		{name: "file metadata", query: getFileInfoByAgentPathQuery},
		{name: "file hash", query: getFileHashByAgentPathQuery},
		{name: "data version", query: getDataVersionByAgentPathQuery},
		{name: "trash", query: hasTrashedSessionByFilePathQuery},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			plan := coretest.QueryPlanOf(
				t, database.DB, test.query, "/sessions/example.jsonl", "codex",
			)

			assert.Contains(t, plan,
				"USING INDEX idx_sessions_file_path (file_path=?)",
				"source checks must be bounded by one source path\n%s", plan,
			)
			assert.NotContains(t, plan,
				"idx_sessions_agent (agent=?)",
				"agent-wide scans make reconciliation quadratic\n%s", plan,
			)
		})
	}
}
