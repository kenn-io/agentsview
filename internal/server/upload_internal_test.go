package server

import (
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestSessionBatchWriteFromParsedPreservesSessionName(t *testing.T) {
	sess := parser.ParsedSession{
		ID:          "test-session",
		SessionName: "My Renamed Session",
	}
	result, err := sessionBatchWriteFromParsed(sess, nil)
	require.NoError(t, err)
	require.NotNil(t, result.Session.SessionName,
		"SessionName must be persisted on upload")
	require.Equal(t, "My Renamed Session", *result.Session.SessionName)
	// DisplayName must NOT be set by the converter — only RenameSession sets it.
	assert.Nil(t, result.Session.DisplayName,
		"converter must not set DisplayName")
}

func TestUploadedPromptImageSearch(t *testing.T) {
	root := t.TempDir()
	png := testjsonl.SolidPNGBase64(2, 2, color.RGBA{G: 150, A: 255})
	image := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + png + `"}}`
	log := `{"type":"user","uuid":"one","message":{"content":[{"type":"text","text":"typedneedle"},` + image + `]}}` + "\n" +
		`{"type":"user","uuid":"two","message":{"content":[{"type":"image","source":{"type":"base64","data":"invalid"}}]}}` + "\n"
	path := filepath.Join(root, "session.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(log), 0o600))
	provider, ok := parser.NewProvider(parser.AgentClaude, parser.ProviderConfig{})
	require.True(t, ok)
	parsed, err := provider.(parser.ClaudeUploadParser).ParseUploadedTranscript(t.Context(), path, "project", "local")
	require.NoError(t, err)
	require.Len(t, parsed, 1)
	database := dbtest.OpenTestDB(t)
	database.SetAssetsDir(t.TempDir())
	write, err := sessionBatchWriteFromParsed(parsed[0].Session, parsed[0].Messages)
	require.NoError(t, err)
	result, err := database.WriteSessionBatchContext(t.Context(), []db.SessionBatchWrite{write})
	require.NoError(t, err)
	require.Empty(t, result.Errors)
	stored, err := database.GetAllMessages(t.Context(), parsed[0].Session.ID)
	require.NoError(t, err)
	require.Len(t, stored, 2)
	_, hash, ok := strings.Cut(stored[0].Content, "asset://")
	require.True(t, ok)
	hash, _, ok = strings.Cut(hash, ".png")
	require.True(t, ok)
	for _, tc := range []struct {
		pattern string
		count   int
	}{
		{"typedneedle", 1}, {"unavailable", 0}, {hash, 0},
	} {
		matches, err := database.SearchContent(t.Context(), db.ContentSearchFilter{Mode: "substring", Pattern: tc.pattern, Sources: []string{"messages"}})
		require.NoError(t, err)
		assert.Len(t, matches.Matches, tc.count, tc.pattern)
	}
}

func TestSessionBatchWriteFromParsedPreservesDialogueText(t *testing.T) {
	msgs := []parser.ParsedMessage{
		{Role: parser.RoleUser, Content: "![image](asset://hash)\n\nDescribe this", DialogueText: new("Describe this")},
		{Role: parser.RoleUser, Content: "[image unavailable]", DialogueText: new("")},
	}
	result, err := sessionBatchWriteFromParsed(parser.ParsedSession{ID: "upload"}, msgs)
	require.NoError(t, err)
	require.Len(t, result.Messages, 2)
	assert.Equal(t, new("Describe this"), result.Messages[0].DialogueText)
	assert.Equal(t, new(""), result.Messages[1].DialogueText)
}

func TestSessionBatchWriteFromParsedNoSessionName(t *testing.T) {
	sess := parser.ParsedSession{
		ID: "test-session-no-name",
	}
	result, err := sessionBatchWriteFromParsed(sess, nil)
	require.NoError(t, err)
	require.Nil(t, result.Session.SessionName,
		"SessionName must be nil when not set")
	assert.Nil(t, result.Session.DisplayName,
		"DisplayName must be nil when not set")
}

func TestSessionBatchWriteFromParsedPreservesSessionIdentity(t *testing.T) {
	sess := parser.ParsedSession{
		ID:         "test-session-identity",
		Agent:      parser.AgentClaude,
		AgentLabel: "Claude Code",
		Entrypoint: "claude-sdk",
	}

	result, err := sessionBatchWriteFromParsed(sess, nil)
	require.NoError(t, err)

	assert.Equal(t, "claude", result.Session.Agent)
	assert.Equal(t, "Claude Code", result.Session.AgentLabel)
	assert.Equal(t, "claude-sdk", result.Session.Entrypoint)
}

func TestSessionBatchWriteFromParsedPreservesClaudeProvenance(t *testing.T) {
	sess := parser.ParsedSession{
		ID:          "test-claude-provenance",
		Agent:       parser.AgentClaude,
		SessionKind: "bg",
	}
	msgs := []parser.ParsedMessage{{
		Ordinal:      1,
		Role:         parser.RoleUser,
		Content:      "queued prompt",
		PromptSource: "queued",
	}}

	result, err := sessionBatchWriteFromParsed(sess, msgs)
	require.NoError(t, err)

	assert.Equal(t, "bg", result.Session.SessionKind)
	require.Len(t, result.Messages, 1)
	assert.Equal(t, "queued", result.Messages[0].PromptSource)
}

func TestSessionBatchWriteFromParsedPreservesMessageIdentity(t *testing.T) {
	sess := parser.ParsedSession{ID: "test-message-identity"}
	msgs := []parser.ParsedMessage{{
		Ordinal:          1,
		Role:             parser.RoleUser,
		Content:          "hidden context",
		IsSystem:         true,
		SourceType:       "system",
		SourceSubtype:    "ide_opened_file",
		SourceUUID:       "entry-1:ide-context",
		SourceParentUUID: "parent-1",
		IsSidechain:      true,
	}}

	result, err := sessionBatchWriteFromParsed(sess, msgs)
	require.NoError(t, err)

	require.Len(t, result.Messages, 1)
	assert.True(t, result.Messages[0].IsSystem)
	assert.Equal(t, "system", result.Messages[0].SourceType)
	assert.Equal(t, "ide_opened_file", result.Messages[0].SourceSubtype)
	assert.Equal(t, "entry-1:ide-context", result.Messages[0].SourceUUID)
	assert.Equal(t, "parent-1", result.Messages[0].SourceParentUUID)
	assert.True(t, result.Messages[0].IsSidechain)
}

func TestSessionBatchWriteFromParsedPreservesCompactBoundary(t *testing.T) {
	sess := parser.ParsedSession{ID: "test-compact-boundary"}
	msgs := []parser.ParsedMessage{{
		Ordinal:           1,
		Role:              parser.RoleSystem,
		Content:           "Conversation compacted",
		IsSystem:          true,
		IsCompactBoundary: true,
	}}

	result, err := sessionBatchWriteFromParsed(sess, msgs)
	require.NoError(t, err)

	require.Len(t, result.Messages, 1)
	assert.True(t, result.Messages[0].IsCompactBoundary)
}

func TestUploadRejectsInvalidModelSource(t *testing.T) {
	m := parser.ParsedMessage{Role: parser.RoleAssistant, Model: "m", ModelSource: "bogus"}
	result, err := sessionBatchWriteFromParsed(parser.ParsedSession{ID: "invalid"}, []parser.ParsedMessage{m})
	require.ErrorContains(t, err, "invalid model_source")
	assert.Empty(t, result.Messages, "invalid model_source must not become a write")
}
