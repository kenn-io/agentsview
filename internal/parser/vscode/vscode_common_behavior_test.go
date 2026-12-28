package vscode

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestVSCodeCopilotTypedPrompt(t *testing.T) {
	path := testkit.CorpusDir + "vscode-copilot/workspaceStorage/workspace-hash/chatSessions/typed.json"
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	s, m, err := ParseVSCodeCopilotData(data, path, "project", "local", parser.AgentVSCodeCopilot)
	parsertest.CheckTypedPrompt(t, s, err)
	assert.True(t, m[0].IsSystem)
}
