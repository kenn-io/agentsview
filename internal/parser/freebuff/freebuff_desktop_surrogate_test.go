package freebuff

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildFreebuffDesktopMessageSanitizesLoneSurrogateToolInput(t *testing.T) {
	t.Parallel()

	row := freebuffDesktopMessageRow{
		seq:       1,
		role:      "assistant",
		ts:        1760000000000,
		partsJSON: `[{"kind":"tool","id":"t1","toolName":"read","input":{"path":"a\ud83db"}}]`,
	}
	msg := buildFreebuffDesktopMessage("thread-1", row, 0)
	require.Len(t, msg.ToolCalls, 1)
	assert.True(t, jsontext.Value(msg.ToolCalls[0].InputJSON).IsValid(), "got %q", msg.ToolCalls[0].InputJSON)
}
