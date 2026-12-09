package importer

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestBuildAssetIndex(t *testing.T) {
	dir := t.TempDir()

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

	idx := BuildAssetIndex(dir)

	path, ok := idx.Resolve("file-service://file-abc123")
	assert.True(t, ok)
	assert.Contains(t, path, "file-abc123")

	path, ok = idx.Resolve("sediment://file_deadbeef")
	assert.True(t, ok)
	assert.Contains(t, path, "file_deadbeef")

	_, ok = idx.Resolve("file-service://file-unknown")
	assert.False(t, ok)
}

func TestImportChatGPTDatImage(t *testing.T) {
	exportDir := t.TempDir()
	fixture := testjsonl.ChatGPTImageExport()
	for name, data := range fixture {
		if filepath.Ext(name) == ".png" {
			name = strings.TrimSuffix(name, ".png") + ".dat"
		}
		require.NoError(t, os.WriteFile(filepath.Join(exportDir, name), []byte(data), 0o644))
	}
	d := testDB(t)
	assetsDir := t.TempDir()
	stats, err := ImportChatGPT(t.Context(), d, exportDir, assetsDir, nil)
	require.NoError(t, err)
	assert.Equal(t, ImportStats{Imported: 1}, stats)

	messages, err := d.GetAllMessages(t.Context(), "chatgpt:cg-1")
	require.NoError(t, err)
	require.Len(t, messages, 1)
	body := []byte("\x89PNG\r\n\x1a\n")
	filename := fmt.Sprintf("%x.png", sha256.Sum256(body))
	assert.Equal(t, "See this:\n![image](asset://"+filename+")", messages[0].Content)
	stored, err := os.ReadFile(filepath.Join(assetsDir, filename))
	require.NoError(t, err)
	assert.Equal(t, body, stored)

	stats, err = ImportChatGPT(t.Context(), d, exportDir, assetsDir, nil)
	require.NoError(t, err)
	assert.Equal(t, ImportStats{Skipped: 1}, stats)
	after, err := d.GetAllMessages(t.Context(), "chatgpt:cg-1")
	require.NoError(t, err)
	assert.Equal(t, messages, after)
}

func TestImportChatGPTReimportDatImageWithReplace(t *testing.T) {
	exportDir := t.TempDir()
	fixture := testjsonl.ChatGPTImageExport()
	require.NoError(t, os.WriteFile(filepath.Join(exportDir, "conversations-000.json"),
		[]byte(fixture["conversations-000.json"]), 0o644))
	d := testDB(t)
	assetsDir := t.TempDir()
	stats, err := ImportChatGPT(t.Context(), d, exportDir, assetsDir, nil)
	require.NoError(t, err)
	require.Equal(t, ImportStats{Imported: 1}, stats)
	before, err := d.GetAllMessages(t.Context(), "chatgpt:cg-1")
	require.NoError(t, err)
	require.Len(t, before, 1)
	require.Equal(t, "See this:\n[image unavailable]", before[0].Content)
	_, err = d.PinMessage(t.Context(), "chatgpt:cg-1", before[0].ID, new("Saved image question"))
	require.NoError(t, err)

	imageName := "file-img1-aaaa1111-bbbb-cccc-dddd-eeeeeeeeeeee"
	body := []byte(fixture[imageName+".png"])
	require.NoError(t, os.WriteFile(filepath.Join(exportDir, imageName+".dat"), body, 0o644))
	stats, err = ImportChatGPTWithOptions(t.Context(), d, exportDir, assetsDir, nil,
		ImportOptions{Replace: []string{"chatgpt:cg-1"}})
	require.NoError(t, err)
	assert.Equal(t, ImportStats{Updated: 1}, stats)
	after, err := d.GetAllMessages(t.Context(), "chatgpt:cg-1")
	require.NoError(t, err)
	require.Len(t, after, 1)
	filename := fmt.Sprintf("%x.png", sha256.Sum256(body))
	assert.Equal(t, "See this:\n![image](asset://"+filename+")", after[0].Content)
	assert.Equal(t, before[0].SourceUUID, after[0].SourceUUID)
	pins, err := d.ListPinnedMessages(t.Context(), "chatgpt:cg-1", "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.Equal(t, after[0].ID, pins[0].MessageID)
	assert.Equal(t, new("Saved image question"), pins[0].Note)

	stats, err = ImportChatGPTWithOptions(t.Context(), d, exportDir, assetsDir, nil,
		ImportOptions{Replace: []string{"chatgpt:cg-1"}})
	require.NoError(t, err)
	assert.Equal(t, ImportStats{Skipped: 1}, stats)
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
	var resolver parser.AssetResolver = &assetResolverAdapter{
		index:     BuildAssetIndex(exportDir),
		assetsDir: assetsDir,
	}

	srcPath, ok := resolver.Resolve("sediment://file_deadbeef")
	require.True(t, ok)

	ref, err := resolver.Copy(srcPath)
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
	ref2, err := resolver.Copy(srcPath)
	require.NoError(t, err)
	assert.Equal(t, ref, ref2)
	entries, err = os.ReadDir(assetsDir)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
	t.Logf("1 file for 2 copies through parser.AssetResolver: files=%d, ref=%s", len(entries), ref)
}
