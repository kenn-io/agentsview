package importer

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// AssetIndex maps asset pointer prefixes to file paths on disk.
type AssetIndex struct {
	entries map[string]string
}

// BuildAssetIndex scans an export directory for image assets.
// ChatGPT exports store images in three locations:
//   - dalle-generations/ (DALL-E outputs)
//   - user-*/ directories (user uploads via sediment://)
//   - root directory as file-* (user uploads via file-service://)
func BuildAssetIndex(exportDir string) AssetIndex {
	idx := AssetIndex{entries: make(map[string]string)}

	// DALL-E generated images.
	dalleDir := filepath.Join(exportDir, "dalle-generations")
	scanAssetDir(dalleDir, idx.entries)

	// User uploads in user-*/ subdirectories.
	matches, _ := fs.Glob(os.DirFS(filepath.Clean(exportDir)), "user-*")
	for _, name := range matches {
		path := filepath.Join(exportDir, name)
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			scanAssetDir(path, idx.entries)
		}
	}

	// User uploads as loose file-* in the root directory.
	scanAssetFiles(filepath.Clean(exportDir), idx.entries)

	return idx
}

func scanAssetDir(dir string, entries map[string]string) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		name := f.Name()
		indexAsset(entries, dir, name)
	}
}

// scanAssetFiles indexes only file-* and file_* entries in a
// directory. Used for the root dir where non-asset files exist.
func scanAssetFiles(dir string, entries map[string]string) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, f := range files {
		if f.IsDir() {
			continue
		}
		name := f.Name()
		if !strings.HasPrefix(name, "file-") &&
			!strings.HasPrefix(name, "file_") {
			continue
		}
		indexAsset(entries, dir, name)
	}
}

func indexAsset(entries map[string]string, dir, name string) {
	prefix := extractAssetPrefix(name)
	if prefix == "" {
		return
	}
	path := filepath.Join(dir, name)
	entries[prefix] = path

	// Uploads append the original filename or "-sanitized" to the ID.
	// Keep exact matches ahead of these aliases.
	if !strings.HasPrefix(prefix, "file-") && !strings.HasPrefix(prefix, "file_") {
		return
	}
	const start = len("file-")
	if i := strings.IndexByte(prefix[start:], '-'); i > 0 {
		id := prefix[:start+i]
		if _, exists := entries[id]; !exists {
			entries[id] = path
		}
	}
}

// extractAssetPrefix gets the stable prefix from filenames like
// "file-abc123-aaaa-bbbb-cccc-dddddddddddd.webp"
func extractAssetPrefix(name string) string {
	base := strings.TrimSuffix(name, filepath.Ext(name))
	// UUID is 36 chars at end, preceded by hyphen = 37 chars total
	if len(base) > 37 && base[len(base)-37] == '-' {
		return base[:len(base)-37]
	}
	return base
}

// Resolve maps an asset pointer URL to a file path.
func (idx AssetIndex) Resolve(pointer string) (string, bool) {
	var prefix string
	switch {
	case strings.HasPrefix(pointer, "file-service://"):
		prefix = strings.TrimPrefix(pointer, "file-service://")
	case strings.HasPrefix(pointer, "sediment://"):
		prefix = strings.TrimPrefix(pointer, "sediment://")
	default:
		return "", false
	}
	path, ok := idx.entries[prefix]
	return path, ok
}
