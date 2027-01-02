package db_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestClaudeIncrementalLookupQueryPlansUseIndexes(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	d := coretest.Open(t)
	require.NoError(t, d.RunDeferredMaintenance(ctx))

	queries := []struct {
		name      string
		sql       string
		args      []any
		wantIndex string
	}{
		{
			name: "late hook prefix timestamp check",
			sql: `SELECT timestamp FROM messages
				WHERE session_id = ? AND timestamp != '' AND timestamp >= ? AND ordinal < ?`,
			args:      []any{"s1", "2026-07-30T10:00:05", 100},
			wantIndex: "idx_messages_session_timestamp",
		},
		{
			name: "stored claude attachment after timestamp check",
			sql: `SELECT timestamp FROM messages
				WHERE session_id = ? AND timestamp != '' AND timestamp >= ?
				  AND (source_subtype IN ('hook_success', 'stop_hook_summary', 'queued_command')
				       OR (role = 'user' AND is_system = 1))`,
			args:      []any{"s1", "2026-07-30T10:00:03"},
			wantIndex: "idx_messages_session_timestamp",
		},
		{
			name: "active source uuid lookup",
			sql: `SELECT EXISTS(
				SELECT 1 FROM messages
				WHERE source_uuid = ? AND source_uuid != '' AND session_id = ?
			)`,
			args:      []any{"uuid-1", "s1"},
			wantIndex: "idx_messages_source_uuid",
		},
		{
			name: "tail repository touches by message id",
			sql: `SELECT message_id, COALESCE(call_index, 0), COALESCE(repository_touches, '')
				FROM tool_calls
				WHERE message_id IN (?, ?)
				  AND repository_touches IS NOT NULL AND repository_touches != ''`,
			args:      []any{1, 2},
			wantIndex: "idx_tool_calls_message",
		},
		{
			name: "web search response messages",
			sql: `SELECT id, ordinal, COALESCE(token_usage, '')
				FROM messages
				WHERE session_id = ? AND claude_message_id = ? AND claude_message_id != ''`,
			args:      []any{"s1", "msg_1"},
			wantIndex: "idx_messages_session_claude_msg",
		},
		{
			name: "web search tool calls by message id",
			sql: `SELECT DISTINCT COALESCE(tool_use_id, '')
				FROM tool_calls
				WHERE message_id IN (?, ?)
				  AND tool_name = 'WebSearch' AND tool_use_id IS NOT NULL AND tool_use_id != ''`,
			args:      []any{1, 2},
			wantIndex: "idx_tool_calls_message",
		},
		{
			name: "tool call lookup by tool_use_id",
			sql: `SELECT tc.tool_name, tc.call_index, m.id, m.ordinal, COALESCE(m.claude_message_id, '')
				FROM tool_calls tc
				JOIN messages m ON m.id = tc.message_id
				WHERE tc.session_id = ? AND tc.tool_use_id = ? AND tc.tool_use_id IS NOT NULL
				ORDER BY m.ordinal ASC
				LIMIT 1`,
			args:      []any{"s1", "toolu_1"},
			wantIndex: "idx_tool_calls_session_tool_use",
		},
	}

	for _, tc := range queries {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rows, err := d.Reader().QueryContext(ctx, "EXPLAIN QUERY PLAN "+tc.sql, tc.args...)
			require.NoError(t, err)
			defer rows.Close()
			plan := strings.Join(coretest.ExplainQueryPlanDetails(t, rows), "\n")
			assert.Contains(t, plan, tc.wantIndex, "plan:\n%s", plan)
			assert.NotContains(t, plan, "SCAN messages", "plan:\n%s", plan)
			assert.NotContains(t, plan, "SCAN tool_calls", "plan:\n%s", plan)
		})
	}
}
