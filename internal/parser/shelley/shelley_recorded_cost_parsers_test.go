package shelley

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/usagefacts"
)

func TestShelleyKeepsGatewayCost(t *testing.T) {
	t.Parallel()
	var msg parser.ParsedMessage
	applyShelleyUsage(&msg,
		`{"input_tokens":12,"cache_creation_input_tokens":0,"cache_read_input_tokens":3,`+
			`"output_tokens":7,"cost_usd":0.0123456,"model":"claude-sonnet-4-6"}`, "")
	parsertest.RequireRecordedCost(t, msg, 12_346)
	usage := usagefacts.ParseTokenUsage(string(msg.TokenUsage))
	assert.Equal(t, int64(12), usage.InputTokens)
	assert.Equal(t, int64(7), usage.OutputTokens)
	assert.Equal(t, "claude-sonnet-4-6", msg.Model)
}

func TestShelleyKeepsChargedRowWithoutTokens(t *testing.T) {
	t.Parallel()
	_, dbPath, db := newShelleyTestDB(t)
	seedShelleyConversation(
		t, db, "cRC1", "charged", "/home/user/dev/app",
		"claude-sonnet-4-6", "", true,
		"2026-06-15T10:00:00Z", "2026-06-15T10:00:40Z",
	)
	seedShelleyMessage(t, db, "cRC1", 1, 1, "user",
		`{"Role":0,"Content":[{"Type":2,"Text":"go"}]}`,
		"", "", "2026-06-15T10:00:00Z")
	seedShelleyMessage(t, db, "cRC1", 2, 1, "error", `{not json`, "",
		`{"input_tokens":0,"output_tokens":0,"cost_usd":0.25,"model":"custom-model"}`,
		"2026-06-15T10:00:40Z")
	seedShelleyMessage(t, db, "cRC1", 3, 1, "error", `{not json`, "",
		`{"input_tokens":0,"output_tokens":0,"cost_usd":0,"model":"custom-model"}`,
		"2026-06-15T10:00:41Z")
	info, err := os.Stat(dbPath)
	require.NoError(t, err)
	result, err := parseShelleyConversationDirectForTest(t, dbPath, "cRC1", "m", info)
	require.NoError(t, err)
	require.NotNil(t, result)

	require.Len(t, result.Messages, 2, "the charged row is kept; the all-zero row is not")
	charged := result.Messages[1]
	parsertest.RequireRecordedCost(t, charged, 250_000)
	assert.Equal(t, "custom-model", charged.Model)
	assert.False(t, charged.HasContextTokens, "no token counts are known")
	assert.False(t, charged.HasOutputTokens, "no token counts are known")
}
