package parser

import (
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestParsedOutputBytesCountsEveryField(t *testing.T) {
	t.Parallel()
	usage := []byte(`{"in":1}`)
	result := ParseResult{
		Session: ParsedSession{
			ID:           "abc",
			FirstMessage: "hello",
			StartedAt:    time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("zone", 3600)),
		},
		Messages: []ParsedMessage{{
			Content:         "hi",
			Model:           "model-x",
			ReasoningEffort: "high",
			TokenUsage:      usage,
			DialogueText:    new(string),
			ToolCalls: []ParsedToolCall{{
				InputJSON:    "{}",
				ResultEvents: []ParsedToolResultEvent{{Content: "out"}},
			}},
		}},
		Checkpoint: []byte("cp"),
	}
	*result.Messages[0].DialogueText = "dlg"

	// abc + hello + hi + model-x + high + {"in":1} + dlg + {} + out + cp
	assert.Equal(t, 3+5+2+7+4+8+3+2+3+2, parsedOutputBytes(reflect.ValueOf(result), 0))
}
