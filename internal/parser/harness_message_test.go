package parser

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/parsertest/testkit"
)

func TestIsHarnessMessage(t *testing.T) {
	t.Parallel()
	for _, text := range testkit.HarnessDeliveries {
		assert.True(t, IsHarnessMessage(text), text)
		assert.False(t, IsHarnessMessage("Context handoff (manual_context):\nCoverage: full\n\nUser message:\n"+text), text)
		assert.False(t, IsHarnessMessage("Please quote: "+text), text)
		assert.False(t, IsHarnessMessage("What does this mean?\n"+text), text)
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
		assert.False(t, IsHarnessMessage(text), text)
	}
}
