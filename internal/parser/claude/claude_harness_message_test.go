package claude

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestHarnessMessageQueuedCommand(t *testing.T) {
	t.Parallel()
	message := queuedCommandMessage(ClaudeAttachment{Prompt: testkit.HarnessDeliveries[0]})
	assert.Equal(t, parser.SourceSubtypeHarnessMessage, message.SourceSubtype)
	typed := queuedCommandMessage(ClaudeAttachment{Prompt: "Please quote: " + testkit.HarnessDeliveries[5]})
	assert.Equal(t, "queued_command", typed.SourceSubtype)
}
