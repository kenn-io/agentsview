package sourceset

import (
	"path/filepath"
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/parsertest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestDirectoryJSONLSourceSetDiscoversProjectFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testkit.WriteSourceFile(t, filepath.Join(root, "project-b", "session-b.jsonl"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(root, "project-a", "session-a.jsonl"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(root, "project-a", "nested", "skip.jsonl"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(root, "root.jsonl"), "{}\n")

	sources := NewDirectoryJSONLSourceSet(parser.AgentQwen, []string{root})

	discovered, err := sources.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 2)
	assert.Equal(t, []string{"project-a", "project-b"}, parsertest.SourceProjects(discovered))
	assert.Equal(t, []string{
		filepath.Join(root, "project-a", "session-a.jsonl"),
		filepath.Join(root, "project-b", "session-b.jsonl"),
	}, parsertest.SourceDisplayPaths(discovered))

	found, ok, err := sources.FindSource(t.Context(), parser.FindSourceRequest{
		RawSessionID: "session-b",
	})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, filepath.Join(root, "project-b", "session-b.jsonl"), found.DisplayPath)
}

func TestDirectoryJSONLSourceSetComposesPathFilters(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	testkit.WriteSourceFile(t, filepath.Join(root, "project", "session-keep.jsonl"), "{}\n")
	testkit.WriteSourceFile(t, filepath.Join(root, "project", "ignore.jsonl"), "{}\n")

	sources := NewDirectoryJSONLSourceSet(parser.AgentIflow, []string{root},
		WithIncludePath(func(root, path string) bool {
			return strings.HasPrefix(filepath.Base(path), "session-")
		}),
		WithProjectHint(func(root, path string) string {
			return "custom-" + filepath.Base(filepath.Dir(path))
		}),
	)

	discovered, err := sources.Discover(t.Context())
	require.NoError(t, err)
	require.Len(t, discovered, 1)
	assert.Equal(t, "custom-project", discovered[0].ProjectHint)
	assert.Equal(t, filepath.Join(root, "project", "session-keep.jsonl"), discovered[0].DisplayPath)
}

func TestDirectoryJSONLSourceSetClassifiesDeletedProjectFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sources := NewDirectoryJSONLSourceSet(parser.AgentCommandCode, []string{root})

	changed, err := sources.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:      filepath.Join(root, "project", "deleted.jsonl"),
			EventKind: "remove",
			WatchRoot: root,
		},
	)
	require.NoError(t, err)
	require.Len(t, changed, 1)
	assert.Equal(t, "project", changed[0].ProjectHint)
	assert.Equal(t, "project/deleted.jsonl", changed[0].Opaque.(JSONLSource).RelPath)

	deep, err := sources.SourcesForChangedPath(
		t.Context(),
		parser.ChangedPathRequest{
			Path:      filepath.Join(root, "project", "nested", "ignored.jsonl"),
			EventKind: "remove",
			WatchRoot: root,
		},
	)
	require.NoError(t, err)
	assert.Empty(t, deep)
}
