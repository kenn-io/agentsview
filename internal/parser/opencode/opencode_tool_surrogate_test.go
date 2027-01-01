package opencode

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestExtractOpenCodeToolCallSanitizesLoneSurrogateInput(t *testing.T) {
	t.Parallel()

	data := `{"callID":"call-1","tool":"read","state":{"status":"completed","input":{"path":"a\ud83db"}}}`
	tc := extractOpenCodeToolCall(t.Context(), data, "")
	assert.Equal(t, "read", tc.ToolName)
	assert.True(t, jsontext.Value(tc.InputJSON).IsValid(), "got %q", tc.InputJSON)
}
