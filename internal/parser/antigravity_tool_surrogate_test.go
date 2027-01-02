package parser

import (
	"encoding/json/jsontext"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAntigravityToolCallSanitizesLoneSurrogateInputJSON(t *testing.T) {
	t.Parallel()
	call := AntigravityToolCall("call-1", "read_file", `{"file_path":"a-\ud83d.txt"}`)
	assert.True(t, jsontext.Value(call.InputJSON).IsValid(), "InputJSON must be strictly valid JSON: %s", call.InputJSON)
	assert.Contains(t, call.InputJSON, "\ufffd")
}
