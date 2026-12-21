package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAgentScopedSourceQueriesSeekByFilePath(t *testing.T) {
	database := testDB(t)

	tests := []struct {
		name  string
		query string
		args  []any
		index string
	}{
		{name: "file metadata", query: getFileInfoByAgentPathQuery},
		{name: "file hash", query: getFileHashByAgentPathQuery},
		{name: "data version", query: getDataVersionByAgentPathQuery},
		{name: "repair state", query: getSourceRepairStateByAgentPathQuery, index: "USING INDEX idx_sessions_agent_file_path_active (agent=? AND file_path=?)", args: []any{"/sessions/example.jsonl", "codex", "/sessions/example.jsonl", "codex"}},
		{name: "trash", query: hasTrashedSessionByFilePathQuery},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			args := test.args
			if args == nil {
				args = []any{"/sessions/example.jsonl", "codex"}
			}
			plan := queryPlanOf(t, database, test.query, args...)

			index := test.index
			if index == "" {
				index = "USING INDEX idx_sessions_file_path (file_path=?)"
			}
			assert.Contains(t, plan,
				index,
				"source checks must be bounded by one source path\n%s", plan,
			)
			assert.NotContains(t, plan,
				"idx_sessions_agent (agent=?)",
				"agent-wide scans make reconciliation quadratic\n%s", plan,
			)
		})
	}
}
