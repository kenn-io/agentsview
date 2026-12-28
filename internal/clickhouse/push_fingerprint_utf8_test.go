package clickhouse

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

func TestFingerprintsAcceptBrokenToolName(t *testing.T) {
	t.Parallel()
	message := func(tool string) []db.Message {
		return []db.Message{{SessionID: "s1", Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: tool, ToolUseID: "call"}}}}
	}
	broken, err := hashJSON("s1", message("Ba\xffsh"))
	require.NoError(t, err)
	plain, err := hashJSON("s1", message("Bash"))
	require.NoError(t, err)
	assert.NotEqual(t, plain, broken)
	rows, err := messageRowsFingerprints(message("Ba\xffsh"), nil, 1)
	require.NoError(t, err)
	assert.NotEmpty(t, rows[0])
}
