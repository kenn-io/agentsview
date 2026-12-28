package importer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser/webchat"
)

func TestBuildAssetIndex(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "ChatGPT [December]")

	dalleDir := filepath.Join(dir, "dalle-generations")
	require.NoError(t, os.MkdirAll(dalleDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(dalleDir, "file-abc123-aaaa1111-bbbb-cccc-dddd-eeeeeeeeeeee.webp"),
		[]byte("fake image"), 0o644,
	))

	userDir := filepath.Join(dir, "user-xyz")
	require.NoError(t, os.MkdirAll(userDir, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(userDir, "file_deadbeef-aaaa1111-bbbb-cccc-dddd-eeeeeeeeeeee.png"),
		[]byte("fake upload"), 0o644,
	))

	screenshot := filepath.Join(dir, "file-AbC123-Screenshot 2026-11-30 at 10.12.44.png")
	family := filepath.Join(dir, "file-UmjVvHK3vSEEqHPMWzLzRo-family-photo1.png")
	photo := filepath.Join(userDir, "file_123abc-sanitized.png")
	require.NoError(t, os.WriteFile(screenshot, []byte("screenshot"), 0o644))
	require.NoError(t, os.WriteFile(family, []byte("family"), 0o644))
	require.NoError(t, os.WriteFile(photo, []byte("photo"), 0o644))

	// The root is scanned last, so its alias must preserve the exact match.
	exact := filepath.Join(userDir, "file-X.png")
	require.NoError(t, os.WriteFile(exact, []byte("exact"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "file-X-name.png"), []byte("alias"), 0o644))

	idx := BuildAssetIndex(dir)

	for pointer, want := range map[string]string{
		"file-service://file-X":                      exact,
		"file-service://file-AbC123":                 screenshot,
		"file-service://file-UmjVvHK3vSEEqHPMWzLzRo": family,
		"sediment://file_123abc":                     photo,
	} {
		got, ok := idx.Resolve(pointer)
		require.True(t, ok)
		assert.Equal(t, want, got)
	}

	path, ok := idx.Resolve("file-service://file-abc123")
	assert.True(t, ok)
	assert.Contains(t, path, "file-abc123")

	path, ok = idx.Resolve("sediment://file_deadbeef")
	assert.True(t, ok)
	assert.Contains(t, path, "file_deadbeef")

	_, ok = idx.Resolve("file-service://file-unknown")
	assert.False(t, ok)
}

// TestAssetResolverAdapterCopiesThroughParserBoundary drives the production
// call site the package move touched: parser.AssetResolver.Copy, implemented by
// assetResolverAdapter, is what chatgpt.resolveImageAsset calls to turn an
// export pointer into an asset:// reference. Boundary: 1 file on disk, the
// source bytes unchanged, and a repeat copy that adds no second file.
func TestAssetResolverAdapterCopiesThroughParserBoundary(t *testing.T) {
	exportDir := t.TempDir()
	userDir := filepath.Join(exportDir, "user-xyz")
	require.NoError(t, os.MkdirAll(userDir, 0o755))
	body := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a} // PNG header
	require.NoError(t, os.WriteFile(
		filepath.Join(userDir, "file_deadbeef-aaaa1111-bbbb-cccc-dddd-eeeeeeeeeeee.png"),
		body, 0o644,
	))

	assetsDir := filepath.Join(t.TempDir(), "assets")
	var resolver webchat.AssetResolver = &assetResolverAdapter{
		index:     BuildAssetIndex(exportDir),
		assetsDir: assetsDir,
	}

	srcPath, ok := resolver.Resolve("sediment://file_deadbeef")
	require.True(t, ok)

	ref, err := resolver.Copy(srcPath, true)
	require.NoError(t, err)
	assert.Contains(t, ref, "asset://")
	assert.Contains(t, ref, ".png")

	// The reference names a file holding exactly the export's bytes.
	stored, err := os.ReadFile(filepath.Join(assetsDir, strings.TrimPrefix(ref, "asset://")))
	require.NoError(t, err)
	assert.Equal(t, body, stored)

	entries, err := os.ReadDir(assetsDir)
	require.NoError(t, err)
	assert.Len(t, entries, 1)

	// A second reference to the same image reuses the stored object.
	ref2, err := resolver.Copy(srcPath, true)
	require.NoError(t, err)
	assert.Equal(t, ref, ref2)
	entries, err = os.ReadDir(assetsDir)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
	t.Logf("1 file for 2 copies through parser.AssetResolver: files=%d, ref=%s", len(entries), ref)
}

// TestAssetResolverAdapterCopiesDatUploads covers exports that store uploads
// at the export root as file_<id>.dat: the pointer resolves, and the copy is
// stored under the extension its bytes identify.
func TestAssetResolverAdapterCopiesDatUploads(t *testing.T) {
	exportDir := t.TempDir()
	body := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR")
	require.NoError(t, os.WriteFile(
		filepath.Join(exportDir, "file_0000000000000000000000000000abcd.dat"),
		body, 0o644,
	))

	assetsDir := filepath.Join(t.TempDir(), "assets")
	var resolver webchat.AssetResolver = &assetResolverAdapter{
		index:     BuildAssetIndex(exportDir),
		assetsDir: assetsDir,
	}

	srcPath, ok := resolver.Resolve("sediment://file_0000000000000000000000000000abcd")
	require.True(t, ok)

	ref, err := resolver.Copy(srcPath, true)
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(ref, ".png"), ref)
	stored, err := os.ReadFile(filepath.Join(assetsDir, strings.TrimPrefix(ref, "asset://")))
	require.NoError(t, err)
	assert.Equal(t, body, stored)
}
