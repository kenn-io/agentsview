package parser

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type cancelOnErrCheckContext struct {
	context.Context
	cancel    context.CancelFunc
	mu        sync.Mutex
	remaining int
}

func newCancelOnErrCheckContext(
	t *testing.T, checks int,
) context.Context {
	t.Helper()
	base, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	return &cancelOnErrCheckContext{
		Context: base, cancel: cancel, remaining: checks,
	}
}

func (ctx *cancelOnErrCheckContext) Err() error {
	ctx.mu.Lock()
	if ctx.remaining > 0 {
		ctx.remaining--
		if ctx.remaining == 0 {
			ctx.cancel()
		}
	}
	ctx.mu.Unlock()
	return ctx.Context.Err()
}

func TestJSONLProviderFingerprintStopsAfterContextCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.jsonl")
	require.NoError(t, os.WriteFile(
		path, []byte(strings.Repeat("x", 256*1024)), 0o600,
	))
	for _, agent := range []AgentType{AgentClaude, AgentCodex} {
		t.Run(string(agent), func(t *testing.T) {
			provider, ok := NewProvider(agent, ProviderConfig{})
			require.True(t, ok)
			ctx := newCancelOnErrCheckContext(t, 4)

			_, err := provider.Fingerprint(ctx, SourceRef{
				Provider: agent,
				Opaque:   MaterializedFileSource{Path: path},
			})

			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestClaudeCanceledHeadSniffIsNotCached(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fork.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(
		`{"type":"user","uuid":"root","parentUuid":null,"sessionKind":"bg"}`+"\n",
	), 0o600))

	_, err := claudeSniffHead(newCancelOnErrCheckContext(t, 3), path)
	require.ErrorIs(t, err, context.Canceled)

	sniff, err := claudeSniffHead(t.Context(), path)
	require.NoError(t, err)
	assert.True(t, sniff.ok)
	assert.True(t, sniff.rootIsBG)
	assert.Equal(t, "root", sniff.rootUUID)
}

func TestClaudeDAGPostProcessingStopsAfterContextCancellation(t *testing.T) {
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
		newCancelOnErrCheckContext(t, 2), entries, "session", "project", "machine", "",
		FileInfo{}, nil, time.Time{}, time.Time{}, claudeSessionMeta{}, false,
	)
	require.ErrorIs(t, err, context.Canceled)
}

func TestClaudeSubtreeUserTurnsStopsAfterContextCancellation(t *testing.T) {
	entries := make([]dagEntry, 1024)
	children := make(map[string][]int, len(entries))
	for i := range entries {
		entries[i] = dagEntry{uuid: fmt.Sprintf("entry-%d", i), entryType: "assistant"}
		if i > 0 {
			children[entries[i-1].uuid] = []int{i}
		}
	}
	// Four checks traverse the tree; the fifth cancels during counting.
	turns, channel, err := subtreeBranchWeightsContext(newCancelOnErrCheckContext(t, 5), entries, children, 0)

	require.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, turns, "counting must stop before returning completed counts")
	assert.Nil(t, channel, "counting must stop before returning completed counts")
}

func TestCodexPostReadUsageAccumulationStopsAfterContextCancellation(t *testing.T) {
	// Ordinal normalization now lives in the sink's Finalize; the post-read
	// work the parser still owns is the per-message usage accumulation.
	messages := make([]ParsedMessage, 1024)
	for i := range messages {
		messages[i] = ParsedMessage{Ordinal: i, HasOutputTokens: true, OutputTokens: 1}
	}
	ctx := newCancelOnErrCheckContext(t, 3)

	err := accumulateMessageTokenUsageContext(ctx, &ParsedSession{}, messages)

	require.ErrorIs(t, err, context.Canceled)
}

func TestClaudeWebSearchCollectionStopsAfterContextCancellation(t *testing.T) {
	entries := make([]dagEntry, 1024)
	for i := range entries {
		entries[i] = dagEntry{
			entryType: "user",
			line:      `{"message":{"content":[]},"toolUseResult":{"searchCount":1}}`,
		}
	}

	_, err := collectClaudeWebSearchCountsContext(
		newCancelOnErrCheckContext(t, 2), entries,
	)

	require.ErrorIs(t, err, context.Canceled)
}

func TestClaudeWebSearchAnnotationStopsAfterContextCancellation(t *testing.T) {
	messages := make([]ParsedMessage, 1024)
	for i := range messages {
		messages[i] = ParsedMessage{
			TokenUsage: json.RawMessage(`{"input_tokens":1,"output_tokens":1}`),
			ToolCalls: []ParsedToolCall{{
				ToolName:  claudeWebSearchToolName,
				ToolUseID: "search",
			}},
		}
	}

	err := annotateClaudeWebSearchRequestsContext(
		newCancelOnErrCheckContext(t, 2), messages,
		map[string]int{"search": 1},
	)

	require.ErrorIs(t, err, context.Canceled)
}

func TestUsageEventTokenAggregateStopsAfterContextCancellation(t *testing.T) {
	events := make([]ParsedUsageEvent, 1024)

	_, _, _, _, err := UsageEventTokenAggregateContext(
		newCancelOnErrCheckContext(t, 2), events,
	)

	require.ErrorIs(t, err, context.Canceled)
}

func TestTokenCoverageStopsAfterContextCancellation(t *testing.T) {
	messages := make([]ParsedMessage, 1024)

	_, _, err := (&ParsedSession{}).TokenCoverageContext(
		newCancelOnErrCheckContext(t, 2), messages,
	)

	require.ErrorIs(t, err, context.Canceled)
}

// A canceled capture must stop between a header scan's underlying reads rather
// than finish scanning an unbounded run of blank lines. Both scans read through
// one wrapper in readWith, but each returns its own scanner's error, so the
// rows fail on different mistakes: swallowing the tolerant reader's error fails
// only "tolerant primary", and swallowing the strict scanner's error fails only
// "strict parent". The check counts place the cancellation inside each scan.
// The primary cancels at its scan's second read (plan start, readWith, first
// read, second read). The parent's scan comes after the sibling and stored-path
// probes, so its count is 6 (plan start, primary readWith, primary read,
// sibling probe, stored-path probe, parent's first read), which cancels it at
// its first read.
// errOnceContext reports context.Canceled from exactly its nth Err check and
// nil before and after, so only the read that observed it can carry the
// cancellation to the caller: a later check cannot stand in for an error the
// scan swallowed.
type errOnceContext struct {
	context.Context
	mu        sync.Mutex
	remaining int
}

func (ctx *errOnceContext) Err() error {
	ctx.mu.Lock()
	defer ctx.mu.Unlock()
	ctx.remaining--
	if ctx.remaining == 0 {
		return context.Canceled
	}
	return nil
}

// errCheckCounter counts Err checks without canceling.
type errCheckCounter struct {
	context.Context
	mu     sync.Mutex
	checks int
}

func (ctx *errCheckCounter) Err() error {
	ctx.mu.Lock()
	ctx.checks++
	ctx.mu.Unlock()
	return ctx.Context.Err()
}

func TestPiRawCaptureHeaderScanStopsAfterContextCancellation(t *testing.T) {
	blanks := strings.Repeat("\n", 256*1024)
	for _, tc := range []struct {
		name   string
		checks int
		// once reports the cancellation only to the check that observes it.
		once  bool
		write func(t *testing.T, root string) string
	}{
		{"tolerant primary", 4, false, func(t *testing.T, root string) string {
			t.Helper()
			child := filepath.Join(root, "child.jsonl")
			writePiRawFixture(t, child, blanks+`{"type":"session","id":"child"}`+"\n")
			return child
		}},
		// The parent holds no header, so nothing after its scan reads a file
		// identity that could report the cancellation the scan observed.
		{"strict parent", 6, true, func(t *testing.T, root string) string {
			t.Helper()
			parent := filepath.Join(root, "other", "parent.jsonl")
			writePiRawFixture(t, parent, blanks)
			child := filepath.Join(root, "child.jsonl")
			writePiRawFixture(t, child,
				`{"type":"session","id":"child","parentSession":`+
					strconv.Quote(parent)+"}\n")
			return child
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			child := tc.write(t, root)
			provider, ok := NewProvider(AgentPi, ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			sources, err := RawCaptureSourcesForChangedPath(
				t.Context(), provider, ChangedPathRequest{Path: child},
			)
			require.NoError(t, err)
			require.Len(t, sources, 1)

			ctx := newCancelOnErrCheckContext(t, tc.checks)
			if tc.once {
				ctx = &errOnceContext{Context: t.Context(), remaining: tc.checks}
			}
			_, _, err = ResolveRawCapturePlan(ctx, provider, sources[0])

			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

// Capture reruns local parent selection after planning, reading files that
// capture itself never scans, such as a parent outside the configured root.
// That scan stops at cancellation and capture reports it.
func TestPiRawCaptureLocalParentSelectionStopsAfterContextCancellation(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	parent := filepath.Join(base, "outside", "parent.jsonl")
	child := filepath.Join(root, "child.jsonl")
	writePiRawFixture(t, child,
		`{"type":"session","id":"child","parentSession":`+strconv.Quote(parent)+"}\n")
	provider, ok := NewProvider(AgentPi, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := RawCaptureSourcesForChangedPath(
		t.Context(), provider, ChangedPathRequest{Path: child},
	)
	require.NoError(t, err)
	require.Len(t, sources, 1)
	// Without the parent, only capture's own checks run; any check beyond them
	// belongs to the selection scan of the parent written next.
	counter := &errCheckCounter{Context: t.Context()}
	_, _, err = ResolveRawCapturePlan(counter, provider, sources[0])
	require.NoError(t, err)
	writePiRawFixture(t, parent, strings.Repeat("\n", 4<<20))

	_, _, err = ResolveRawCapturePlan(
		newCancelOnErrCheckContext(t, counter.checks+2), provider, sources[0],
	)

	require.ErrorIs(t, err, context.Canceled)
}
