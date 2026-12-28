package db

import (
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecallEvidenceSourceUUIDLookupUsesPartialIndex(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	seedRecallEvidenceWindow(t, d, "query-plan", 10, "stable", "")

	tx, err := d.Reader().BeginTx(
		t.Context(),
		nil,
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	rows, err := tx.QueryContext(
		t.Context(),
		"EXPLAIN QUERY PLAN "+recallEvidenceOrdinalBySourceUUIDSQL,
		"query-plan",
		"stable-10",
	)
	require.NoError(t, err)
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id int
		var parent int
		var unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	usesSourceUUIDIndex := false
	for _, detail := range details {
		if strings.Contains(detail, "SEARCH messages") &&
			strings.Contains(detail, "idx_messages_source_uuid") {
			usesSourceUUIDIndex = true
			break
		}
	}
	assert.True(
		t,
		usesSourceUUIDIndex,
		"query plan must search via idx_messages_source_uuid: %v",
		details,
	)
}

func seedRecallEvidenceWindow(
	t *testing.T,
	d *DB,
	sessionID string,
	start int,
	sourcePrefix string,
	mutation string,
) {
	t.Helper()
	insertSession(t, d, sessionID, "agentsview")
	firstContent := "Run the formatter."
	toolAInput := `{"path":"a.go"}`
	if mutation == "changed" {
		firstContent = "Run a different formatter."
	}
	if mutation == "tool" {
		toolAInput = `{"path":"changed.go"}`
	}
	second := recallEvidenceMessage(
		sessionID, start+1, "assistant", "I will inspect the files.",
		recallEvidenceSourceUUID(sourcePrefix, start+1),
	)
	second.ToolCalls = []ToolCall{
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
	third := recallEvidenceMessage(
		sessionID, start+2, "assistant", "The formatter passed.",
		recallEvidenceSourceUUID(sourcePrefix, start+2),
	)
	third.ToolCalls = []ToolCall{{
		ToolName:  "Write",
		Category:  "Edit",
		ToolUseID: "tool-z",
		InputJSON: `{"path":"b.go","mode":"verify"}`,
	}}
	insertMessages(t, d,
		recallEvidenceMessage(
			sessionID, start, "user", firstContent,
			recallEvidenceSourceUUID(sourcePrefix, start),
		),
		second,
		third,
	)
}

func recallEvidenceMessage(
	sessionID string,
	ordinal int,
	role string,
	content string,
	sourceUUID string,
) Message {
	return Message{
		SessionID:     sessionID,
		Ordinal:       ordinal,
		Role:          role,
		Content:       content,
		ContentLength: len(content),
		Timestamp:     "2026-07-09T12:00:00Z",
		SourceUUID:    sourceUUID,
	}
}

func ordinalString(ordinal int) string {
	return strconv.Itoa(ordinal)
}

func recallEvidenceSourceUUID(prefix string, ordinal int) string {
	if prefix == "" {
		return ""
	}
	return prefix + "-" + ordinalString(ordinal)
}
