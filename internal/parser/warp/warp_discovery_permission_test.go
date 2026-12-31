package warp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/sourceset"
)

func TestSplitDiscoveryPermissionErrors(t *testing.T) {
	t.Parallel()
	rootA := filepath.Join(t.TempDir(), "warp-a")
	rootB := filepath.Join(t.TempDir(), "warp-b")
	permScope := parser.DiscoveryScope{Root: rootA, Path: filepath.Join(rootA, WarpDBFilename), Subtree: true}
	otherScope := parser.DiscoveryScope{Root: rootB, Path: filepath.Join(rootB, WarpDBFilename), Subtree: true}
	permErr := parser.IncompleteDiscoveryScope(parser.AgentWarp, permScope, "list warp.sqlite", sqlite3.Error{
		Code:        sqlite3.ErrCantOpen,
		SystemErrno: syscall.EPERM,
	})
	otherErr := parser.IncompleteDiscoveryScope(parser.AgentWarp, otherScope, "list warp.sqlite", sqlite3.Error{
		Code: sqlite3.ErrCorrupt,
	})

	t.Run("permission only", func(t *testing.T) {
		t.Parallel()
		scopes, gotPerm, gotOther := parser.SplitDiscoveryPermissionErrors(permErr)
		assert.Equal(t, []parser.DiscoveryScope{permScope}, scopes)
		require.Error(t, gotPerm)
		require.NoError(t, gotOther)
	})

	t.Run("mixed joined error", func(t *testing.T) {
		t.Parallel()
		joined := errors.Join(permErr, otherErr)
		scopes, gotPerm, gotOther := parser.SplitDiscoveryPermissionErrors(joined)
		assert.Equal(t, []parser.DiscoveryScope{permScope}, scopes)
		require.Error(t, gotPerm)
		require.Error(t, gotOther)
		otherScopes, ok := parser.IncompleteDiscoveryScopes(gotOther)
		require.True(t, ok)
		assert.Equal(t, []parser.DiscoveryScope{otherScope}, otherScopes)
	})

	t.Run("wrapped join preserves non-permission failure in both orderings", func(t *testing.T) {
		t.Parallel()
		pErr := &os.PathError{Op: "open", Path: filepath.Join(rootA, "history.jsonl"), Err: syscall.EACCES}
		sErr := &os.PathError{Op: "open", Path: filepath.Join(rootB, "implicit"), Err: syscall.ENOTDIR}
		for _, tc := range []struct {
			name string
			err  error
		}{
			{
				name: "fmt wrap perm then other",
				err:  fmt.Errorf("discovering antigravity: %w", errors.Join(pErr, sErr)),
			},
			{
				name: "fmt wrap other then perm",
				err:  fmt.Errorf("discovering antigravity: %w", errors.Join(sErr, pErr)),
			},
			{
				name: "discoveryIncompleteError perm then other",
				err:  parser.IncompleteDiscoveryError(parser.AgentAntigravityCLI, "discover", errors.Join(pErr, sErr)),
			},
			{
				name: "discoveryIncompleteError other then perm",
				err:  parser.IncompleteDiscoveryError(parser.AgentAntigravityCLI, "discover", errors.Join(sErr, pErr)),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				_, gotPerm, gotOther := parser.SplitDiscoveryPermissionErrors(tc.err)
				require.ErrorIs(t, gotPerm, os.ErrPermission)
				require.ErrorIs(t, gotOther, syscall.ENOTDIR)
				assert.False(t, parser.IsPermissionError(gotOther))
			})
		}
	})

	t.Run("plain non-permission error", func(t *testing.T) {
		t.Parallel()
		err := errors.New("provider database unavailable")
		scopes, gotPerm, gotOther := parser.SplitDiscoveryPermissionErrors(err)
		assert.Empty(t, scopes)
		require.NoError(t, gotPerm)
		require.ErrorIs(t, gotOther, err)
	})
}

func TestDBBackedDiscoverEachContinuesPastUnreadableRoot(t *testing.T) {
	t.Parallel()
	badRoot := t.TempDir()
	badDB := filepath.Join(badRoot, WarpDBFilename)
	require.NoError(t, os.WriteFile(badDB, []byte("unreadable"), 0o600))

	goodDB, seeder, database := newWarpTestDB(t)
	t.Cleanup(func() { _ = database.Close() })
	seeder.AddConversation(t.Context(), "conv-healthy", `{}`, "2026-06-01 12:00:00")
	seeder.AddExchange(
		t.Context(), "ex-1", "conv-healthy", "2026-06-01 11:59:00",
		`[{"Query":{"text":"hello","context":[]}}]`, "/work/app", `"Completed"`, "",
	)
	goodRoot := filepath.Dir(goodDB)

	spec := warpProviderSpec(false)
	origStream := spec.StreamMeta
	spec.StreamMeta = func(ctx context.Context, dbPath string, yield func(sourceset.DBBackedSessionMeta) error) error {
		if dbPath == badDB {
			return fmt.Errorf("listing warp conversations: %w", sqlite3.Error{
				Code:        sqlite3.ErrCantOpen,
				SystemErrno: syscall.EPERM,
			})
		}
		return origStream(ctx, dbPath, yield)
	}
	sources := sourceset.NewDBBackedSourceSet(spec, []string{badRoot, goodRoot})

	var got []parser.SourceRef
	err := sources.DiscoverEach(t.Context(), func(ref parser.SourceRef) error {
		got = append(got, ref)
		return nil
	})
	require.Error(t, err)
	require.Len(t, got, 1, "sibling healthy root must still be discovered")
	assert.Contains(t, got[0].Key, "conv-healthy")

	scopes, permErr, otherErr := parser.SplitDiscoveryPermissionErrors(err)
	require.NoError(t, otherErr)
	require.Error(t, permErr)
	assert.Equal(t, []parser.DiscoveryScope{{Root: badRoot, Path: badDB, Subtree: true}}, scopes)
}

func TestWarpDiscoverRealUnreadableFileReportsPermissionScope(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("POSIX chmod 0000 permission test requires non-root Unix")
	}
	t.Parallel()
	badRoot := t.TempDir()
	badDB := filepath.Join(badRoot, WarpDBFilename)
	require.NoError(t, os.WriteFile(badDB, []byte("locked"), 0o000))
	t.Cleanup(func() { _ = os.Chmod(badDB, 0o600) })

	provider, ok := newTestProvider(parser.AgentWarp, parser.ProviderConfig{Roots: []string{badRoot}})
	require.True(t, ok)
	discoverer, ok := provider.(parser.StreamingDiscoverer)
	require.True(t, ok)

	err := discoverer.DiscoverEach(t.Context(), func(parser.SourceRef) error { return nil })
	require.Error(t, err)
	scopes, permErr, otherErr := parser.SplitDiscoveryPermissionErrors(err)
	require.NoError(t, otherErr)
	require.Error(t, permErr)
	assert.Equal(t, []parser.DiscoveryScope{{Root: badRoot, Path: badDB, Subtree: true}}, scopes)
}
