package antigravity

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
)

func TestAntigravityNestedHomes(t *testing.T) {
	root := t.TempDir()
	const id = "cccccccc-bbbb-cccc-dddd-eeeeeeeeeeee"
	home := filepath.Join(root, "three")
	writeAntigravityIDEProviderFixture(t, filepath.Join(root, "one"), "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")
	writeAntigravityIDEProviderFixture(t, filepath.Join(root, "two"), "bbbbbbbb-bbbb-cccc-dddd-eeeeeeeeeeee")
	writeAntigravityIDEProviderFixture(t, home, id)
	writeAntigravityIDEProviderFixture(t, filepath.Join(root, "empty", "deep"), id)
	provider := newAntigravityTestProvider(t, root)
	db := filepath.Join(home, "conversations", id+".db")
	store := filepath.Join(home, parser.AntigravitySummariesDBName)

	t.Run("discovery", func(t *testing.T) {
		sources, err := provider.Discover(t.Context())
		require.NoError(t, err)
		require.Len(t, sources, 3)
	})
	t.Run("watch plan and relevance", func(t *testing.T) {
		plan, err := provider.WatchPlan(t.Context())
		require.NoError(t, err)
		require.Len(t, plan.Roots, 1)
		require.Equal(t, root, plan.Roots[0].Path)
		require.Contains(t, plan.Roots[0].ExtraDirectories, "*/conversations")
		for _, path := range []string{db, store} {
			relevance, err := provider.ChangedPathRelevance(t.Context(), parser.ChangedPathRequest{WatchRoot: root, Path: path + "-shm"})
			require.NoError(t, err)
			require.Equal(t, parser.ChangedPathNonData, relevance)
		}
	})
	t.Run("routing", func(t *testing.T) {
		for _, req := range []parser.FindSourceRequest{{StoredFilePath: db}, {RawSessionID: id}} {
			src, ok, err := provider.FindSource(t.Context(), req)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, db, src.DisplayPath)
			src.Opaque = nil
			restored, ok := provider.sources.sourceFromRef(src)
			require.True(t, ok)
			require.Equal(t, home, restored.Root)
		}
		for _, path := range []string{db, db + "-wal", filepath.Join(home, "annotations", id+".pbtxt"), filepath.Join(home, "brain", id, "plan.md")} {
			refs, err := provider.SourcesForChangedPath(t.Context(), parser.ChangedPathRequest{WatchRoot: root, Path: path})
			require.NoError(t, err)
			require.Len(t, refs, 1)
			require.Equal(t, db, refs[0].DisplayPath)
		}
	})
}

func TestAntigravityDirectBrainHome(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	path := antigravityBrainTranscriptPath(root, "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")
	mustMkdir(t, filepath.Dir(path))
	mustWrite(t, path, []byte("{}\n"))
	writeAntigravityIDEProviderFixture(t, filepath.Join(root, "child"), "bbbbbbbb-bbbb-cccc-dddd-eeeeeeeeeeee")
	refs, err := newAntigravityTestProvider(t, root).Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, refs, 1)
	require.Equal(t, path, refs[0].DisplayPath)
}

func TestAntigravityNestedHomesPartialDiscovery(t *testing.T) {
	t.Run("stops on yield error", func(t *testing.T) {
		root := t.TempDir()
		writeAntigravityIDEProviderFixture(t, filepath.Join(root, "one"), "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")
		writeAntigravityIDEProviderFixture(t, filepath.Join(root, "two"), "bbbbbbbb-bbbb-cccc-dddd-eeeeeeeeeeee")
		stop := errors.New("stop")
		calls := 0
		err := newAntigravityTestProvider(t, root).DiscoverEach(t.Context(), func(parser.SourceRef) error { calls++; return stop })
		require.ErrorIs(t, err, stop)
		require.Equal(t, 1, calls)
	})
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires non-root Unix permissions")
	}
	for _, dir := range []string{"blocked", "blocked/conversations", "blocked/brain"} {
		t.Run(dir, func(t *testing.T) {
			root := t.TempDir()
			mustMkdir(t, filepath.Join(root, "blocked", "conversations"))
			mustMkdir(t, filepath.Join(root, "blocked", "brain"))
			writeAntigravityIDEProviderFixture(t, filepath.Join(root, "healthy"), "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")
			blocked := filepath.Join(root, dir)
			require.NoError(t, os.Chmod(blocked, 0))
			t.Cleanup(func() { _ = os.Chmod(blocked, 0o755) })
			provider := newAntigravityTestProvider(t, root)
			refs, err := provider.Discover(t.Context())
			var incomplete parser.DiscoveryIncompleteError
			require.ErrorAs(t, err, &incomplete)
			require.Len(t, refs, 1)
			var streamed []parser.SourceRef
			err = provider.DiscoverEach(t.Context(), func(src parser.SourceRef) error { streamed = append(streamed, src); return nil })
			require.ErrorAs(t, err, &incomplete)
			require.Len(t, streamed, 1)
			require.Equal(t, refs[0].DisplayPath, streamed[0].DisplayPath)
		})
	}
}
