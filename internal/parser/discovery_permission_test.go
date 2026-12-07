package parser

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
)

func TestIsPermissionError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "generic", err: errors.New("corrupt database"), want: false},
		{name: "os ErrPermission", err: fmt.Errorf("open: %w", os.ErrPermission), want: true},
		{name: "path error EPERM", err: &os.PathError{Op: "open", Path: filepath.Join("root", "x"), Err: syscall.EPERM}, want: true},
		{name: "path error EACCES", err: &os.PathError{Op: "open", Path: filepath.Join("root", "x"), Err: syscall.EACCES}, want: true},
		{
			name: "sqlite EPERM",
			err: fmt.Errorf("listing warp conversations: %w", sqlite3.Error{
				Code:        sqlite3.ErrCantOpen,
				SystemErrno: syscall.EPERM,
			}),
			want: true,
		},
		{
			name: "sqlite EACCES",
			err: fmt.Errorf("listing warp conversations: %w", sqlite3.Error{
				Code:        sqlite3.ErrCantOpen,
				SystemErrno: syscall.EACCES,
			}),
			want: true,
		},
		{
			name: "sqlite corrupt",
			err: fmt.Errorf("listing warp conversations: %w", sqlite3.Error{
				Code: sqlite3.ErrCorrupt,
			}),
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, IsPermissionError(tt.err))
		})
	}
}

func TestSplitDiscoveryPermissionErrors(t *testing.T) {
	t.Parallel()
	rootA := filepath.Join(t.TempDir(), "warp-a")
	rootB := filepath.Join(t.TempDir(), "warp-b")
	permScope := DiscoveryScope{Root: rootA, Path: filepath.Join(rootA, WarpDBFilename), Subtree: true}
	otherScope := DiscoveryScope{Root: rootB, Path: filepath.Join(rootB, WarpDBFilename), Subtree: true}
	permErr := incompleteDiscoveryScope(AgentWarp, permScope, "list warp.sqlite", sqlite3.Error{
		Code:        sqlite3.ErrCantOpen,
		SystemErrno: syscall.EPERM,
	})
	otherErr := incompleteDiscoveryScope(AgentWarp, otherScope, "list warp.sqlite", sqlite3.Error{
		Code: sqlite3.ErrCorrupt,
	})

	t.Run("permission only", func(t *testing.T) {
		t.Parallel()
		scopes, gotPerm, gotOther := SplitDiscoveryPermissionErrors(permErr)
		assert.Equal(t, []DiscoveryScope{permScope}, scopes)
		require.Error(t, gotPerm)
		require.NoError(t, gotOther)
	})

	t.Run("mixed joined error", func(t *testing.T) {
		t.Parallel()
		joined := errors.Join(permErr, otherErr)
		scopes, gotPerm, gotOther := SplitDiscoveryPermissionErrors(joined)
		assert.Equal(t, []DiscoveryScope{permScope}, scopes)
		require.Error(t, gotPerm)
		require.Error(t, gotOther)
		otherScopes, ok := IncompleteDiscoveryScopes(gotOther)
		require.True(t, ok)
		assert.Equal(t, []DiscoveryScope{otherScope}, otherScopes)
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
				err:  incompleteDiscoveryError(AgentAntigravityCLI, "discover", errors.Join(pErr, sErr)),
			},
			{
				name: "discoveryIncompleteError other then perm",
				err:  incompleteDiscoveryError(AgentAntigravityCLI, "discover", errors.Join(sErr, pErr)),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				_, gotPerm, gotOther := SplitDiscoveryPermissionErrors(tc.err)
				require.ErrorIs(t, gotPerm, os.ErrPermission)
				require.ErrorIs(t, gotOther, syscall.ENOTDIR)
				assert.False(t, IsPermissionError(gotOther))
			})
		}
	})

	t.Run("plain non-permission error", func(t *testing.T) {
		t.Parallel()
		err := errors.New("provider database unavailable")
		scopes, gotPerm, gotOther := SplitDiscoveryPermissionErrors(err)
		assert.Empty(t, scopes)
		require.NoError(t, gotPerm)
		require.ErrorIs(t, gotOther, err)
	})
}

func TestCollectDiscoveredSourcesRetainsHealthyRootsOnPermissionError(t *testing.T) {
	t.Parallel()
	goodRoot := t.TempDir()
	badRoot := t.TempDir()
	goodPath := filepath.Join(goodRoot, "sess-1.jsonl")
	permErr := incompleteDiscoveryScope(
		AgentAmp,
		DiscoveryScope{Root: badRoot, Path: badRoot, Subtree: true},
		"read amp root",
		&os.PathError{Op: "open", Path: badRoot, Err: syscall.EACCES},
	)

	sources, err := collectDiscoveredSources(t.Context(), func(_ context.Context, yield func(SourceRef) error) error {
		if err := yield(SourceRef{
			Provider: AgentAmp,
			Key:      goodPath,
			Opaque:   JSONLSource{Path: goodPath},
		}); err != nil {
			return err
		}
		return permErr
	})
	require.Error(t, err)
	require.Len(t, sources, 1, "healthy sibling sources must not be discarded on a permission-only error")
	assert.Equal(t, goodPath, sources[0].Key)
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
	origStream := spec.streamMeta
	spec.streamMeta = func(ctx context.Context, dbPath string, yield func(dbBackedSessionMeta) error) error {
		if dbPath == badDB {
			return fmt.Errorf("listing warp conversations: %w", sqlite3.Error{
				Code:        sqlite3.ErrCantOpen,
				SystemErrno: syscall.EPERM,
			})
		}
		return origStream(ctx, dbPath, yield)
	}
	sources := newDBBackedSourceSet(spec, []string{badRoot, goodRoot})

	var got []SourceRef
	err := sources.DiscoverEach(t.Context(), func(ref SourceRef) error {
		got = append(got, ref)
		return nil
	})
	require.Error(t, err)
	require.Len(t, got, 1, "sibling healthy root must still be discovered")
	assert.Contains(t, got[0].Key, "conv-healthy")

	scopes, permErr, otherErr := SplitDiscoveryPermissionErrors(err)
	require.NoError(t, otherErr)
	require.Error(t, permErr)
	assert.Equal(t, []DiscoveryScope{{Root: badRoot, Path: badDB, Subtree: true}}, scopes)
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

	provider, ok := NewProvider(AgentWarp, ProviderConfig{Roots: []string{badRoot}})
	require.True(t, ok)
	discoverer, ok := provider.(StreamingDiscoverer)
	require.True(t, ok)

	err := discoverer.DiscoverEach(t.Context(), func(SourceRef) error { return nil })
	require.Error(t, err)
	scopes, permErr, otherErr := SplitDiscoveryPermissionErrors(err)
	require.NoError(t, otherErr)
	require.Error(t, permErr)
	assert.Equal(t, []DiscoveryScope{{Root: badRoot, Path: badDB, Subtree: true}}, scopes)
}
