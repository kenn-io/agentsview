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
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		require.NoError(t, os.WriteFile(path, []byte("{}"), 0600))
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
	for _, event := range []string{primary + "-shm", filepath.Join(root, "history.jsonl"), filepath.Join(root, "cache", "last_conversations.json"), filepath.Join(root, AntigravitySummariesDBName) + "-wal"} {
		routed, err := provider.(RawCaptureSourceProvider).RawCaptureSourcesForChangedPath(t.Context(), ChangedPathRequest{Path: event})
		require.NoError(t, err)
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

func TestAntigravityCLIRawCaptureKeepsPBWhenDBIsDirectory(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	conversations := filepath.Join(root, "conversations")
	require.NoError(t, os.MkdirAll(filepath.Join(conversations, id+".db"), 0700))
	pb := filepath.Join(conversations, id+".pb")
	require.NoError(t, os.WriteFile(pb, []byte("synthetic"), 0600))
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	var paths []string
	complete, err := provider.(StreamingRawCaptureSourceProvider).DiscoverRawCaptureSourcesEach(t.Context(), func(source SourceRef) error {
		paths = append(paths, source.DisplayPath)
		return nil
	})
	require.NoError(t, err)
	assert.True(t, complete)
	assert.Contains(t, paths, pb)
}

func TestAntigravityCLIRawCaptureOmitsEscapingSource(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	writeAntigravityCLIProviderFixture(t, root, id)
	outside := filepath.Join(t.TempDir(), "external.pb")
	require.NoError(t, os.WriteFile(outside, []byte("synthetic"), 0600))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "conversations", "11111111-2222-3333-4444-555555555552.pb")))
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
	for i := 0; i < RawCaptureMaxEntries; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(root, "brain", id, fmt.Sprintf("note-%d.md", i)), []byte("note"), 0600))
	}
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	progress := 0
	ctx := WithRawCaptureDiscoveryProgress(t.Context(), func() error { progress++; return nil })
	complete, err := provider.(StreamingRawCaptureSourceProvider).DiscoverRawCaptureSourcesEach(ctx, func(SourceRef) error { t.Fatal("oversized conversation yielded"); return nil })
	assert.False(t, complete)
	require.Error(t, err)
	assert.True(t, OnlyRawCaptureOmissions(err))
	assert.Positive(t, progress)
}
