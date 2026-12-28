package sourcefile

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/sync/sessionwrite"
)

func TestMachineForPathUsesNormalizedRootSpecificity(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	nested := filepath.Join(parent, "nested")
	var legacyParent strings.Builder
	legacyParent.Grow(len(parent) + 20)
	legacyParent.WriteString(parent)
	for range 10 {
		legacyParent.WriteByte(byte(filepath.Separator))
		legacyParent.WriteByte('.')
	}
	legacyParentPath := legacyParent.String()
	require.Greater(t, len(legacyParentPath), len(nested))
	processor := withProcessorSources(&Processor{
		Writer: &sessionwrite.Writer{
			Machine: "localbox",
		},
	}, &sessionwrite.SourceSet{
		SourceMachines: map[parser.AgentType]map[string]string{
			parser.AgentClaude: {
				legacyParentPath: "parentbox",
				nested:           "nestedbox",
			},
		},
	})

	assert.Equal(t, "nestedbox", processor.MachineForPath(
		parser.AgentClaude, filepath.Join(nested, "session.jsonl"),
	))
}

func TestMachineForPathMatchesAbsolutePathToRelativeRoot(t *testing.T) {
	t.Parallel()
	cwd, err := os.Getwd()
	require.NoError(t, err)
	relativeRoot := filepath.Join("testdata", "relative-session-source")
	processor := withProcessorSources(&Processor{
		Writer: &sessionwrite.Writer{
			Machine: "localbox",
		},
	}, &sessionwrite.SourceSet{
		SourceMachines: map[parser.AgentType]map[string]string{
			parser.AgentClaude: {relativeRoot: "archivebox"},
		},
	})

	assert.Equal(t, "archivebox", processor.MachineForPath(
		parser.AgentClaude,
		filepath.Join(cwd, relativeRoot, "session.jsonl"),
	))
}
