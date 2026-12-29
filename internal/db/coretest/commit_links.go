package coretest

import "go.kenn.io/agentsview/internal/db"

func CommitMessages(id, input, result string) []db.Message {
	var events []db.ToolResultEvent
	if result != "" {
		events = []db.ToolResultEvent{{Source: "tool_result", Content: result}}
	}
	return []db.Message{
		UserMsg(id, 0, "Record the parser fix"),
		{SessionID: id, Ordinal: 1, Role: "user", IsSystem: true, Content: "system context"},
		{SessionID: id, Ordinal: 2, Role: "assistant", Timestamp: TsZero, HasToolUse: true, ToolCalls: []db.ToolCall{{SessionID: id, ToolName: "Bash", Category: "Bash", ToolUseID: "commit-call", InputJSON: input, ResultContent: result, ResultEvents: events}}},
	}
}

const TestFullSHA1 = "abc1234567890123456789012345678901234567890123456789012345678901"
