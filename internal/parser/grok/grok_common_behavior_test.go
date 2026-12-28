package grok

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGrokWorkspacePathPreservesSpaces(t *testing.T) {
	const path = "/work/project "
	summary := decodeGrokSummary([]byte(`{"cwd":"/work/project ","git_root_dir":"/work/repo ","source_workspace_dir":"/work/source "}`))
	assert.Equal(t, path, summary.Cwd)
	assert.Equal(t, "/work/repo ", summary.GitRootDir)
	assert.Equal(t, "/work/source ", summary.SourceWorkspaceDir)
	_, cwd := grokProjectAndCwd(t.Context(), grokSummaryFields{Cwd: path}, "")
	assert.Equal(t, path, cwd)
}
