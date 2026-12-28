package icodemate

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestIcodemateStopSequenceTermination(t *testing.T) {
	// Only Claude Code was observed writing the "<synthetic>" notice. Other
	// producers of this transcript format keep the generic reading.
	path := filepath.Join(t.TempDir(), "project", "stop.jsonl")
	testkit.WriteSourceFile(t, path, `{"type":"user","uuid":"u1","timestamp":"2024-01-01T10:00:00Z","message":{"role":"user","content":"Summarize the open issues"}}`+"\n"+
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","timestamp":"2024-01-01T10:00:02Z","message":{"id":"msg_a1","role":"assistant","model":"<synthetic>","stop_reason":"stop_sequence","content":[{"type":"text","text":"Not logged in."}]}}`+"\n")
	results, _, err := parseIcodemateCLISession(t.Context(), path, "project", "local", nil)
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.Equal(t, parser.TerminationClean, results[0].Session.TerminationStatus)
}

func TestIcodemateCLIS3ListingFailure(t *testing.T) {
	parsertest.CheckS3ListingFailure(t, parser.AgentIcodemate, "/proj/11111111-1111-4111-8111-111111111111.jsonl", newTestProvider)
}
