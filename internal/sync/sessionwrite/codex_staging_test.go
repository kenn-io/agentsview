package sessionwrite

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestCodexStagingReservesComparisonSpace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	free, ok, err := stagingDirFreeBytes(dir)
	require.NoError(t, err)
	if !ok {
		t.Skip("filesystem does not report capacity")
	}
	// The staged events alone would fit, but a second copy plus indexes would not.
	require.ErrorContains(t, checkCodexStagingSpace(dir, int64(free/2)), "need at least")
}

func TestCodexStagingBlockedContentNeverEntersScratch(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sink, err := NewCodexStagingSink(t.Context(), dir, map[string]bool{"Bash": true})
	require.NoError(t, err)
	defer func() { require.NoError(t, sink.Close()) }()

	sink.AppendMessage(parser.ParsedMessage{ToolCalls: []parser.ParsedToolCall{{
		ToolUseID: "call_secret",
		ToolName:  "exec_command",
		Category:  "Bash",
	}}})
	const secret = "AKIA7QHWN2DKR4FYPLJM blocked payload"
	sink.AppendToolResultEvent(t.Context(), "call_secret", nil, parser.ParsedToolResultEvent{
		ToolUseID: "call_secret",
		Source:    "function_call_output",
		Content:   secret,
	})
	require.NoError(t, sink.Err())

	var content string
	var length, blanked int
	require.NoError(t, sink.Scratch.QueryRowContext(t.Context(),
		`SELECT content, content_length, blanked FROM stage_events LIMIT 1`,
	).Scan(&content, &length, &blanked))
	require.Empty(t, content)
	require.Equal(t, len(secret), length)
	require.Equal(t, 1, blanked)

	raw, err := os.ReadFile(sink.path)
	require.NoError(t, err)
	require.NotContains(t, string(raw), secret,
		"blocked raw content must not be recoverable from scratch storage")
}

// TestCodexStagingDropsOrphanResultEvents pins the staged sink's
// bounded-memory contract for tool-result events whose call never
// registered a message-model position. parser.ParseResult carries no
// ToolCallUpdates field, so every full-parse consumer discards such
// events; the staged sink must not retain their content on the way to
// being discarded, since that content is an uncloned reference into the
// source line's backing buffer and can be arbitrarily large.
func TestCodexStagingDropsOrphanResultEvents(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sink, err := NewCodexStagingSink(t.Context(), dir, nil)
	require.NoError(t, err)
	defer func() { require.NoError(t, sink.Close()) }()

	large := strings.Repeat("orphan output ", 1000)
	sink.AppendToolResultEvent(t.Context(), "call_never_registered", nil,
		parser.ParsedToolResultEvent{
			ToolUseID: "call_never_registered",
			Source:    "function_call_output",
			Content:   large,
		},
	)
	require.NoError(t, sink.Err())

	assert.Empty(t, sink.ToolCallUpdates(),
		"an orphan event must not be retained in the collecting "+
			"sink's toolCallUpdates, which no full-parse consumer reads")

	var rowCount int
	require.NoError(t, sink.Scratch.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM stage_events`,
	).Scan(&rowCount))
	assert.Zero(t, rowCount, "an orphan event must not be staged either")
}
