package parser

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/agentsview/internal/usagefacts"
)

func TestClaudeResponseOutputTokensClampsMessageTotals(t *testing.T) {
	got := claudeResponseOutputTokens([]ParsedMessage{
		{HasOutputTokens: true, OutputTokens: usagefacts.MaxPlausibleTokens + 100},
		{HasOutputTokens: true, OutputTokens: -5},
	})
	assert.Equal(t, usagefacts.MaxPlausibleTokens, got)
}
