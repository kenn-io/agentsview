package parser

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAntigravityCLIRawCapturePlanAndRouting(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	writeAntigravityCLIProviderFixture(t, root, id)
	writeAntigravitySummaryRow(t, root, id, "/work/demo")
	primary := filepath.Join(root, "conversations", id+".db")
	for _, relative := range []string{"annotations/" + id + ".pbtxt", "brain/" + id + "/notes.md", "brain/" + id + "/notes.md.metadata.json", "cache/last_conversations.json"} {
		path := filepath.Join(root, relative)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte("{}"), 0o600))
	}
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	var sources []SourceRef
	complete, err := provider.(StreamingRawCaptureSourceProvider).DiscoverRawCaptureSourcesEach(t.Context(), func(source SourceRef) error { sources = append(sources, source); return nil })
	require.NoError(t, err)
	require.True(t, complete)
	require.Len(t, sources, 2) // Conversation DB wins over PB; implicit PB is separate.
	for _, source := range sources {
		assert.Equal(t, source.DisplayPath, source.Key)
		plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, source)
		require.NoError(t, err)
		require.True(t, supported)
		assert.Contains(t, plan.SnapshotPaths, AntigravitySummariesDBName)
		if source.Key == primary {
			assert.Contains(t, plan.SnapshotPaths, "conversations/"+id+".db")
		}
	}
	for _, event := range []string{primary, primary + "-wal", filepath.Join(root, "annotations", id+".pbtxt"), filepath.Join(root, "brain", id, "notes.md")} {
		routed, err := provider.(RawCaptureSourceProvider).RawCaptureSourcesForChangedPath(t.Context(), ChangedPathRequest{Path: event})
		require.NoError(t, err)
		require.NotEmpty(t, routed, event)
		assert.Equal(t, primary, routed[0].Key)
	}
	for _, event := range []string{filepath.Join(root, "history.jsonl"), filepath.Join(root, "cache", "last_conversations.json"), filepath.Join(root, AntigravitySummariesDBName) + "-wal"} {
		routed, err := provider.(RawCaptureSourceProvider).RawCaptureSourcesForChangedPath(t.Context(), ChangedPathRequest{Path: event})
		require.ErrorIs(t, err, ErrRawCaptureDeferred)
		assert.Empty(t, routed)
	}
}

func TestAntigravityCLIRawCaptureReportsDisappearingDirectory(t *testing.T) {
	root := t.TempDir()
	writeAntigravityCLIProviderFixture(t, root, "11111111-2222-3333-4444-555555555551")
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	ctx := withStreamingDirectoryReader(t.Context(), func(ctx context.Context, dir string, yield func(os.DirEntry) error) error {
		if filepath.Base(dir) == "implicit" {
			return errors.Join(errStreamingDirectoryChanged, os.ErrNotExist)
		}
		return streamDirectoryEntriesDirect(ctx, dir, yield)
	})
	complete, err := provider.(StreamingRawCaptureSourceProvider).DiscoverRawCaptureSourcesEach(ctx, func(SourceRef) error { return nil })
	assert.False(t, complete)
	assert.ErrorIs(t, err, errStreamingDirectoryChanged)
}

func TestAntigravityCLIRawCaptureOmitsEscapingSource(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	writeAntigravityCLIProviderFixture(t, root, id)
	outside := filepath.Join(t.TempDir(), "external.db")
	require.NoError(t, os.WriteFile(outside, []byte("synthetic"), 0o600))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "conversations", "11111111-2222-3333-4444-555555555552.db")))
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	var sources []SourceRef
	complete, err := provider.(StreamingRawCaptureSourceProvider).DiscoverRawCaptureSourcesEach(t.Context(), func(source SourceRef) error { sources = append(sources, source); return nil })
	assert.False(t, complete)
	require.Error(t, err)
	assert.True(t, OnlyRawCaptureOmissions(err))
	assert.Len(t, sources, 2)
}

func TestAntigravityCLIRawCaptureInstanceKeys(t *testing.T) {
	root := filepath.Join(t.TempDir(), "providers", "antigravity")
	const id = "11111111-2222-3333-4444-555555555551"
	for _, instance := range []string{"aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb"} {
		writeAntigravityCLIProviderFixture(t, filepath.Join(root, instance, "antigravity-acp"), id)
	}
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	keys := map[string]bool{}
	complete, err := provider.(StreamingRawCaptureSourceProvider).DiscoverRawCaptureSourcesEach(t.Context(), func(source SourceRef) error { require.False(t, keys[source.Key]); keys[source.Key] = true; return nil })
	require.NoError(t, err)
	assert.True(t, complete)
	assert.Len(t, keys, 4)
}

func TestAntigravityCLIRawCaptureEntryLimitAndProgress(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	writeAntigravityCLIProviderFixture(t, root, id)
	const maxEntries = 4
	for i := range maxEntries {
		require.NoError(t, os.WriteFile(filepath.Join(root, "brain", id, fmt.Sprintf("note-%d.md", i)), []byte("note"), 0o600))
	}
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	progress := 0
	ctx := WithRawCaptureDiscoveryProgress(t.Context(), func() error { progress++; return nil })
	complete, err := provider.(*antigravityCLIProvider).discoverRawCaptureSourcesEach(ctx, func(SourceRef) error { require.FailNow(t, "oversized conversation yielded"); return nil }, maxEntries)
	assert.False(t, complete)
	require.Error(t, err)
	assert.True(t, OnlyRawCaptureOmissions(err))
	assert.Positive(t, progress)
}

func TestAntigravityCLIRawCaptureIncludesLegacyConversation(t *testing.T) {
	root := t.TempDir()
	id := "11111111-2222-3333-4444-555555555551"
	path := filepath.Join(root, "conversations", id+".pb")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte("legacy"), 0o600))
	sidecar := filepath.Join(root, "conversations", id+".trajectory.json")
	require.NoError(t, os.WriteFile(sidecar, []byte("{}"), 0o600))
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	raw, err := DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, raw.Sources, 1)
	routed, err := provider.(RawCaptureSourceProvider).RawCaptureSourcesForChangedPath(t.Context(), ChangedPathRequest{Path: path})
	require.NoError(t, err)
	require.Len(t, routed, 1)
	changed, err := provider.(RawCaptureSourceProvider).RawCaptureSourcesForChangedPath(t.Context(), ChangedPathRequest{Path: sidecar})
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, routed[0].Key, changed[0].Key)
	ordinary, err := provider.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, ordinary, 1)
	source := provider.(*antigravityCLIProvider).antigravityRawSource(ordinary[0])
	plan, err := provider.(RawCaptureProvider).PlanRawCapture(t.Context(), source)
	require.NoError(t, err)
	assert.Equal(t, "conversations/"+id+".pb", plan.Entries[0].Path)
}
