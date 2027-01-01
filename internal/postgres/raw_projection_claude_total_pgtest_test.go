//go:build pgtest

package postgres

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/rawderive"
)

// claudeSplitOutcome carries a Claude session whose stored total counts one
// split response twice (460 + 465) the way captures before the split-response
// fix did.
func claudeSplitOutcome() rawderive.ParsedManifest {
	return rawderive.ParsedManifest{Outcome: parser.ParseOutcome{
		ResultSetComplete: true,
		ForceReplace:      true,
		Results: []parser.ParseResultOutcome{{Result: parser.ParseResult{
			Session: parser.ParsedSession{
				ID:                   "claude:split",
				SourceSessionID:      "split",
				Agent:                parser.AgentClaude,
				Project:              "synthetic",
				Machine:              "capture-device",
				StartedAt:            time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
				TotalOutputTokens:    925,
				HasTotalOutputTokens: true,
				// History preservation applies only to Claude .jsonl transcripts.
				File: parser.FileInfo{
					Path: "/home/user/.claude/projects/synthetic/split.jsonl",
					Size: 4096,
				},
			},
			Messages: []parser.ParsedMessage{
				{Ordinal: 0, Role: parser.RoleUser, Content: "hi"},
				{
					Ordinal: 1, Role: parser.RoleAssistant, Content: "part of it",
					ClaudeMessageID: "msg-a", ClaudeRequestID: "req-1",
					OutputTokens: 460, HasOutputTokens: true,
				},
				{
					Ordinal: 2, Role: parser.RoleAssistant, Content: "all of it",
					ClaudeMessageID: "msg-a", ClaudeRequestID: "req-1",
					OutputTokens: 465, HasOutputTokens: true,
				},
			},
		}}},
	}}
}

// A retained pre-290 Claude session whose stored dialogue rows are refreshed
// in place advances its stored version during the refresh. The total must be
// normalized in that same projection so readers that stop subtracting the
// split response do not show it twice.
func TestRawProjectionDialogueRefreshNormalizesRetainedClaudeTotal(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := t.Context()
	outcome := claudeSplitOutcome()
	m, receipt := f.accept(t, "device-a", "initial", "", parser.AgentClaude)
	require.NoError(t, f.sink.Project(ctx, f.lease(t, m), m, outcome))
	before, err := f.sink.Resolve(ctx, "claude:split")
	require.NoError(t, err)

	// Model a row written before the split-response version: the doubled
	// total, the old version, and stored dialogue text that a reparse of the
	// same content refreshes in place.
	_, err = f.runtime.ExecContext(ctx,
		`UPDATE sessions SET total_output_tokens=925, data_version=234, pr_links='' WHERE id=$1`,
		before.SessionID,
	)
	require.NoError(t, err)
	_, err = f.runtime.ExecContext(ctx,
		`UPDATE messages SET dialogue_text='stale', dialogue_is_content=false WHERE session_id=$1 AND ordinal=0`,
		before.SessionID,
	)
	require.NoError(t, err)

	m, _ = f.accept(t, "device-a", "reparse", receipt.Receipt, parser.AgentClaude)
	require.NoError(t, f.sink.Project(ctx, f.lease(t, m), m, outcome))

	after, err := f.sink.Resolve(ctx, "claude:split")
	require.NoError(t, err)
	assert.Equal(t, before.SessionID, after.SessionID)
	var total, version int
	var has bool
	require.NoError(t, f.runtime.QueryRowContext(ctx,
		`SELECT total_output_tokens, has_total_output_tokens, data_version FROM sessions WHERE id=$1`,
		after.SessionID,
	).Scan(&total, &has, &version))
	assert.Equal(t, 465, total)
	assert.True(t, has)
	assert.Equal(t, db.CurrentMirrorDataVersion(), version)
}
