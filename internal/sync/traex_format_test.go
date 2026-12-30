package sync

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/parser"
)

// TestDedupeTraeXPrefersDatedLayout covers the format-shaped duplicate
// resolution: one UUID with a live dated copy and a flat archived copy folds
// to the dated one, exactly as it does for Codex.
func TestDedupeTraeXPrefersDatedLayout(t *testing.T) {
	t.Parallel()
	const uuid = "019fbcca-9fd4-7d20-83dc-0762b2f839b3"
	name := "rollout-2026-08-01T18-07-03-" + uuid + ".jsonl"
	files := []parser.DiscoveredFile{
		{
			Agent: parser.AgentTraeX,
			Path: filepath.Join(
				"/home/user/.trae/cli/archived_sessions", name,
			),
		},
		{
			Agent: parser.AgentTraeX,
			Path: filepath.Join(
				"/home/user/.trae/cli/sessions/2026/08/01", name,
			),
		},
	}

	got := DedupeDiscoveredFiles(files)

	require.Len(t, got, 1)
	assert.Equal(t, files[1].Path, got[0].Path)
}

// TestDedupeKeepsTraeXAndCodexSeparate guards the namespace split: the two
// agents share the rollout filename shape, so a UUID that exists under both
// must survive as two files rather than collapsing into one.
func TestDedupeKeepsTraeXAndCodexSeparate(t *testing.T) {
	t.Parallel()
	const uuid = "019fbcca-9fd4-7d20-83dc-0762b2f839b3"
	name := "rollout-2026-08-01T18-07-03-" + uuid + ".jsonl"
	files := []parser.DiscoveredFile{
		{
			Agent: parser.AgentCodex,
			Path: filepath.Join(
				"/home/user/.codex/sessions/2026/08/01", name,
			),
		},
		{
			Agent: parser.AgentTraeX,
			Path: filepath.Join(
				"/home/user/.trae/cli/sessions/2026/08/01", name,
			),
		},
	}

	got := DedupeDiscoveredFiles(files)

	require.Len(t, got, 2)
	assert.ElementsMatch(
		t,
		[]string{files[0].Path, files[1].Path},
		[]string{got[0].Path, got[1].Path},
	)
}
