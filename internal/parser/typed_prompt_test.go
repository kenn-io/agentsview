package parser

import (
	"bytes"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const typedCorpus = "testdata/data-version-corpus/"

func firstRecordEnd(t *testing.T, path string) int64 {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return int64(bytes.IndexByte(data, '\n') + 1)
}

func TestGeminiCommandExpansion(t *testing.T) {
	rows := parseGeminiMessage(gjson.Parse(`{"type":"user","displayContent":"/init","content":[{"text":"Initialize the project"}]}`), 0)
	require.Len(t, rows, 1)
	assert.Equal(t, "Initialize the project", rows[0].Content)
}
