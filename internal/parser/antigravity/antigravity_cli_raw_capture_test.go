package antigravity

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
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
	provider, ok := newTestProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	var sources []parser.SourceRef
	complete, err := provider.(parser.StreamingRawCaptureSourceProvider).DiscoverRawCaptureSourcesEach(t.Context(), func(source parser.SourceRef) error { sources = append(sources, source); return nil })
	require.NoError(t, err)
	require.True(t, complete)
	require.Len(t, sources, 2) // Prefer the migrated conversation and retain the implicit source.
	wal := filepath.Join(root, parser.AntigravitySummariesDBName+"-wal")
	require.NoError(t, os.WriteFile(wal, nil, 0o600))
	require.NoError(t, os.WriteFile(primary+"-journal", []byte("journal"), 0o600))
	for _, source := range sources {
		plan, supported, err := parser.ResolveRawCapturePlan(t.Context(), provider, source)
		require.NoError(t, err)
		require.True(t, supported)
		assert.Contains(t, plan.Entries, parser.RawCaptureEntry{Path: parser.AntigravitySummariesDBName, LocalPath: filepath.Join(root, parser.AntigravitySummariesDBName)})
		assert.NotContains(t, plan.Entries, parser.RawCaptureEntry{Path: parser.AntigravitySummariesDBName + "-wal", LocalPath: wal})
		if source.Key == primary {
			assert.Equal(t, "conversations/"+id+".db", plan.SnapshotPath)
			assert.NotContains(t, plan.Entries, parser.RawCaptureEntry{Path: plan.SnapshotPath + "-journal", LocalPath: primary + "-journal"})
		}
	}
	for _, event := range []string{primary, primary + "-wal", filepath.Join(root, "annotations", id+".pbtxt"), filepath.Join(root, "brain", id, "notes.md")} {
		routed, err := provider.(parser.RawCaptureSourceProvider).RawCaptureSourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: event})
		require.NoError(t, err)
		require.NotEmpty(t, routed, event)
		assert.Equal(t, primary, routed[0].Key)
	}
	for _, event := range []string{filepath.Join(root, "history.jsonl"), filepath.Join(root, "cache", "last_conversations.json"), filepath.Join(root, parser.AntigravitySummariesDBName) + "-wal"} {
		routed, err := provider.(parser.RawCaptureSourceProvider).RawCaptureSourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: event})
		require.ErrorIs(t, err, parser.ErrRawCaptureDeferred)
		assert.Empty(t, routed)
	}
}

func TestAntigravityCLIRawCaptureReportsDisappearingDirectory(t *testing.T) {
	root := t.TempDir()
	writeAntigravityCLIProviderFixture(t, root, "11111111-2222-3333-4444-555555555551")
	provider, ok := newTestProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	ctx := parser.WithStreamingDirectoryReader(t.Context(), func(ctx context.Context, dir string, yield func(os.DirEntry) error) error {
		if filepath.Base(dir) == "implicit" {
			return errors.Join(parser.ErrStreamingDirectoryChanged, os.ErrNotExist)
		}
		return parser.StreamDirectoryEntriesDirect(ctx, dir, yield)
	})
	complete, err := provider.(parser.StreamingRawCaptureSourceProvider).DiscoverRawCaptureSourcesEach(ctx, func(parser.SourceRef) error { return nil })
	assert.False(t, complete)
	assert.ErrorIs(t, err, parser.ErrStreamingDirectoryChanged)
}

func TestAntigravityCLIRawCaptureInstanceKeys(t *testing.T) {
	root := filepath.Join(t.TempDir(), "providers", "antigravity")
	const id = "11111111-2222-3333-4444-555555555551"
	for _, instance := range []string{"aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb"} {
		writeAntigravityCLIProviderFixture(t, filepath.Join(root, instance, "antigravity-acp"), id)
	}
	provider, ok := newTestProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	keys := map[string]bool{}
	complete, err := provider.(parser.StreamingRawCaptureSourceProvider).DiscoverRawCaptureSourcesEach(t.Context(), func(source parser.SourceRef) error {
		require.False(t, keys[source.Key])
		keys[source.Key] = true
		return nil
	})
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
			maxEntries := parser.RawCaptureMaxEntries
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
			provider, ok := newTestProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			progress := 0
			ctx := parser.WithRawCaptureDiscoveryProgress(t.Context(), func() error { progress++; return nil })
			var sources []parser.SourceRef
			complete, err := provider.(*antigravityCLIProvider).discoverRawCaptureSourcesEach(ctx, func(source parser.SourceRef) error { sources = append(sources, source); return nil }, maxEntries)
			assert.False(t, complete)
			require.Error(t, err)
			assert.True(t, parser.OnlyRawCaptureOmissions(err))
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

func TestAntigravityCLIRawCaptureSkipsUnreadableCompanions(t *testing.T) {
	for _, tt := range []struct {
		name string
		mode os.FileMode
	}{
		{name: "no access to the artifact folder", mode: 0},
		{name: "artifact folder that cannot be listed", mode: 0o300},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			const locked, healthy = "11111111-2222-3333-4444-555555555551", "11111111-2222-3333-4444-555555555552"
			writeAntigravityCLIProviderFixture(t, root, locked)
			brain := filepath.Join(root, "brain", locked)
			require.NoError(t, os.WriteFile(filepath.Join(brain, "note.md"), []byte("note"), 0o600))
			testkit.LockDir(t, brain)
			require.NoError(t, os.Chmod(brain, tt.mode))
			require.NoError(t, os.WriteFile(filepath.Join(root, "conversations", healthy+".pb"), []byte("synthetic"), 0o600))
			provider, ok := newTestProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
			require.True(t, ok)
			discovery, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
			assert.True(t, parser.OnlyRawCaptureOmissions(err), "%v", err)
			assert.False(t, discovery.Complete)
			var names []string
			for _, source := range discovery.Sources {
				names = append(names, filepath.Base(source.Key))
			}
			assert.Contains(t, names, healthy+".pb")
			assert.NotContains(t, strings.Join(names, " "), locked)
		})
	}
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
	provider, ok := newTestProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	raw, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, raw.Sources, 2)
	assert.ElementsMatch(t, []string{legacy, implicit}, []string{raw.Sources[0].DisplayPath, raw.Sources[1].DisplayPath})
	for _, path := range []string{legacy, strings.TrimSuffix(legacy, ".pb") + ".trajectory.json"} {
		routed, err := provider.(parser.RawCaptureSourceProvider).RawCaptureSourcesForChangedPath(t.Context(), parser.ChangedPathRequest{Path: path})
		require.NoError(t, err)
		require.Len(t, routed, 1)
		assert.Equal(t, legacy, routed[0].DisplayPath)
	}
}

func TestAntigravityCLIRawCapturePrefersMigratedConversation(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555551"
	writeAntigravityCLIProviderFixture(t, root, id)
	provider, ok := newTestProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	raw, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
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
	provider, ok := newTestProvider(parser.AgentAntigravityCLI, parser.ProviderConfig{Roots: []string{root}})
	require.True(t, ok)
	t.Setenv("TMPDIR", filepath.Join(root, "missing"))
	sources, err := parser.DiscoverRawCaptureSources(t.Context(), provider)
	require.NoError(t, err)
	require.Len(t, sources.Sources, 2)
}
