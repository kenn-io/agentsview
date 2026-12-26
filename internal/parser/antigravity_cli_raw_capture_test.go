package parser

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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
	require.Len(t, sources, 2) // Prefer the migrated conversation and retain the implicit source.
	wal := filepath.Join(root, AntigravitySummariesDBName+"-wal")
	require.NoError(t, os.WriteFile(wal, nil, 0o600))
	for _, source := range sources {
		plan, supported, err := ResolveRawCapturePlan(t.Context(), provider, source)
		require.NoError(t, err)
		require.True(t, supported)
		assert.Contains(t, plan.Entries, RawCaptureEntry{Path: AntigravitySummariesDBName, LocalPath: filepath.Join(root, AntigravitySummariesDBName)})
		assert.NotContains(t, plan.Entries, RawCaptureEntry{Path: AntigravitySummariesDBName + "-wal", LocalPath: wal})
		if source.Key == primary {
			assert.Equal(t, "conversations/"+id+".db", plan.SnapshotPath)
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
	for _, mode := range []string{"entry limit", "escaping source"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			const id = "11111111-2222-3333-4444-555555555551"
			writeAntigravityCLIProviderFixture(t, root, id)
			maxEntries := RawCaptureMaxEntries
			if mode == "entry limit" {
				maxEntries = 4
				for i := range maxEntries {
					require.NoError(t, os.WriteFile(filepath.Join(root, "brain", id, fmt.Sprintf("note-%d.md", i)), []byte("note"), 0o600))
				}
			} else {
				outside := filepath.Join(t.TempDir(), "external.db")
				require.NoError(t, os.WriteFile(outside, []byte("synthetic"), 0o600))
				require.NoError(t, os.Symlink(outside, filepath.Join(root, "conversations", "11111111-2222-3333-4444-555555555552.db")))
			}
			provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			progress := 0
			ctx := WithRawCaptureDiscoveryProgress(t.Context(), func() error { progress++; return nil })
			var sources []SourceRef
			complete, err := provider.(*antigravityCLIProvider).discoverRawCaptureSourcesEach(ctx, func(source SourceRef) error { sources = append(sources, source); return nil }, maxEntries)
			assert.False(t, complete)
			require.Error(t, err)
			assert.True(t, OnlyRawCaptureOmissions(err))
			if mode == "entry limit" {
				assert.Empty(t, sources)
				assert.Positive(t, progress)
			} else {
				require.Len(t, sources, 2)
				for _, source := range sources {
					assert.NotEqual(t, "11111111-2222-3333-4444-555555555552.db", filepath.Base(source.Key))
				}
			}
		})
	}
}

func TestRawCaptureDiscoverySkipsUnreadableCompanions(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a folder that this user cannot read")
	}
	lock := func(t *testing.T, dir string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.Chmod(dir, 0))
		t.Cleanup(func() { require.NoError(t, os.Chmod(dir, 0o700)) })
	}
	t.Run("Antigravity conversation", func(t *testing.T) {
		root := t.TempDir()
		const locked, healthy = "11111111-2222-3333-4444-555555555551", "11111111-2222-3333-4444-555555555552"
		writeAntigravityCLIProviderFixture(t, root, locked)
		lock(t, filepath.Join(root, "brain", locked))
		require.NoError(t, os.WriteFile(filepath.Join(root, "conversations", healthy+".pb"), []byte("synthetic"), 0o600))
		provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
		require.True(t, ok)
		discovery, err := DiscoverRawCaptureSources(t.Context(), provider)
		assert.True(t, OnlyRawCaptureOmissions(err), "%v", err)
		assert.False(t, discovery.Complete)
		var names []string
		for _, source := range discovery.Sources {
			names = append(names, filepath.Base(source.Key))
		}
		assert.Contains(t, names, healthy+".pb")
		assert.NotContains(t, strings.Join(names, " "), locked)
	})
	t.Run("Hermes home", func(t *testing.T) {
		base := canonicalRawCaptureTestPath(t, t.TempDir())
		locked, healthy := filepath.Join(base, "locked"), filepath.Join(base, "healthy")
		writeHermesRawTranscript(t, healthy, "healthy.jsonl")
		writeHermesRawTranscript(t, locked, "locked.jsonl")
		lock(t, filepath.Join(locked, "sessions"))
		discovery, err := DiscoverRawCaptureSources(t.Context(), hermesRawFixtureProvider(t, locked, healthy))
		assert.True(t, OnlyRawCaptureOmissions(err), "%v", err)
		assert.False(t, discovery.Complete)
		require.Len(t, discovery.Sources, 1)
		assert.Equal(t, filepath.Join(healthy, "state.db"), discovery.Sources[0].Key)
	})
}

func TestAntigravityCLIRawCaptureIncludesLegacy(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	legacy := filepath.Join(root, "conversations", id+".pb")
	implicit := filepath.Join(root, "implicit", id+".pb")
	for _, path := range []string{legacy, implicit} {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte("synthetic"), 0o600))
	}
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	raw, err := DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, raw.Sources, 2)
	assert.ElementsMatch(t, []string{legacy, implicit}, []string{raw.Sources[0].DisplayPath, raw.Sources[1].DisplayPath})
	for _, path := range []string{legacy, strings.TrimSuffix(legacy, ".pb") + ".trajectory.json"} {
		routed, err := provider.(RawCaptureSourceProvider).RawCaptureSourcesForChangedPath(t.Context(), ChangedPathRequest{Path: path})
		require.NoError(t, err)
		require.Len(t, routed, 1)
		assert.Equal(t, legacy, routed[0].DisplayPath)
	}
}

func TestAntigravityCLIRawCapturePrefersMigratedConversation(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	writeAntigravityCLIProviderFixture(t, root, id)
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	raw, err := DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	var paths []string
	for _, source := range raw.Sources {
		paths = append(paths, source.DisplayPath)
	}
	assert.ElementsMatch(t, []string{filepath.Join(root, "conversations", id+".db"), filepath.Join(root, "implicit", id+".pb")}, paths)
}

func TestAntigravityCLIRawDiscoveryNeedsNoTemporaryDirectory(t *testing.T) {
	root := t.TempDir()
	writeAntigravityCLIProviderFixture(t, root, "11111111-2222-3333-4444-555555555551")
	provider, ok := NewProvider(AgentAntigravityCLI, ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	t.Setenv("TMPDIR", filepath.Join(root, "missing"))
	sources, err := DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, sources.Sources, 2)
}
