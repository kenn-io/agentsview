package gemini

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGeminiCommandExpansion(t *testing.T) {
	rows := parseGeminiMessage(gjson.Parse(`{"type":"user","displayContent":"/init","content":[{"text":"Initialize the project"}]}`), 0)
	require.Len(t, rows, 1)
	assert.Equal(t, "Initialize the project", rows[0].Content)
}
