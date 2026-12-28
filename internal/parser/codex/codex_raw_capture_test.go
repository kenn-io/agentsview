package codex

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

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
	indexPath := filepath.Join(base, parser.CodexSessionIndexFilename)
	require.NoError(t, os.WriteFile(indexPath, []byte("{}\n"), 0o600))
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, sources[0])

	require.NoError(t, err)
	require.True(t, supported)
	assert.Equal(t, testkit.CanonicalPath(t, root), plan.ConfiguredRoot)
	assert.Equal(t, testkit.CanonicalPath(t, base), plan.CaptureRoot)
	assert.Equal(t, sources[0].Key, plan.SourceKey)
	require.Len(t, plan.Entries, 2)
	assert.Equal(t, "session_index.jsonl", plan.Entries[0].Path)
	assert.Equal(t, testkit.CanonicalPath(t, indexPath), plan.Entries[0].LocalPath)
	assert.False(t, plan.Entries[0].Appendable)
	assert.Equal(t, "sessions/2026/08/25/"+filepath.Base(sourcePath), plan.Entries[1].Path)
	assert.Equal(t, testkit.CanonicalPath(t, sourcePath), plan.Entries[1].LocalPath)
	assert.True(t, plan.Entries[1].Appendable)

	require.NoError(t, os.Remove(indexPath))
	plan, supported, err = parser.ResolveRawCapturePlan(t.Context(), provider, sources[0])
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
	parentPath := testkit.CanonicalPath(t,
		writeCodexProviderSession(t, root, parentID, "parent task"))
	pagePath := testkit.CanonicalPath(t,
		writeCodexProviderSession(t, root, parentID+"_aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "page task"))
	childPath := testkit.CanonicalPath(t,
		writeCodexProviderSessionContent(t, root, childID,
			`{"type":"session_meta","payload":{"id":"`+childID+`","forked_from_id":"`+parentID+`"}}`+"\n",
		))
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root, filepath.Dir(pagePath)}})
	require.True(t, ok)
	child := requireCodexProviderSource(t, provider, childID)

	plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, child)

	require.NoError(t, err)
	require.True(t, supported)
	require.Len(t, plan.Entries, 3)
	entries := make(map[string]parser.RawCaptureEntry, len(plan.Entries))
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

func TestCodexProviderPlansForkCaptureWithoutReplayParent(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "sessions")
	const childID = "22222222-2222-4222-8222-222222222222"
	const parentID = "11111111-1111-4111-8111-111111111111"
	childPath := testkit.CanonicalPath(t,
		writeCodexProviderSessionContent(t, root, childID,
			`{"type":"session_meta","payload":{"id":"`+childID+`","forked_from_id":"`+parentID+`"}}`+"\n",
		))
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	child := requireCodexProviderSource(t, provider, childID)

	plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, child)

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
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root, alias}})
	require.True(t, ok)
	child := requireCodexProviderSource(t, provider, childID)

	plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, child)

	require.NoError(t, err)
	require.True(t, supported)
	var captured []string
	for _, entry := range plan.Entries {
		captured = append(captured, entry.LocalPath)
	}
	assert.ElementsMatch(t, []string{
		testkit.CanonicalPath(t, parentPath),
		testkit.CanonicalPath(t, childPath),
	}, captured, "each physical transcript should be captured once")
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
	indexPath := filepath.Join(base, parser.CodexSessionIndexFilename)
	require.NoError(t, os.WriteFile(indexPath, []byte("{}\n"), 0o600))
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{linkedRoot}})
	require.True(t, ok)
	linkedSource := filepath.Join(
		linkedRoot,
		"2026", "08", "25",
		filepath.Base(realSource),
	)
	sources, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{
		Path:      linkedSource,
		WatchRoot: linkedRoot,
		EventKind: "write",
	})
	require.NoError(t, err)
	require.Len(t, sources, 1)

	plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, sources[0])

	require.NoError(t, err)
	require.True(t, supported)
	assert.Equal(t, testkit.CanonicalPath(t, realRoot), plan.ConfiguredRoot)
	assert.Equal(t, testkit.CanonicalPath(t, base), plan.CaptureRoot)
	require.Len(t, plan.Entries, 2)
	assert.Equal(t, testkit.CanonicalPath(t, indexPath), plan.Entries[0].LocalPath)
	assert.Equal(t, testkit.CanonicalPath(t, realSource), plan.Entries[1].LocalPath)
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
	provider, ok := newTestProvider(parser.AgentTraeX, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	sources, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, sources, 1)

	plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, sources[0])

	require.NoError(t, err)
	assert.False(t, supported)
	assert.Empty(t, plan)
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
	grandPath := testkit.CanonicalPath(t, writeCodexProviderSessionContent(t, root, grandID, meta(grandID, greatID)))
	parentPath := testkit.CanonicalPath(t, writeCodexProviderSessionContent(t, root, parentID, meta(parentID, grandID)))
	childPath := testkit.CanonicalPath(t, writeCodexProviderSessionContent(t, root, childID, meta(childID, parentID)))
	provider, ok := newTestProvider(parser.AgentCodex, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)

	plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, requireCodexProviderSource(t, provider, childID))

	require.NoError(t, err)
	require.True(t, supported)
	var got []string
	for _, entry := range plan.Entries {
		got = append(got, entry.LocalPath)
	}
	assert.ElementsMatch(t, []string{childPath, parentPath, grandPath}, got)
}
