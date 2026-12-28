package crush

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCrushWorkspacePathPreservesSpaces(t *testing.T) {
	const path = "/work/project "
	file := filepath.Join(t.TempDir(), "projects.json")
	require.NoError(t, os.WriteFile(file, []byte(`{"projects":[{"path":"/work/project ","data_dir":"/data/project "}]}`), 0o600))
	dirs, mapping, err := readCrushProjects(file)
	require.NoError(t, err)
	data := filepath.Clean(filepath.FromSlash("/data/project "))
	require.Equal(t, []string{data}, dirs)
	assert.Equal(t, filepath.Clean(filepath.FromSlash(path)), mapping[data])
}
