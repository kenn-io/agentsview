package openclaw

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/usagefacts"
)

func TestOpenClawKeepsRecordedCost(t *testing.T) {
	t.Parallel()
	path, _ := writeOpenClawTestFile(t, "main",
		`{"type":"session","version":3,"id":"rc-1","timestamp":"2026-04-30T12:00:00Z","cwd":"/home/user/proj"}`,
		`{"type":"message","id":"u1","timestamp":"2026-04-30T12:00:01Z","message":{"role":"user","content":[{"type":"text","text":"do a thing"}],"timestamp":"2026-04-30T12:00:01Z"}}`,
		`{"type":"message","id":"a1","timestamp":"2026-04-30T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"done"}],"timestamp":"2026-04-30T12:00:02Z","provider":"openrouter","model":"vendor/some-model","usage":{"input":3,"output":91,"cacheRead":0,"cacheWrite":9612,"cost":{"input":0.000009,"output":0.001365,"cacheRead":0,"cacheWrite":0.036045,"total":0.042,"totalOrigin":"provider-billed"}}}}`,
	)
	_, msgs, err := parseOpenClawSessionForTest(t, path, "", "test")
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	parsertest.RequireRecordedCost(t, msgs[1], 42_000)
	assert.Equal(t, int64(9612),
		usagefacts.ParseTokenUsage(string(msgs[1].TokenUsage)).CacheCreationTokens)
}

func TestQClawKeepsRecordedCost(t *testing.T) {
	t.Parallel()
	path, _ := writeQClawTestFile(t, "main",
		`{"type":"session","version":3,"id":"rc-q","timestamp":"2026-04-30T12:00:00Z","cwd":"/home/user/proj"}`,
		`{"type":"message","id":"u1","timestamp":"2026-04-30T12:00:01Z","message":{"role":"user","content":[{"type":"text","text":"do a thing"}],"timestamp":"2026-04-30T12:00:01Z"}}`,
		`{"type":"message","id":"a1","timestamp":"2026-04-30T12:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"done"}],"timestamp":"2026-04-30T12:00:02Z","model":"vendor/some-model","usage":{"input":3,"output":91,"cost":{"total":0.0042}}}}`,
	)
	_, msgs, err := parseQClawSessionForTest(t, path, "", "test")
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	parsertest.RequireRecordedCost(t, msgs[1], 4_200)
}
