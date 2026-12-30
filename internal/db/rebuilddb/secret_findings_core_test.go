package rebuilddb

import (
	"path/filepath"
	"testing"

	"go.kenn.io/agentsview/internal/db/annotationdb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestOrphanCopyPreservesSecretFindings(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()

	srcPath := filepath.Join(dir, "old.db")
	srcDB, err := db.Open(ctx, srcPath)
	require.NoError(t, err, "Open src")
	coretest.InsertSession(t, srcDB, "s1", "proj")
	coretest.InsertMessages(t, srcDB,
		coretest.UserMsg("s1", 0, "hello"),
		coretest.AsstMsg("s1", 1, "reply"),
	)
	err = annotationdb.New(srcDB).ReplaceSessionSecretFindings(ctx, "s1", []db.SecretFinding{
		{
			SessionID:      "s1",
			RuleName:       "aws-access-key",
			Confidence:     "definite",
			LocationKind:   "message",
			MessageOrdinal: 0,
			MatchStart:     0,
			MatchEnd:       20,
			MatchIndex:     0,
			RedactedMatch:  "AKIA…MPLE",
		},
	}, 1, "rulesv1")
	require.NoError(t, err, "ReplaceSessionSecretFindings src")
	// Stamp a distinctive past created_at so the copy can be shown to preserve
	// it rather than regenerating from the destination default.
	_, err = srcDB.Writer().Exec(ctx,
		"UPDATE secret_findings SET created_at = ? WHERE session_id = 's1'",
		"2020-01-01T00:00:00.000Z")
	require.NoError(t, err, "stamp created_at")
	srcDB.Close()

	dstPath := filepath.Join(dir, "new.db")
	dstDBCore, err := db.Open(ctx, dstPath)
	require.NoError(t, err, "Open dst")
	dstDB := New(dstDBCore)
	defer dstDB.Close()

	count, err := dstDB.CopyOrphanedDataFrom(t.Context(), srcPath)
	require.NoError(t, err, "CopyOrphanedDataFrom")
	require.Equal(t, 1, count, "expected 1 orphaned session")

	s, err := dstDB.GetSession(ctx, "s1")
	require.NoError(t, err, "GetSession")
	require.NotNil(t, s, "session s1 not found in dst")
	assert.Equal(t, 1, s.SecretLeakCount, "SecretLeakCount")

	findings, err := annotationdb.New(dstDB.DB).SessionSecretFindings(ctx, "s1")
	require.NoError(t, err, "SessionSecretFindings")
	require.Len(t, findings, 1)
	f := findings[0]
	assert.Equal(t, "aws-access-key", f.RuleName, "RuleName")
	assert.Equal(t, "message", f.LocationKind, "LocationKind")
	assert.Equal(t, "AKIA…MPLE", f.RedactedMatch, "RedactedMatch")

	var createdAt string
	require.NoError(t, dstDB.Reader().QueryRow(ctx,
		"SELECT created_at FROM secret_findings WHERE session_id = 's1'",
	).Scan(&createdAt), "query copied created_at")
	assert.Equal(t, "2020-01-01T00:00:00.000Z", createdAt, "preserved created_at")
}

// TestOrphanCopyPreservesToolCallIndex verifies that a secret finding whose
// call_index points at a NON-zero (second) tool call resolves to the correct
// content after CopyOrphanedDataFrom. Without ORDER BY otc.id in the orphan
// tool_call INSERT, SQLite may assign new ids in an arbitrary order, causing
// call_index=1 to resolve to the wrong tool call.
func TestOrphanCopyPreservesToolCallIndex(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()

	// --- Source DB: one session, one assistant message, two tool calls ---
	srcPath := filepath.Join(dir, "old.db")
	srcDB, err := db.Open(ctx, srcPath)
	require.NoError(t, err, "Open src")

	coretest.InsertSession(t, srcDB, "s1", "proj")
	msgs := []db.Message{{
		SessionID: "s1", Ordinal: 0, Role: "assistant",
		Content:   "ran two tools",
		Timestamp: "2026-01-01T00:00:00Z",
		ToolCalls: []db.ToolCall{
			{
				ToolName:      "Bash",
				Category:      "Bash",
				ToolUseID:     "tu0",
				InputJSON:     `{"command":"echo ZERO-AKIA"}`,
				ResultContent: "ZERO-AKIA",
			},
			{
				ToolName:      "Bash",
				Category:      "Bash",
				ToolUseID:     "tu1",
				InputJSON:     `{"command":"echo secret"}`,
				ResultContent: "AKIA7QHWN2DKR4FYPLJM",
			},
		},
	}}
	require.NoError(t, srcDB.ReplaceSessionMessages(ctx, "s1", msgs),
		"ReplaceSessionMessages")

	// Finding at call_index=1 (second tool call), tool_result location.
	finding := db.SecretFinding{
		SessionID:      "s1",
		RuleName:       "aws-access-key",
		Confidence:     "definite",
		LocationKind:   "tool_result",
		MessageOrdinal: 0,
		CallIndex:      coretest.Ptr(1),
		MatchStart:     0,
		MatchEnd:       20,
		MatchIndex:     0,
		RedactedMatch:  "AKIA…MPLE",
	}
	require.NoError(t, annotationdb.New(srcDB).ReplaceSessionSecretFindings(ctx,
		"s1", []db.SecretFinding{finding}, 1, "rulesv1",
	), "ReplaceSessionSecretFindings")
	srcDB.Close()

	// --- Destination DB: copy orphaned data ---
	dstPath := filepath.Join(dir, "new.db")
	dstDBCore, err := db.Open(ctx, dstPath)
	require.NoError(t, err, "Open dst")
	dstDB := New(dstDBCore)
	defer dstDB.Close()

	count, err := dstDB.CopyOrphanedDataFrom(t.Context(), srcPath)
	require.NoError(t, err, "CopyOrphanedDataFrom")
	require.Equal(t, 1, count, "expected 1 orphaned session")

	// --- Verify: call_index=1 must resolve to the SECOND tool call ---
	findings, err := annotationdb.New(dstDB.DB).SessionSecretFindings(ctx, "s1")
	require.NoError(t, err, "SessionSecretFindings")
	require.Len(t, findings, 1)
	f := findings[0]
	require.NotNil(t, f.CallIndex, "CallIndex")
	require.Equal(t, 1, *f.CallIndex, "CallIndex")

	got, ok, err := annotationdb.New(dstDB.DB).SecretFindingSource(ctx, f)
	require.NoError(t, err, "SecretFindingSource")
	require.True(t, ok, "SecretFindingSource returned ok=false; "+
		"tool call order corrupted during orphan copy")
	const wantContent = "AKIA7QHWN2DKR4FYPLJM"
	assert.Equal(t, wantContent, got,
		"SecretFindingSource (call_index=1 resolved to wrong tool call; "+
			"ORDER BY otc.id may be missing from orphan copy)")
}
