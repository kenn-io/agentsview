package goose

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGooseEditorView(t *testing.T) {
	call, ok := gooseParseToolCall(t.Context(), gjson.Parse(`{"id":"read","toolCall":{"status":"success","value":{"name":"developer__text_editor","arguments":{"command":"view","path":"a.go"}}}}`))
	require.True(t, ok)
	assert.Equal(t, "Read", call.Category)
}
