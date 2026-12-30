package sessionwrite

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/parser"
)

func TestIsCodexFormatAgent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		agent parser.AgentType
		want  bool
	}{
		{parser.AgentCodex, true},
		{parser.AgentTraeX, true},
		{parser.AgentClaude, false},
		{parser.AgentOpenCode, false},
		// The Trae IDE agent reads VS Code state, not rollout JSONL.
		{parser.AgentTrae, false},
		{"", false},
	}
	for _, tt := range tests {
		t.Run(string(tt.agent), func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, IsCodexFormatAgent(tt.agent))
		})
	}
}
