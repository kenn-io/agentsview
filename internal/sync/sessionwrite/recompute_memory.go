package sessionwrite

import (
	"runtime/debug"

	"go.kenn.io/agentsview/internal/db"
)

const recomputeHeapReleaseDefaultThreshold = 256 << 20

var (
	RecomputeHeapReleaseThreshold = recomputeHeapReleaseDefaultThreshold
	FreeRecomputeHeap             = debug.FreeOSMemory
)

// ReleaseMemory runs a garbage collection and returns freed memory to the
// operating system after a pass that held many parsed sessions. It is a
// variable because tests run thousands of small passes.
var ReleaseMemory = debug.FreeOSMemory

type RecomputeHeapReleaser struct {
	pendingBytes int
}

func (r *RecomputeHeapReleaser) Account(heapBytes int) {
	r.pendingBytes += heapBytes
	if r.pendingBytes < RecomputeHeapReleaseThreshold {
		return
	}
	r.pendingBytes = 0
	FreeRecomputeHeap()
}

func recomputeHeapBytes(
	msgs []db.Message, findings []db.SecretFinding,
) int {
	total := 0
	for _, msg := range msgs {
		total += len(msg.Content) + len(msg.ThinkingText) +
			len(msg.Timestamp) + len(msg.Model) + len(msg.ReasoningEffort) +
			len(msg.TokenUsage) +
			len(msg.ClaudeMessageID) + len(msg.ClaudeRequestID) +
			len(msg.SourceType) + len(msg.SourceSubtype) +
			len(msg.PromptSource) +
			len(msg.SourceUUID) + len(msg.SourceParentUUID)
		for _, tc := range msg.ToolCalls {
			total += len(tc.ToolName) + len(tc.Category) +
				len(tc.ToolUseID) + len(tc.InputJSON) +
				len(tc.FilePath) + len(tc.SkillName) +
				len(tc.ResultContent) + len(tc.SubagentSessionID)
			for _, ev := range tc.ResultEvents {
				total += len(ev.ToolUseID) + len(ev.AgentID) +
					len(ev.SubagentSessionID) + len(ev.Source) +
					len(ev.Status) + len(ev.Content) +
					len(ev.Timestamp)
			}
		}
	}
	for _, finding := range findings {
		total += len(finding.SessionID) + len(finding.RuleName) +
			len(finding.Confidence) + len(finding.LocationKind) +
			len(finding.RedactedMatch) + len(finding.RulesVersion)
	}
	return total
}
