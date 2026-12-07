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
		{name: "path error EPERM", err: &os.PathError{Op: "open", Path: "/x", Err: syscall.EPERM}, want: true},
		{name: "path error EACCES", err: &os.PathError{Op: "open", Path: "/x", Err: syscall.EACCES}, want: true},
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
	permScope := DiscoveryScope{Root: "/warp-a", Path: "/warp-a/warp.sqlite", Subtree: true}
	otherScope := DiscoveryScope{Root: "/warp-b", Path: "/warp-b/warp.sqlite", Subtree: true}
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
		assert.Error(t, gotPerm)
		assert.NoError(t, gotOther)
	})

	t.Run("mixed joined error", func(t *testing.T) {
		t.Parallel()
		joined := errors.Join(permErr, otherErr)
		scopes, gotPerm, gotOther := SplitDiscoveryPermissionErrors(joined)
		assert.Equal(t, []DiscoveryScope{permScope}, scopes)
		assert.Error(t, gotPerm)
		assert.Error(t, gotOther)
		otherScopes, ok := IncompleteDiscoveryScopes(gotOther)
		require.True(t, ok)
		assert.Equal(t, []DiscoveryScope{otherScope}, otherScopes)
	})

	t.Run("plain non-permission error", func(t *testing.T) {
		t.Parallel()
		err := errors.New("provider database unavailable")
		scopes, gotPerm, gotOther := SplitDiscoveryPermissionErrors(err)
		assert.Empty(t, scopes)
		assert.NoError(t, gotPerm)
		assert.ErrorIs(t, gotOther, err)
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
	assert.NoError(t, otherErr)
	assert.Error(t, permErr)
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
	assert.NoError(t, otherErr)
	assert.Error(t, permErr)
	assert.Equal(t, []DiscoveryScope{{Root: badRoot, Path: badDB, Subtree: true}}, scopes)
}
