package freebuff

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/jsonutil"
)

func TestBuildFreebuffDesktopMessageSanitizesLoneSurrogateToolInput(t *testing.T) {
	t.Parallel()

	row := freebuffDesktopMessageRow{
		seq:       1,
		role:      "assistant",
		ts:        1760000000000,
		partsJSON: `[{"kind":"tool","id":"t1","toolName":"read","input":{"path":"a\ud83db"}}]`,
	}
	msg, err := buildFreebuffDesktopMessage("thread-1", row, 0)
	require.NoError(t, err)
	require.Len(t, msg.ToolCalls, 1)
	assert.True(t, jsontext.Value(msg.ToolCalls[0].InputJSON).IsValid(), "got %q", msg.ToolCalls[0].InputJSON)
}

func TestFreebuffDesktopRejectsDamagedToolCallIDs(t *testing.T) {
	t.Parallel()

	row := freebuffDesktopMessageRow{
		seq:       1,
		role:      "assistant",
		ts:        1760000000000,
		partsJSON: `[{"kind":"tool","id":"call-\ud83d","toolName":"read","input":{}}]`,
	}
	_, err := buildFreebuffDesktopMessage("thread-1", row, 0)
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)

	_, err = decodeFreebuffDesktopHarnessState(`{"sessionState":{"mainAgentState":{"messageHistory":[{"role":"tool","toolCallId":"call-\ud83e","content":["ok"]}]}}}`)
	require.ErrorIs(t, err, jsonutil.ErrInvalidStrictString)
}
