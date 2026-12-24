package parser

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsHarnessMessage(t *testing.T) {
	t.Parallel()
	for _, text := range harnessDeliveries {
		assert.True(t, isHarnessMessage(text), text)
		assert.False(t, isHarnessMessage("Context handoff (manual_context):\nCoverage: full\n\nUser message:\n"+text), text)
		assert.False(t, isHarnessMessage("Please quote: "+text), text)
		assert.False(t, isHarnessMessage("What does this mean?\n"+text), text)
	}
	for _, text := range []string{
		`<hook_prompt hook_run_id="start:abc">x</hook_prompt>`,
		`[T3 Code: not the user.`,
		`[Note: ask the agent, not the user.]`,
		`[Other: scheduled task "daily" sent this prompt, not the user typing in this chat.]`,
		`Update on pull request #1 (bad), which T3 Code is watching for you:`,
		`$deploy`,
		`Delegated tasks are great`,
	} {
		assert.False(t, isHarnessMessage(text), text)
	}
}

func TestHarnessMessageQueuedCommand(t *testing.T) {
	t.Parallel()
	message := queuedCommandMessage(claudeAttachment{prompt: harnessDeliveries[0]})
	assert.Equal(t, SourceSubtypeHarnessMessage, message.SourceSubtype)
	typed := queuedCommandMessage(claudeAttachment{prompt: "Please quote: " + harnessDeliveries[5]})
	assert.Equal(t, "queued_command", typed.SourceSubtype)
}
