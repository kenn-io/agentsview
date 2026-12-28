package coretest

import (
	"strconv"
	"testing"

	"go.kenn.io/agentsview/internal/db"
)

func OrdinalString(ordinal int) string {
	return strconv.Itoa(ordinal)
}

func RecallEvidenceMessage(
	sessionID string,
	ordinal int,
	role string,
	content string,
	sourceUUID string,
) db.Message {
	return db.Message{
		SessionID:     sessionID,
		Ordinal:       ordinal,
		Role:          role,
		Content:       content,
		ContentLength: len(content),
		Timestamp:     "2026-07-09T12:00:00Z",
		SourceUUID:    sourceUUID,
	}
}

func RecallEvidenceSourceUUID(prefix string, ordinal int) string {
	if prefix == "" {
		return ""
	}
	return prefix + "-" + OrdinalString(ordinal)
}

func SeedRecallEvidenceWindow(
	t *testing.T,
	d *db.DB,
	sessionID string,
	start int,
	sourcePrefix string,
	mutation string,
) {
	t.Helper()
	InsertSession(t, d, sessionID, "agentsview")
	firstContent := "Run the formatter."
	toolAInput := `{"path":"a.go"}`
	if mutation == "changed" {
		firstContent = "Run a different formatter."
	}
	if mutation == "tool" {
		toolAInput = `{"path":"changed.go"}`
	}
	second := RecallEvidenceMessage(
		sessionID, start+1, "assistant", "I will inspect the files.",
		RecallEvidenceSourceUUID(sourcePrefix, start+1),
	)
	second.ToolCalls = []db.ToolCall{
		{
			ToolName:            "Write",
			Category:            "Edit",
			ToolUseID:           "tool-z",
			InputJSON:           `{"path":"b.go"}`,
			SkillName:           "editing",
			ResultContentLength: len("updated b.go"),
			ResultContent:       "updated b.go",
			SubagentSessionID:   "subagent-1",
		},
		{
			ToolName:            "Read",
			Category:            "Read",
			ToolUseID:           "tool-a",
			InputJSON:           toolAInput,
			ResultContentLength: len("package main"),
			ResultContent:       "package main",
		},
	}
	third := RecallEvidenceMessage(
		sessionID, start+2, "assistant", "The formatter passed.",
		RecallEvidenceSourceUUID(sourcePrefix, start+2),
	)
	third.ToolCalls = []db.ToolCall{{
		ToolName:  "Write",
		Category:  "Edit",
		ToolUseID: "tool-z",
		InputJSON: `{"path":"b.go","mode":"verify"}`,
	}}
	InsertMessages(t, d,
		RecallEvidenceMessage(
			sessionID, start, "user", firstContent,
			RecallEvidenceSourceUUID(sourcePrefix, start),
		),
		second,
		third,
	)
}
