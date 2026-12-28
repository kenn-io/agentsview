package pi

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/usagefacts"
)

func TestPiKeepsRecordedCost(t *testing.T) {
	t.Parallel()
	header := `{"type":"session","id":"rc-sess","timestamp":"2025-01-01T10:00:00Z","cwd":"/tmp"}` + "\n"
	priced := `{"type":"message","id":"a1","timestamp":"2025-01-01T10:00:01Z","message":{"role":"assistant","content":"one","model":"claude-opus-4-5","usage":{"input":100,"output":50,"cacheRead":10,"cacheWrite":0,"cost":{"input":0.0005,"output":0.00125,"cacheRead":0.000005,"cacheWrite":0,"total":0.001755}}}}` + "\n"
	custom := `{"type":"message","id":"a2","timestamp":"2025-01-01T10:00:02Z","message":{"role":"assistant","content":"two","model":"my-local-model","usage":{"input":10,"output":5,"cost":{"input":0,"output":0,"total":0}}}}` + "\n"
	noCost := `{"type":"message","id":"a3","timestamp":"2025-01-01T10:00:03Z","message":{"role":"assistant","content":"three","model":"claude-opus-4-5","usage":{"input":1,"output":1}}}`

	_, msgs := runPiParserTest(t, header+priced+custom+noCost)
	require.Len(t, msgs, 3)
	parsertest.RequireRecordedCost(t, msgs[0], 1_755)
	parsertest.RequireRecordedCost(t, msgs[1], 0)
	_, ok := msgs[2].RecordedCost()
	assert.False(t, ok, "a message without usage.cost records no cost")
	// The recorded cost leaves the token counters intact.
	usage := usagefacts.ParseTokenUsage(string(msgs[0].TokenUsage))
	assert.Equal(t, int64(100), usage.InputTokens)
	assert.Equal(t, int64(50), usage.OutputTokens)
	assert.Equal(t, int64(10), usage.CacheReadTokens)
}
