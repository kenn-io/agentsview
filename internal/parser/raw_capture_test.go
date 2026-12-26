package parser

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type rawCaptureTestProvider struct {
	ProviderBase
	plan   RawCapturePlan
	err    error
	called bool
}

func (p *rawCaptureTestProvider) Parse(
	context.Context,
	ParseRequest,
) (ParseOutcome, error) {
	return ParseOutcome{}, nil
}

func (p *rawCaptureTestProvider) PlanRawCapture(
	_ context.Context,
	_ SourceRef,
) (RawCapturePlan, error) {
	p.called = true
	return p.plan, p.err
}

type rawCaptureUndeclaredProvider struct {
	ProviderBase
}

type streamingRawCaptureTestProvider struct {
	rawCaptureTestProvider
	sources     []SourceRef
	complete    bool
	streamCalls int
}

func (p *streamingRawCaptureTestProvider) DiscoverRawCaptureSourcesEach(
	_ context.Context,
	yield func(SourceRef) error,
) (bool, error) {
	p.streamCalls++
	for _, source := range p.sources {
		if err := yield(source); err != nil {
			return false, err
		}
	}
	return p.complete, nil
}

func (p *streamingRawCaptureTestProvider) RawCaptureSourcesForChangedPath(
	context.Context,
	ChangedPathRequest,
) ([]SourceRef, error) {
	return nil, nil
}

func (p *rawCaptureUndeclaredProvider) Parse(
	context.Context,
	ParseRequest,
) (ParseOutcome, error) {
	return ParseOutcome{}, nil
}

func rawCaptureTestCapabilities() Capabilities {
	return Capabilities{RawCapture: RawCaptureCapabilities{
		Support:  CapabilitySupported,
		Shape:    RawCaptureShapeFiles,
		Append:   RawCaptureAppendOne,
		Snapshot: RawCaptureSnapshotNone,
	}}
}

func TestStreamRawCaptureSourcesUsesProviderStreamWithoutCollecting(t *testing.T) {
	t.Parallel()
	provider := &streamingRawCaptureTestProvider{
		sources: []SourceRef{
			{Provider: AgentClaude, Key: "a"},
			{Provider: AgentClaude, Key: "b"},
		},
		complete: true,
	}
	provider.Def = AgentDef{Type: AgentClaude}
	provider.Caps = rawCaptureTestCapabilities()
	var got []string

	complete, err := StreamRawCaptureSources(
		t.Context(), provider, func(source SourceRef) error {
			got = append(got, source.Key)
			return nil
		},
	)

	require.NoError(t, err)
	assert.True(t, complete)
	assert.Equal(t, []string{"a", "b"}, got)
	assert.Equal(t, 1, provider.streamCalls)
}

func TestDiscoverRawCaptureSourcesCollectsProviderStream(t *testing.T) {
	t.Parallel()
	provider := &streamingRawCaptureTestProvider{
		sources: []SourceRef{
			{Provider: AgentClaude, Key: "a"},
			{Provider: AgentClaude, Key: "b"},
		},
		complete: true,
	}
	provider.Def = AgentDef{Type: AgentClaude}
	provider.Caps = rawCaptureTestCapabilities()

	discovery, err := DiscoverRawCaptureSources(t.Context(), provider)

	require.NoError(t, err)
	assert.True(t, discovery.Complete)
	assert.Equal(t, []SourceRef{
		{Provider: AgentClaude, Key: "a"},
		{Provider: AgentClaude, Key: "b"},
	}, discovery.Sources)
	assert.Equal(t, 1, provider.streamCalls)
}

func canonicalRawCaptureTestPath(t *testing.T, path string) string {
	t.Helper()
	canonical, err := filepath.EvalSymlinks(path)
	require.NoError(t, err)
	return canonical
}

func TestResolveRawCapturePlanLeavesUnsupportedProviderUntouched(t *testing.T) {
	t.Parallel()
	provider := &rawCaptureTestProvider{
		Def: AgentDef{Type: AgentClaude},
	}

	plan, ok, err := ResolveRawCapturePlan(t.Context(), provider, SourceRef{
		Provider: AgentClaude,
		Key:      "source-1",
	})

	require.NoError(t, err)
	assert.False(t, ok)
	assert.Empty(t, plan)
	assert.False(t, provider.called, "unsupported capability must not invoke the planner")
}

func TestResolveRawCapturePlanRequiresDeclaredInterface(t *testing.T) {
	t.Parallel()
	provider := &rawCaptureUndeclaredProvider{
		Def:  AgentDef{Type: AgentClaude},
		Caps: rawCaptureTestCapabilities(),
	}

	_, ok, err := ResolveRawCapturePlan(t.Context(), provider, SourceRef{
		Provider: AgentClaude,
		Key:      "source-1",
	})

	require.Error(t, err)
	assert.False(t, ok)
	assert.ErrorIs(t, err, ErrUnsupportedProviderFeature)
}

func TestResolveRawCapturePlanValidatesProviderOwnedPlan(t *testing.T) {
	captureRoot := t.TempDir()
	localPath := filepath.Join(captureRoot, "project", "session.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(localPath), 0o755))
	require.NoError(t, os.WriteFile(localPath, []byte("one\n"), 0o600))

	valid := RawCapturePlan{
		ConfiguredRoot: captureRoot,
		CaptureRoot:    captureRoot,
		SourceKey:      "source-1",
		Entries: []RawCaptureEntry{{
			Path:       "project/session.jsonl",
			LocalPath:  localPath,
			Appendable: true,
		}},
	}

	tests := []struct {
		name       string
		source     SourceRef
		mutatePlan func(*RawCapturePlan)
	}{
		{
			name:   "provider mismatch",
			source: SourceRef{Provider: AgentCodex, Key: "source-1"},
		},
		{
			name:   "absolute logical path",
			source: SourceRef{Provider: AgentClaude, Key: "source-1"},
			mutatePlan: func(plan *RawCapturePlan) {
				plan.Entries[0].Path = "/session.jsonl"
			},
		},
		{
			name:   "parent traversal",
			source: SourceRef{Provider: AgentClaude, Key: "source-1"},
			mutatePlan: func(plan *RawCapturePlan) {
				plan.Entries[0].Path = "../session.jsonl"
			},
		},
		{
			name:   "control character",
			source: SourceRef{Provider: AgentClaude, Key: "source-1"},
			mutatePlan: func(plan *RawCapturePlan) {
				plan.Entries[0].Path = "project/session\x01.jsonl"
			},
		},
		{
			name:   "alternate data stream",
			source: SourceRef{Provider: AgentClaude, Key: "source-1"},
			mutatePlan: func(plan *RawCapturePlan) {
				plan.Entries[0].Path = "project/session.jsonl:secret"
			},
		},
		{
			name:   "Windows reserved component",
			source: SourceRef{Provider: AgentClaude, Key: "source-1"},
			mutatePlan: func(plan *RawCapturePlan) {
				plan.Entries[0].Path = "project/CON.txt"
			},
		},
		{
			name:   "Windows trailing dot",
			source: SourceRef{Provider: AgentClaude, Key: "source-1"},
			mutatePlan: func(plan *RawCapturePlan) {
				plan.Entries[0].Path = "project/session."
			},
		},
		{
			name:   "duplicate logical path",
			source: SourceRef{Provider: AgentClaude, Key: "source-1"},
			mutatePlan: func(plan *RawCapturePlan) {
				plan.Entries = append(plan.Entries, plan.Entries[0])
			},
		},
		{
			name:   "outside capture root",
			source: SourceRef{Provider: AgentClaude, Key: "source-1"},
			mutatePlan: func(plan *RawCapturePlan) {
				outside := filepath.Join(t.TempDir(), "session.jsonl")
				require.NoError(t, os.WriteFile(outside, []byte("two\n"), 0o600))
				plan.Entries[0].LocalPath = outside
			},
		},
		{
			name:   "two appendable entries",
			source: SourceRef{Provider: AgentClaude, Key: "source-1"},
			mutatePlan: func(plan *RawCapturePlan) {
				other := filepath.Join(captureRoot, "project", "other.jsonl")
				require.NoError(t, os.WriteFile(other, []byte("two\n"), 0o600))
				plan.Entries = append(plan.Entries, RawCaptureEntry{
					Path:       "project/other.jsonl",
					LocalPath:  other,
					Appendable: true,
				})
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := valid
			plan.Entries = append([]RawCaptureEntry(nil), valid.Entries...)
			if tt.mutatePlan != nil {
				tt.mutatePlan(&plan)
			}
			provider := &rawCaptureTestProvider{
				Def:  AgentDef{Type: AgentClaude},
				Caps: rawCaptureTestCapabilities(),
				plan: plan,
			}

			_, ok, err := ResolveRawCapturePlan(t.Context(), provider, tt.source)

			require.Error(t, err)
			assert.False(t, ok)
			assert.ErrorIs(t, err, ErrInvalidRawCapturePlan)
		})
	}
}

func TestResolveRawCapturePlanReturnsIndependentValidatedCopy(t *testing.T) {
	t.Parallel()
	captureRoot := t.TempDir()
	localPath := filepath.Join(captureRoot, "session.jsonl")
	require.NoError(t, os.WriteFile(localPath, []byte("one\n"), 0o600))
	provider := &rawCaptureTestProvider{
		Def:  AgentDef{Type: AgentClaude},
		Caps: rawCaptureTestCapabilities(),
		plan: RawCapturePlan{
			ConfiguredRoot: captureRoot,
			CaptureRoot:    captureRoot,
			SourceKey:      "source-1",
			Entries: []RawCaptureEntry{{
				Path:       "session.jsonl",
				LocalPath:  localPath,
				Appendable: true,
			}},
		},
	}

	plan, ok, err := ResolveRawCapturePlan(t.Context(), provider, SourceRef{
		Provider: AgentClaude,
		Key:      "source-1",
	})

	require.NoError(t, err)
	require.True(t, ok)
	require.Len(t, plan.Entries, 1)
	assert.Equal(t, "session.jsonl", plan.Entries[0].Path)
	provider.plan.Entries[0].Path = "mutated.jsonl"
	assert.Equal(t, "session.jsonl", plan.Entries[0].Path)
}

func TestResolveRawCapturePlanRejectsUnknownAppendPolicy(t *testing.T) {
	t.Parallel()
	captureRoot := t.TempDir()
	localPath := filepath.Join(captureRoot, "session.jsonl")
	require.NoError(t, os.WriteFile(localPath, []byte("one\n"), 0o600))
	capabilities := rawCaptureTestCapabilities()
	capabilities.RawCapture.Append = RawCaptureAppendPolicy(99)
	provider := &rawCaptureTestProvider{
		Def:  AgentDef{Type: AgentClaude},
		Caps: capabilities,
		plan: RawCapturePlan{
			ConfiguredRoot: captureRoot,
			CaptureRoot:    captureRoot,
			SourceKey:      "source-1",
			Entries: []RawCaptureEntry{{
				Path:       "session.jsonl",
				LocalPath:  localPath,
				Appendable: true,
			}},
		},
	}

	_, supported, err := ResolveRawCapturePlan(t.Context(), provider, SourceRef{
		Provider: AgentClaude,
		Key:      "source-1",
	})

	require.Error(t, err)
	assert.False(t, supported)
	assert.ErrorIs(t, err, ErrInvalidRawCapturePlan)
}

func TestClaudeProviderPlansAndParsesNestedToolResults(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(root, "project", "session.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(sourcePath), 0o755))
	toolResultPath := filepath.Join(
		root, "project", "session", "tool-results", "batches", "result.txt",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(toolResultPath), 0o755))
	fullOutput := "full nested output\n"
	require.NoError(t, os.WriteFile(toolResultPath, []byte(fullOutput), 0o600))
	resultPathJSON := mustJSONString(t, toolResultPath)
	persistedContentJSON := mustJSONString(t,
		"<persisted-output>\n"+
			"Output too large. Full output saved to: "+toolResultPath+
			"\n\nPreview (first 2KB):\npreview only\n</persisted-output>")
	content := strings.Join([]string{
		`{"type":"user","timestamp":"2024-01-01T00:00:00Z","uuid":"u1","message":{"content":"run it"},"cwd":"/tmp/project"}`,
		`{"type":"assistant","timestamp":"2024-01-01T00:00:01Z","uuid":"a1","parentUuid":"u1","message":{"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"make logs"}}]}}`,
		`{"type":"user","timestamp":"2024-01-01T00:00:02Z","uuid":"u2","parentUuid":"a1","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":` + persistedContentJSON + `,"is_error":false}]},"toolUseResult":{"persistedOutputPath":` + resultPathJSON + `,"persistedOutputSize":19}}`,
	}, "\n")
	require.NoError(t, os.WriteFile(sourcePath, []byte(content), 0o600))
	provider, ok := NewProvider(AgentClaude, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, sources[0])

	require.NoError(t, err)
	require.True(t, supported)
	assert.Equal(t, canonicalRawCaptureTestPath(t, root), plan.ConfiguredRoot)
	assert.Equal(t, canonicalRawCaptureTestPath(t, root), plan.CaptureRoot)
	assert.Equal(t, sources[0].Key, plan.SourceKey)
	require.Len(t, plan.Entries, 2)
	assert.Equal(t, "project/session.jsonl", plan.Entries[0].Path)
	assert.Equal(t, canonicalRawCaptureTestPath(t, sourcePath), plan.Entries[0].LocalPath)
	assert.True(t, plan.Entries[0].Appendable)
	assert.Equal(t, "project/session/tool-results/batches/result.txt", plan.Entries[1].Path)
	assert.Equal(t, canonicalRawCaptureTestPath(t, toolResultPath), plan.Entries[1].LocalPath)
	assert.False(t, plan.Entries[1].Appendable)

	parsed, err := provider.Parse(t.Context(), ParseRequest{Source: sources[0]})
	require.NoError(t, err)
	require.Len(t, parsed.Results, 1)
	messages := parsed.Results[0].Result.Messages
	require.Len(t, messages, 3)
	require.Len(t, messages[2].ToolResults, 1)
	assert.Equal(t, fullOutput, messages[2].ToolResults[0].DecodedContent())
}

func TestCodexProviderPlansTranscriptWithOptionalIndex(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	root := filepath.Join(base, "sessions")
	sourcePath := filepath.Join(
		root,
		"2026", "08", "25",
		"rollout-2026-08-25T10-00-00-11111111-1111-4111-8111-111111111111.jsonl",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(sourcePath), 0o755))
	require.NoError(t, os.WriteFile(sourcePath, []byte("{}\n"), 0o600))
	indexPath := filepath.Join(base, CodexSessionIndexFilename)
	require.NoError(t, os.WriteFile(indexPath, []byte("{}\n"), 0o600))
	provider, ok := NewProvider(AgentCodex, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, sources[0])

	require.NoError(t, err)
	require.True(t, supported)
	assert.Equal(t, canonicalRawCaptureTestPath(t, root), plan.ConfiguredRoot)
	assert.Equal(t, canonicalRawCaptureTestPath(t, base), plan.CaptureRoot)
	assert.Equal(t, sources[0].Key, plan.SourceKey)
	require.Len(t, plan.Entries, 2)
	assert.Equal(t, "session_index.jsonl", plan.Entries[0].Path)
	assert.Equal(t, canonicalRawCaptureTestPath(t, indexPath), plan.Entries[0].LocalPath)
	assert.False(t, plan.Entries[0].Appendable)
	assert.Equal(t, "sessions/2026/08/25/"+filepath.Base(sourcePath), plan.Entries[1].Path)
	assert.Equal(t, canonicalRawCaptureTestPath(t, sourcePath), plan.Entries[1].LocalPath)
	assert.True(t, plan.Entries[1].Appendable)

	require.NoError(t, os.Remove(indexPath))
	plan, supported, err = ResolveRawCapturePlan(t.Context(), provider, sources[0])
	require.NoError(t, err)
	require.True(t, supported)
	require.Len(t, plan.Entries, 1)
	assert.Equal(t, "sessions/2026/08/25/"+filepath.Base(sourcePath), plan.Entries[0].Path)
	assert.True(t, plan.Entries[0].Appendable)
}

func TestCodexReplayParentIDUsesOwningMetadata(t *testing.T) {
	const own = `{"type":"session_meta","payload":{"id":"child"}}`
	const foreignFork = `{"type":"session_meta","payload":{"id":"foreign","forked_from_id":"parent"}}`
	const foreignSubagent = `{"type":"session_meta","payload":{"id":"foreign","source":{"subagent":{"thread_spawn":{"parent_thread_id":"parent"}}}}}`
	const parent = `{"type":"session_meta","payload":{"id":"parent"}}`
	const ownFork = `{"type":"session_meta","payload":{"id":"child","forked_from_id":"parent"}}`
	const ownSubagent = `{"type":"session_meta","payload":{"id":"child","source":{"subagent":{"thread_spawn":{"parent_thread_id":"parent"}}}}}`
	for _, tc := range []struct {
		name, content, want string
	}{
		{name: "foreign_fork", content: own + "\n" + foreignFork},
		{name: "foreign_subagent", content: own + "\n" + foreignSubagent + "\n" + parent},
		{name: "empty_foreign_id", content: own + "\n" + `{"type":"session_meta","payload":{"forked_from_id":"parent"}}`},
		{name: "first_nonempty_id", content: `{"type":"session_meta","payload":{}}` + "\n" + ownFork, want: "parent"},
		{name: "same_thread_fork", content: own + "\n" + ownFork, want: "parent"},
		{name: "copied_parent_signal", content: ownSubagent + "\n" + parent, want: "parent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeCodexProviderSessionContent(t, t.TempDir(), "child", tc.content+"\n")
			got, needed := CodexReplayParentID(path)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.want != "", needed)
		})
	}
}

func TestCodexProviderPlansForkWithReplayParent(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "sessions")
	const childID = "22222222-2222-4222-8222-222222222222"
	const parentID = "11111111-1111-4111-8111-111111111111"
	parentPath := canonicalRawCaptureTestPath(t,
		writeCodexProviderSession(t, root, parentID, "parent task"))
	pagePath := canonicalRawCaptureTestPath(t,
		writeCodexProviderSession(t, root, parentID+"_aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "page task"))
	childPath := canonicalRawCaptureTestPath(t,
		writeCodexProviderSessionContent(t, root, childID,
			`{"type":"session_meta","payload":{"id":"`+childID+`","forked_from_id":"`+parentID+`"}}`+"\n",
		))
	provider, ok := NewProvider(AgentCodex, ProviderConfig{Roots: []string{root, filepath.Dir(pagePath)}})
	require.True(t, ok)
	child := requireCodexProviderSource(t, provider, childID)

	plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, child)

	require.NoError(t, err)
	require.True(t, supported)
	require.Len(t, plan.Entries, 3)
	entries := make(map[string]RawCaptureEntry, len(plan.Entries))
	for _, entry := range plan.Entries {
		entries[entry.LocalPath] = entry
	}
	require.Contains(t, entries, parentPath)
	require.Contains(t, entries, pagePath)
	require.Contains(t, entries, childPath)
	assert.False(t, entries[parentPath].Appendable,
		"the parent is an immutable parse input for this child generation")
	assert.False(t, entries[pagePath].Appendable,
		"parent pages are also immutable parse inputs")
	assert.True(t, entries[childPath].Appendable,
		"only the primary child transcript may extend the generation")
}

// Hosted parsing needs the ancestor that holds a fork's usage base, and
// nothing above it.
func TestCodexProviderPlansForkWithUsageBaseAncestor(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "sessions")
	const childID = "22222222-2222-4222-8222-222222222222"
	const parentID = "11111111-1111-4111-8111-111111111111"
	const grandID = "33333333-3333-4333-8333-333333333333"
	const greatID = "44444444-4444-4444-8444-444444444444"
	meta := func(id, parent string) string {
		return `{"type":"session_meta","payload":{"id":"` + id + `","forked_from_id":"` + parent + `","history_base":{"thread_id":"` + grandID + `","end_byte_offset":10}}}` + "\n"
	}
	writeCodexProviderSession(t, root, greatID, "great task")
	grandPath := canonicalRawCaptureTestPath(t, writeCodexProviderSessionContent(t, root, grandID, meta(grandID, greatID)))
	parentPath := canonicalRawCaptureTestPath(t, writeCodexProviderSessionContent(t, root, parentID, meta(parentID, grandID)))
	childPath := canonicalRawCaptureTestPath(t, writeCodexProviderSessionContent(t, root, childID, meta(childID, parentID)))
	provider, ok := NewProvider(AgentCodex, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, requireCodexProviderSource(t, provider, childID))

	require.NoError(t, err)
	require.True(t, supported)
	var got []string
	for _, entry := range plan.Entries {
		got = append(got, entry.LocalPath)
	}
	assert.ElementsMatch(t, []string{childPath, parentPath, grandPath}, got)
}

func TestCodexProviderPlansForkCaptureWithoutReplayParent(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "sessions")
	const childID = "22222222-2222-4222-8222-222222222222"
	const parentID = "11111111-1111-4111-8111-111111111111"
	childPath := canonicalRawCaptureTestPath(t,
		writeCodexProviderSessionContent(t, root, childID,
			`{"type":"session_meta","payload":{"id":"`+childID+`","forked_from_id":"`+parentID+`"}}`+"\n",
		))
	provider, ok := NewProvider(AgentCodex, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	child := requireCodexProviderSource(t, provider, childID)

	plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, child)

	require.NoError(t, err)
	require.True(t, supported)
	require.Len(t, plan.Entries, 1)
	assert.Equal(t, childPath, plan.Entries[0].LocalPath)
	assert.True(t, plan.Entries[0].Appendable)
}

func TestCodexProviderPlansForkWithAliasedReplayParent(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "sessions")
	const childID = "22222222-2222-4222-8222-222222222222"
	const parentID = "11111111-1111-4111-8111-111111111111"
	parentPath := writeCodexProviderSession(t, root, parentID, "parent task")
	childPath := writeCodexProviderSessionContent(t, root, childID,
		`{"type":"session_meta","payload":{"id":"`+childID+`","forked_from_id":"`+parentID+`"}}`+"\n",
	)
	alias := filepath.Join(t.TempDir(), "parent-sessions")
	if err := os.Symlink(filepath.Dir(parentPath), alias); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	provider, ok := NewProvider(AgentCodex, ProviderConfig{Roots: []string{root, alias}})
	require.True(t, ok)
	child := requireCodexProviderSource(t, provider, childID)

	plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, child)

	require.NoError(t, err)
	require.True(t, supported)
	var captured []string
	for _, entry := range plan.Entries {
		captured = append(captured, entry.LocalPath)
	}
	assert.ElementsMatch(t, []string{
		canonicalRawCaptureTestPath(t, parentPath),
		canonicalRawCaptureTestPath(t, childPath),
	}, captured, "each physical transcript should be captured once")
}

func TestClaudeProviderPlansThroughSymlinkedRoot(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	realRoot := filepath.Join(base, "real-projects")
	linkedRoot := filepath.Join(base, "linked-projects")
	sourcePath := filepath.Join(realRoot, "project", "session.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(sourcePath), 0o755))
	require.NoError(t, os.WriteFile(sourcePath, []byte("{}\n"), 0o600))
	if err := os.Symlink(realRoot, linkedRoot); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	provider, ok := NewProvider(AgentClaude, ProviderConfig{Roots: []string{linkedRoot}})
	require.True(t, ok)
	linkedSource := filepath.Join(linkedRoot, "project", "session.jsonl")
	sources, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{
		Path:      linkedSource,
		WatchRoot: linkedRoot,
		EventKind: "write",
	})
	require.NoError(t, err)
	require.Len(t, sources, 1)

	plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, sources[0])

	require.NoError(t, err)
	require.True(t, supported)
	require.Len(t, plan.Entries, 1)
	assert.Equal(t, canonicalRawCaptureTestPath(t, realRoot), plan.ConfiguredRoot)
	assert.Equal(t, canonicalRawCaptureTestPath(t, sourcePath), plan.Entries[0].LocalPath)
}

func TestCodexProviderPlansThroughSymlinkedRoot(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	realRoot := filepath.Join(base, "rollouts")
	linkedRoot := filepath.Join(base, "sessions")
	realSource := filepath.Join(
		realRoot,
		"2026", "08", "25",
		"rollout-2026-08-25T10-00-00-11111111-1111-4111-8111-111111111111.jsonl",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(realSource), 0o755))
	require.NoError(t, os.WriteFile(realSource, []byte("{}\n"), 0o600))
	if err := os.Symlink(realRoot, linkedRoot); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	indexPath := filepath.Join(base, CodexSessionIndexFilename)
	require.NoError(t, os.WriteFile(indexPath, []byte("{}\n"), 0o600))
	provider, ok := NewProvider(AgentCodex, ProviderConfig{Roots: []string{linkedRoot}})
	require.True(t, ok)
	linkedSource := filepath.Join(
		linkedRoot,
		"2026", "08", "25",
		filepath.Base(realSource),
	)
	sources, err := provider.SourcesForChangedPath(t.Context(), ChangedPathRequest{
		Path:      linkedSource,
		WatchRoot: linkedRoot,
		EventKind: "write",
	})
	require.NoError(t, err)
	require.Len(t, sources, 1)

	plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, sources[0])

	require.NoError(t, err)
	require.True(t, supported)
	assert.Equal(t, canonicalRawCaptureTestPath(t, realRoot), plan.ConfiguredRoot)
	assert.Equal(t, canonicalRawCaptureTestPath(t, base), plan.CaptureRoot)
	require.Len(t, plan.Entries, 2)
	assert.Equal(t, canonicalRawCaptureTestPath(t, indexPath), plan.Entries[0].LocalPath)
	assert.Equal(t, canonicalRawCaptureTestPath(t, realSource), plan.Entries[1].LocalPath)
}

func TestTraeXProviderDoesNotOptIntoRawCapture(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sourcePath := filepath.Join(
		root,
		"2026", "08", "25",
		"rollout-2026-08-25T10-00-00-11111111-1111-4111-8111-111111111111.jsonl",
	)
	require.NoError(t, os.MkdirAll(filepath.Dir(sourcePath), 0o755))
	require.NoError(t, os.WriteFile(sourcePath, []byte("{}\n"), 0o600))
	provider, ok := NewProvider(AgentTraeX, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, sources[0])

	require.NoError(t, err)
	assert.False(t, supported)
	assert.Empty(t, plan)
}

func TestResolveRawCapturePlanPropagatesProviderError(t *testing.T) {
	t.Parallel()
	want := errors.New("capture plan failed")
	provider := &rawCaptureTestProvider{
		Def:  AgentDef{Type: AgentClaude},
		Caps: rawCaptureTestCapabilities(),
		err:  want,
	}

	_, supported, err := ResolveRawCapturePlan(t.Context(), provider, SourceRef{
		Provider: AgentClaude,
		Key:      "source-1",
	})

	assert.False(t, supported)
	assert.ErrorIs(t, err, want)
}

func TestResolveRawCapturePlanDoesNotExposeLocalPathInFilesystemError(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	missing := filepath.Join(root, "private", "missing.jsonl")
	provider := &rawCaptureTestProvider{
		Def:  AgentDef{Type: AgentClaude},
		Caps: rawCaptureTestCapabilities(),
		plan: RawCapturePlan{
			ConfiguredRoot: root,
			CaptureRoot:    root,
			SourceKey:      "source-1",
			Entries: []RawCaptureEntry{{
				Path: "project/session.jsonl", LocalPath: missing, Appendable: true,
			}},
		},
	}

	_, _, err := ResolveRawCapturePlan(t.Context(), provider, SourceRef{
		Provider: AgentClaude,
		Key:      "source-1",
	})

	require.Error(t, err)
	assert.NotContains(t, err.Error(), root)
	assert.ErrorIs(t, err, ErrInvalidRawCapturePlan)
}

func TestSQLiteArchiveCapturePlanMembership(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"state.db", "session.jsonl"} {
		require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte("fixture"), 0o600))
	}
	for _, tc := range []struct {
		name, snapshot        string
		shape                 RawCaptureShape
		appendable, wantError bool
	}{
		{name: "database and companion", snapshot: "state.db", shape: RawCaptureShapeSQLiteArchive},
		{name: "file only", shape: RawCaptureShapeSQLiteArchive},
		{name: "missing snapshot", snapshot: "missing.db", shape: RawCaptureShapeSQLiteArchive, wantError: true},
		{name: "appendable archive", snapshot: "state.db", shape: RawCaptureShapeSQLiteArchive, appendable: true, wantError: true},
		{name: "single database shape unchanged", shape: RawCaptureShapeSQLite, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &rawCaptureTestProvider{Def: AgentDef{Type: AgentHermes}, Caps: Capabilities{RawCapture: RawCaptureCapabilities{Support: CapabilitySupported, Shape: tc.shape, Snapshot: RawCaptureSnapshotOnlineBackup}}, plan: RawCapturePlan{ConfiguredRoot: root, CaptureRoot: root, SourceKey: "archive", SnapshotPath: tc.snapshot, Entries: []RawCaptureEntry{{Path: "state.db", LocalPath: filepath.Join(root, "state.db")}, {Path: "session.jsonl", LocalPath: filepath.Join(root, "session.jsonl"), Appendable: tc.appendable}}}}
			plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, SourceRef{Provider: AgentHermes, Key: "archive"})
			if tc.wantError {
				require.ErrorIs(t, err, ErrInvalidRawCapturePlan)
				return
			}
			require.NoError(t, err)
			require.True(t, supported)
			assert.Equal(t, tc.snapshot, plan.SnapshotPath)
			require.Len(t, plan.Entries, 2)
		})
	}
}
