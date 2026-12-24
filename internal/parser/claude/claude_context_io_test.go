package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestClaudeCanceledHeadSniffIsNotCached(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "fork.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(
		`{"type":"user","uuid":"root","parentUuid":null,"sessionKind":"bg"}`+"\n",
	), 0o600))

	_, err := claudeSniffHead(testkit.NewCancelOnErrCheckContext(t, 3), path)
	require.ErrorIs(t, err, context.Canceled)

	sniff, err := claudeSniffHead(t.Context(), path)
	require.NoError(t, err)
	assert.True(t, sniff.ok)
	assert.True(t, sniff.rootIsBG)
	assert.Equal(t, "root", sniff.rootUUID)
}

func TestClaudeDAGPostProcessingStopsAfterContextCancellation(t *testing.T) {
	t.Parallel()
	entries := make([]dagEntry, 1024)
	for i := range entries {
		parent := ""
		if i > 0 {
			parent = fmt.Sprintf("entry-%d", i-1)
		}
		entries[i] = dagEntry{
			uuid: fmt.Sprintf("entry-%d", i), parentUuid: parent,
			entryType: "user", line: `{"type":"user","message":{"content":"x"}}`,
		}
	}
	_, _, err := parseDAG(
		testkit.NewCancelOnErrCheckContext(t, 2), entries, "session", "project", "machine", "",
		parser.FileInfo{}, nil, time.Time{}, time.Time{}, claudeSessionMeta{}, false,
	)
	require.ErrorIs(t, err, context.Canceled)
}

func TestClaudeSubtreeUserTurnsStopsAfterContextCancellation(t *testing.T) {
	t.Parallel()
	entries := make([]dagEntry, 1024)
	children := make(map[string][]int, len(entries))
	for i := range entries {
		entries[i] = dagEntry{uuid: fmt.Sprintf("entry-%d", i), entryType: "assistant"}
		if i > 0 {
			children[entries[i-1].uuid] = []int{i}
		}
	}
	// Four checks traverse the tree; the fifth cancels during counting.
	turns, channel, err := subtreeBranchWeightsContext(testkit.NewCancelOnErrCheckContext(t, 5), entries, children, 0)

	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, turns, "counting must stop before returning completed counts")
	assert.Nil(t, channel, "counting must stop before returning completed counts")
}

func TestClaudeWebSearchCollectionStopsAfterContextCancellation(t *testing.T) {
	t.Parallel()
	entries := make([]dagEntry, 1024)
	for i := range entries {
		entries[i] = dagEntry{
			entryType: "user",
			line:      `{"message":{"content":[]},"toolUseResult":{"searchCount":1}}`,
		}
	}

	_, err := collectClaudeWebSearchCountsContext(
		testkit.NewCancelOnErrCheckContext(t, 2), entries,
	)

	require.ErrorIs(t, err, context.Canceled)
}

func TestClaudeWebSearchAnnotationStopsAfterContextCancellation(t *testing.T) {
	t.Parallel()
	messages := make([]parser.ParsedMessage, 1024)
	for i := range messages {
		messages[i] = parser.ParsedMessage{
			TokenUsage: json.RawMessage(`{"input_tokens":1,"output_tokens":1}`),
			ToolCalls: []parser.ParsedToolCall{{
				ToolName:  claudeWebSearchToolName,
				ToolUseID: "search",
			}},
		}
	}

	err := annotateClaudeWebSearchRequestsContext(
		testkit.NewCancelOnErrCheckContext(t, 2), messages,
		map[string]int{"search": 1},
	)

	require.ErrorIs(t, err, context.Canceled)
}
