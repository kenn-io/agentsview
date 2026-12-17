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
	path := filepath.Join(dir, strings.TrimPrefix(ref, "asset://"))
	assert.NoFileExists(t, path+".evicted")
	n, err = assets.EvictOldest(t.Context(), dir, 10, func(_ context.Context) (map[string]time.Time, error) {
		return map[string]time.Time{filepath.Base(path): {}, strings.TrimPrefix(refs[1], "asset://"): time.Unix(1, 0)}, nil
	})
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.True(t, assets.Evicted(dir, refs[2]))
	assert.False(t, assets.Evicted(dir, ref))
}
