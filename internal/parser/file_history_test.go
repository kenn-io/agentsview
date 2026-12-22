package parser

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestApplyPatchSection(t *testing.T) {
	t.Parallel()
	patch := "*** Begin Patch\n*** Update File: a\n-old a\n+new a\n*** Move to: moved\n*** Add File: b\n+new b\n*** End Patch"
	assert.Equal(t, []string{"a", "moved", "b"}, ExtractPatchedFiles(patch))
	assert.Equal(t, "*** Update File: a\n-old a\n+new a\n*** Move to: moved", ApplyPatchSection(patch, "a"))
	assert.Equal(t, "*** Update File: a\n-old a\n+new a\n*** Move to: moved", ApplyPatchSection(patch, "moved"))
	assert.Equal(t, "*** Add File: b\n+new b", ApplyPatchSection(patch, "b"))
	assert.Empty(t, ApplyPatchSection(patch, "missing"))
}
