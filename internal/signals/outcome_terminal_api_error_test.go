package signals

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestClassifyOutcome_TerminalRawAPIError(t *testing.T) {
	now := time.Now()
	const rawAPIError = "API Error: Unable to connect to API (ConnectionRefused)"

	tests := []struct {
		name         string
		messageCount int
		lastText     string
		lastActivity time.Time
		wantOutcome  string
	}{
		{"multi-message session", 4, rawAPIError, now.Add(-time.Hour), "errored"},
		{"two-message session", 2, rawAPIError, now.Add(-time.Hour), "errored"},
		{"single-message session", 1, rawAPIError, now.Add(-time.Hour), "errored"},
		{
			"quoted error after retry is not errored", 4,
			"The final line was `API Error: Unable to connect to API`, but the retry succeeded and here is the answer.",
			now.Add(-time.Hour), "completed",
		},
		{"recent two-message assistant session stays completed", 2, "Here is the answer.", now, "completed"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ClassifyOutcome(OutcomeInput{
				MessageCount:      tt.messageCount,
				EndedWithRole:     "assistant",
				LastAssistantText: tt.lastText,
				LastActivity:      tt.lastActivity,
			})
			assert.Equal(t, OutcomeResult{Outcome: tt.wantOutcome, Confidence: "medium"}, got)
		})
	}
}
