package db

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type capturedSessionExportQuery struct {
	query string
	args  []any
}

type sessionExportQueryCapture struct {
	inner   SessionExportQuerier
	queries []capturedSessionExportQuery
}

func (c *sessionExportQueryCapture) QueryContext(
	ctx context.Context, query string, args ...any,
) (*sql.Rows, error) {
	c.queries = append(c.queries, capturedSessionExportQuery{
		query: query,
		args:  append([]any(nil), args...),
	})
	return c.inner.QueryContext(ctx, query, args...)
}

func (c *sessionExportQueryCapture) QueryRowContext(
	ctx context.Context, query string, args ...any,
) *sql.Row {
	return c.inner.QueryRowContext(ctx, query, args...)
}

func TestSessionExportClaudeSnapshotPeersUsesSnapshotIndex(t *testing.T) {
	t.Parallel()
	d := testSessionExportDB(t)
	ctx := t.Context()
	const pairCount = MaxSQLVars/2 + 1

	pageRows := make([]UsageScanRow, 0, pairCount)
	for i := range pairCount {
		pageRows = append(pageRows, UsageScanRow{
			SessionID:       fmt.Sprintf("page-%03d", i),
			ClaudeMessageID: fmt.Sprintf("message-%03d", i),
			ClaudeRequestID: fmt.Sprintf("request-%03d", i),
		})
	}
	pageRows[0].SessionID = "page-owned"

	for _, id := range []string{
		"page-owned", "peer-first", "peer-last", "cross-pair", "unmatched",
		"empty-message", "empty-request",
	} {
		insertExportSession(t, d, Session{
			ID: id, Project: "snapshot-index", Machine: "local", Agent: "claude",
			StartedAt: Ptr("2026-05-01T10:00:00Z"),
			EndedAt:   Ptr("2026-05-01T10:01:00Z"),
		})
	}
	message := func(sessionID, messageID, requestID string) Message {
		return Message{
			SessionID:       sessionID,
			Ordinal:         0,
			Role:            "assistant",
			Timestamp:       "2026-05-01T10:00:00Z",
			Model:           "model-computed",
			ClaudeMessageID: messageID,
			ClaudeRequestID: requestID,
			TokenUsage:      jsontext.Value(`{"input_tokens":1,"output_tokens":1}`),
		}
	}
	insertMessages(t, d,
		message("page-owned", "message-000", "request-000"),
		message("peer-first", "message-001", "request-001"),
		message("peer-last", "message-250", "request-250"),
		message("cross-pair", "message-001", "request-002"),
		message("unmatched", "message-outside", "request-outside"),
		message("empty-message", "", "request-001"),
		message("empty-request", "message-001", ""),
	)

	capture := &sessionExportQueryCapture{inner: d.Reader()}
	peers, err := sessionExportClaudeSnapshotPeers(
		ctx, capture, pageRows, []string{"page-owned"},
	)
	require.NoError(t, err)
	// Two chunked covering-index probes + one session-meta lookup + one peer-row hydration.
	require.Len(t, capture.queries, 4)
	require.Len(t, capture.queries[0].args, MaxSQLVars)
	require.Len(t, capture.queries[1].args, 2)

	for i := range 2 {
		captured := capture.queries[i]
		assert.Contains(t, captured.query, "m.claude_message_id != ''")
		assert.Contains(t, captured.query,
			"(m.claude_message_id, m.claude_request_id) IN (VALUES")

		planRows, planErr := d.Reader().QueryContext(
			ctx, "EXPLAIN QUERY PLAN "+captured.query, captured.args...,
		)
		require.NoError(t, planErr)
		defer planRows.Close()
		details := explainQueryPlanDetails(t, planRows)
		plan := strings.Join(details, "\n")
		t.Logf("captured production probe %d: args=%d plan=%s",
			i+1, len(captured.args), strings.Join(details, " | "))
		assert.Regexp(t,
			`SEARCH m USING (COVERING )?INDEX idx_messages_claude_snapshot \(claude_message_id=\? AND claude_request_id=\?\)`, plan,
			"probe %d must use both Claude snapshot identity columns", i)
	}
	hydratePlanRows, hydratePlanErr := d.Reader().QueryContext(
		ctx, "EXPLAIN QUERY PLAN "+capture.queries[3].query, capture.queries[3].args...,
	)
	require.NoError(t, hydratePlanErr)
	defer hydratePlanRows.Close()
	hydratePlan := strings.Join(explainQueryPlanDetails(t, hydratePlanRows), "\n")
	assert.Contains(t, hydratePlan,
		"(session_id=? AND ordinal=?)",
		"peer hydration must seek discovered (session_id, ordinal) pairs directly")

	require.Len(t, peers, 2)
	gotIDs := make([]string, 0, len(peers))
	for _, peer := range peers {
		gotIDs = append(gotIDs, peer.SessionID)
	}
	assert.Equal(t, []string{"peer-first", "peer-last"}, gotIDs)
	assert.NotContains(t, gotIDs, "page-owned")
	assert.NotContains(t, gotIDs, "cross-pair")
	assert.NotContains(t, gotIDs, "empty-message")
	assert.NotContains(t, gotIDs, "empty-request")
	assert.NotContains(t, gotIDs, "unmatched")
	assert.Equal(t, "message-001", peers[0].ClaudeMessageID)
	assert.Equal(t, "request-001", peers[0].ClaudeRequestID)
	assert.Equal(t, "message-250", peers[1].ClaudeMessageID)
	assert.Equal(t, "request-250", peers[1].ClaudeRequestID)
}

func testSessionExportDB(t *testing.T) *DB {
	t.Helper()
	d := testDB(t)
	require.NoError(t, d.SetDatabaseIDForTest(
		t.Context(), "session-export-db"),
		"set session export database id")
	return d
}

func insertExportSession(t *testing.T, d *DB, s Session) {
	t.Helper()
	if s.Machine == "" {
		s.Machine = defaultMachine
	}
	if s.Agent == "" {
		s.Agent = defaultAgent
	}
	if s.MessageCount == 0 {
		s.MessageCount = 1
	}
	require.NoError(t, d.UpsertSession(t.Context(), s), "upsert export session %s", s.ID)
}
