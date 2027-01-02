package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSessionCopyDetachesSubagents(t *testing.T) {
	msgs := []Message{{ToolCalls: []ToolCall{{
		SubagentSessionID: "child", ResultEvents: []ToolResultEvent{{SubagentSessionID: "child"}},
	}}}}
	copied := sessionCopyWrite(Session{}, "copy", msgs).Messages[0].ToolCalls[0]
	assert.Empty(t, copied.SubagentSessionID)
	require.Len(t, copied.ResultEvents, 1)
	assert.Empty(t, copied.ResultEvents[0].SubagentSessionID)
	assert.Equal(t, "child", msgs[0].ToolCalls[0].SubagentSessionID)
	assert.Equal(t, "child", msgs[0].ToolCalls[0].ResultEvents[0].SubagentSessionID)
}
