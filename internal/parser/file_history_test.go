package parser

import (
	"github.com/stretchr/testify/assert"
	"testing"
)

func TestApplyPatchSection(t *testing.T) {
	patch := "*** Begin Patch\n*** Update File: a\n-old a\n+new a\n*** Move to: moved\n*** Add File: b\n+new b\n*** End Patch"
	assert.Equal(t, "*** Update File: a\n-old a\n+new a\n*** Move to: moved", ApplyPatchSection(patch, "moved"))
	assert.Equal(t, "*** Add File: b\n+new b", ApplyPatchSection(patch, "b"))
	assert.Empty(t, ApplyPatchSection(patch, "missing"))
}
