package opencode

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/parsertest/opencodefixture"
)

func TestOpenCodeKeepsStepFinishCosts(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	sessionPath := filepath.Join(root, "storage", "session", "global", "ses_rc.json")
	opencodefixture.WriteStorageFile(t, sessionPath, map[string]any{
		"id": "ses_rc", "directory": "/home/user/code/myapp", "title": "Cost Session",
		"time": map[string]any{"created": 1700000000000, "updated": 1700000060000},
	})
	// The message cost includes 0.5 of child subagent cost that Kilo rolls
	// into the parent; only the two step-finish costs belong to this message.
	opencodefixture.WriteStorageFile(t, filepath.Join(root, "storage", "message", "ses_rc", "msg_1.json"), map[string]any{
		"id": "msg_1", "sessionID": "ses_rc", "role": "assistant", "modelID": "gpt-5.2-codex",
		"cost": 0.53, "time": map[string]any{"created": 1700000000000},
	})
	parts := []map[string]any{
		{"id": "prt_1", "type": "text", "text": "reply"},
		{
			"id": "prt_2", "type": "step-finish", "cost": 0.01,
			"tokens": map[string]any{"input": 11, "output": 7, "cache": map[string]any{"read": 3, "write": 2}},
		},
		{
			"id": "prt_3", "type": "step-finish", "cost": 0.02,
			"tokens": map[string]any{"input": 13, "output": 5, "cache": map[string]any{"read": 4, "write": 0}},
		},
	}
	for i, part := range parts {
		part["sessionID"], part["messageID"] = "ses_rc", "msg_1"
		part["time"] = map[string]any{"created": 1700000000000 + int64(i)}
		opencodefixture.WriteStorageFile(t, filepath.Join(
			root, "storage", "part", "msg_1", part["id"].(string)+".json"), part)
	}

	_, msgs, err := parseOpenCodeStorageFile(sessionPath, "testmachine")
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	parsertest.RequireRecordedCost(t, msgs[0], 30_000)
}
