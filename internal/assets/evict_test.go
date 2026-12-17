package assets_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/assets"
)

func TestEvictOldest(t *testing.T) {
	dir := t.TempDir()
	var refs []string
	for i, body := range []string{"aaaa", "bbbb", "cccc"} {
		ref, _, err := assets.Put(dir, "image/png", []byte(body))
		require.NoError(t, err)
		refs = append(refs, ref)
		path := filepath.Join(dir, strings.TrimPrefix(ref, "asset://"))
		when := time.Unix(int64(i+1), 0)
		require.NoError(t, os.Chtimes(path, when, when))
	}
	n, err := assets.EvictOldest(t.Context(), dir, 12, nil)
	require.NoError(t, err)
	assert.Zero(t, n)
	n, err = assets.EvictOldest(t.Context(), dir, 10, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.True(t, assets.Evicted(dir, refs[0]))
	assert.FileExists(t, filepath.Join(dir, strings.TrimPrefix(refs[1], "asset://")))
	assert.FileExists(t, filepath.Join(dir, strings.TrimPrefix(refs[2], "asset://")))
	ref, created, err := assets.Put(dir, "image/png", []byte("aaaa"))
	require.NoError(t, err)
	assert.Equal(t, refs[0], ref)
	assert.True(t, created)
	src := filepath.Join(t.TempDir(), "image.png")
	require.NoError(t, os.WriteFile(src, []byte("aaaa"), 0o600))
	ref, err = assets.CopyAsset(src, dir)
	require.NoError(t, err)
	assert.Equal(t, refs[0], ref)
	assert.False(t, assets.Evicted(dir, ref))
	path := filepath.Join(dir, strings.TrimPrefix(ref, "asset://"))
	require.NoError(t, os.WriteFile(path, []byte("aaaa"), 0o600))
	n, err = assets.EvictOldest(t.Context(), dir, 100, nil)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.False(t, assets.Evicted(dir, ref))
	n, err = assets.EvictOldest(t.Context(), dir, 10, func(_ context.Context) (map[string]time.Time, error) {
		return map[string]time.Time{filepath.Base(path): time.Time{}, strings.TrimPrefix(refs[1], "asset://"): time.Unix(1, 0)}, nil
	})
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.True(t, assets.Evicted(dir, refs[2]))
	assert.False(t, assets.Evicted(dir, ref))
}
