package sessionwrite

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/db"
)

func TestRecomputeHeapBytesCountsLoadedText(t *testing.T) {
	t.Parallel()
	callIndex := 0
	eventIndex := 1
	msgs := []db.Message{{
		SessionID: "s1",
		Ordinal:   0,
		Content:   "message",
		ToolCalls: []db.ToolCall{{
			ToolName:      "Bash",
			Category:      "Bash",
			ToolUseID:     "tool-1",
			InputJSON:     `{"cmd":"echo"}`,
			ResultContent: "legacy result",
			ResultEvents: []db.ToolResultEvent{{
				ToolUseID: "tool-1",
				Status:    "completed",
				Content:   "event result",
			}},
		}},
	}}
	findings := []db.SecretFinding{{
		SessionID:      "s1",
		RuleName:       "aws-access-key",
		Confidence:     "definite",
		LocationKind:   "tool_result_event",
		MessageOrdinal: 0,
		CallIndex:      &callIndex,
		EventIndex:     &eventIndex,
		RedactedMatch:  "AKIA************PLJM",
		RulesVersion:   "v1",
	}}

	got := recomputeHeapBytes(msgs, findings)

	assert.GreaterOrEqual(t, got, len("message")+len(`{"cmd":"echo"}`)+
		len("legacy result")+len("event result")+
		len("AKIA************PLJM"))
}

func TestRecomputeHeapReleaserSkipsSmallSessions(t *testing.T) {
	oldThreshold := RecomputeHeapReleaseThreshold
	oldFree := FreeRecomputeHeap
	defer func() {
		RecomputeHeapReleaseThreshold = oldThreshold
		FreeRecomputeHeap = oldFree
	}()
	RecomputeHeapReleaseThreshold = 128
	var calls int
	FreeRecomputeHeap = func() {
		calls++
	}

	var release RecomputeHeapReleaser
	release.Account(127)

	assert.Zero(t, calls)
}

func TestRecomputeHeapReleaserAccumulatesBeforeRelease(t *testing.T) {
	oldThreshold := RecomputeHeapReleaseThreshold
	oldFree := FreeRecomputeHeap
	defer func() {
		RecomputeHeapReleaseThreshold = oldThreshold
		FreeRecomputeHeap = oldFree
	}()
	RecomputeHeapReleaseThreshold = 128
	var calls int
	FreeRecomputeHeap = func() {
		calls++
	}

	var release RecomputeHeapReleaser
	release.Account(64)
	release.Account(63)
	assert.Zero(t, calls)

	release.Account(1)
	assert.Equal(t, 1, calls)
}
