package db

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMessageComparisonClaudeIDBoundaries(t *testing.T) {
	first := Message{ClaudeMessageID: "a|b", ClaudeRequestID: "c"}
	second := Message{ClaudeMessageID: "a", ClaudeRequestID: "b|c"}
	assert.NotEqual(t, MessageComparisonRow(first, nil).Token, MessageComparisonRow(second, nil).Token)
}
