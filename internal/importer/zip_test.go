package importer

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func createTestZip(t *testing.T, files map[string]string) string {
	t.Helper()

	zipPath := filepath.Join(t.TempDir(), "test.zip")
	f, err := os.Create(zipPath)
	require.NoError(t, err)
	w := zip.NewWriter(f)
	for name, content := range files {
		fw, err := w.Create(name)
		require.NoError(t, err)
		_, err = fw.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	require.NoError(t, f.Close())
	return zipPath
}

func TestExtractZip(t *testing.T) {
	zipPath := createTestZip(t, map[string]string{
		"conversations.json": `[{"uuid":"test"}]`,
		"subdir/file.txt":    "hello",
	})

	dir, cleanup, err := ExtractZip(zipPath)
	require.NoError(t, err)
	defer cleanup()

	data, err := os.ReadFile(filepath.Join(dir, "conversations.json"))
	require.NoError(t, err)
	assert.Contains(t, string(data), "test")

	data, err = os.ReadFile(filepath.Join(dir, "subdir", "file.txt"))
	require.NoError(t, err)
	assert.Equal(t, "hello", string(data))
}

func TestExtractZipAllowsRootDirEntry(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "rootdir.zip")
	f, err := os.Create(zipPath)
	require.NoError(t, err)
	w := zip.NewWriter(f)
	_, err = w.Create("./")
	require.NoError(t, err)
	fw, err := w.Create("./conversations.json")
	require.NoError(t, err)
	_, err = fw.Write([]byte(`[{"uuid":"root-entry"}]`))
	require.NoError(t, err)
	require.NoError(t, w.Close())
	require.NoError(t, f.Close())

	dir, cleanup, err := ExtractZip(zipPath)
	require.NoError(t, err)
	defer cleanup()

	data, err := os.ReadFile(filepath.Join(dir, "conversations.json"))
	require.NoError(t, err)
	assert.Contains(t, string(data), "root-entry")
}

func TestExtractZipRejectsUnsafePaths(t *testing.T) {
	for _, bad := range []string{
		"../escape.txt",
		"subdir/../../escape.txt",
		`..\escape.txt`,
		"/etc/passwd",
		`\etc\passwd`,
		"C:/evil.txt",
		"C:evil.txt",
		"./C:/evil.txt",
		".",
	} {
		t.Run(bad, func(t *testing.T) {
			zipPath := createTestZip(t, map[string]string{bad: "payload"})
			dir, cleanup, err := ExtractZip(zipPath)
			if cleanup != nil {
				defer cleanup()
			}
			require.Error(t, err)
			assert.Empty(t, dir)
			assert.Contains(t, err.Error(), "illegal path in zip")
		})
	}
}

func TestExtractZipSkipsSymlinks(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "symlink.zip")
	f, err := os.Create(zipPath)
	require.NoError(t, err)
	w := zip.NewWriter(f)

	hdr := &zip.FileHeader{Name: "link.txt", Method: zip.Deflate}
	hdr.SetMode(os.ModeSymlink | 0o777)
	lw, err := w.CreateHeader(hdr)
	require.NoError(t, err)
	_, err = lw.Write([]byte("/etc/passwd"))
	require.NoError(t, err)

	fw, err := w.Create("real.txt")
	require.NoError(t, err)
	_, err = fw.Write([]byte("ok"))
	require.NoError(t, err)

	require.NoError(t, w.Close())
	require.NoError(t, f.Close())

	dir, cleanup, err := ExtractZip(zipPath)
	require.NoError(t, err)
	defer cleanup()

	_, err = os.Lstat(filepath.Join(dir, "link.txt"))
	assert.True(t, os.IsNotExist(err), "symlink entry should not be extracted")

	data, err := os.ReadFile(filepath.Join(dir, "real.txt"))
	require.NoError(t, err)
	assert.Equal(t, "ok", string(data))
}
