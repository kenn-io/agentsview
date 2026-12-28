package db

const (
	testFullSHA2 = "def5678901234567890123456789012345678901234567890123456789012345"
	testFullSHA3 = "123abcd567890123456789012345678901234567890123456789012345678901"
	testFullSHA4 = "abc1234ff7890123456789012345678901234567890123456789012345678901"
)

func commitMessages(id, input, result string) []Message {
	var events []ToolResultEvent
	if result != "" {
		events = []ToolResultEvent{{Source: "tool_result", Content: result}}
	}
	return []Message{
		userMsg(id, 0, "Record the parser fix"),
		{SessionID: id, Ordinal: 1, Role: "user", IsSystem: true, Content: "system context"},
		{SessionID: id, Ordinal: 2, Role: "assistant", Timestamp: tsZero, HasToolUse: true, ToolCalls: []ToolCall{{SessionID: id, ToolName: "Bash", Category: "Bash", ToolUseID: "commit-call", InputJSON: input, ResultContent: result, ResultEvents: events}}},
	}
}
