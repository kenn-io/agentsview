package codex

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/parser"
)

func TestApplyPatchSectionRepeatedPath(t *testing.T) {
	t.Parallel()
	patch := "*** Begin Patch\n*** Delete File: a\n*** Add File: b\n+other\n*** Add File: a\n+replacement\n*** End Patch"
	assert.Equal(t, "*** Delete File: a\n*** Add File: a\n+replacement", ApplyPatchSection(patch, "a"))
}

func TestApplyPatchSection(t *testing.T) {
	t.Parallel()
	patch := "*** Begin Patch\n*** Update File: a\n-old a\n+new a\n*** Move to: moved\n*** Add File: b\n+new b\n*** End Patch"
	assert.Equal(t, []string{"a", "moved", "b"}, parser.ExtractPatchedFiles(patch))
	assert.Equal(t, "*** Update File: a\n-old a\n+new a\n*** Move to: moved", ApplyPatchSection(patch, "a"))
	assert.Equal(t, "*** Update File: a\n-old a\n+new a\n*** Move to: moved", ApplyPatchSection(patch, "moved"))
	assert.Equal(t, "*** Add File: b\n+new b", ApplyPatchSection(patch, "b"))
	assert.Empty(t, ApplyPatchSection(patch, "missing"))
}
