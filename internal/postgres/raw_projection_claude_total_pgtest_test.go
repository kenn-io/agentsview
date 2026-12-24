//go:build pgtest

package postgres

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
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
				{Ordinal: 1, Role: parser.RoleAssistant, Content: "part of it",
					ClaudeMessageID: "msg-a", ClaudeRequestID: "req-1",
					OutputTokens: 460, HasOutputTokens: true},
				{Ordinal: 2, Role: parser.RoleAssistant, Content: "all of it",
					ClaudeMessageID: "msg-a", ClaudeRequestID: "req-1",
					OutputTokens: 465, HasOutputTokens: true},
			},
		}}},
	}}
}

// A retained Claude payload keeps its old doubled total until the stored
// version advances past ClaudeSplitResponseDataVersion; materializing it or
// refreshing its metadata first recomputes the total from its messages.
func TestRawProjectionNormalizesRetainedClaudeOutputTotal(t *testing.T) {
	f := newProjectionFixture(t)
	outcome := claudeSplitOutcome()
	m, receipt := f.accept(t, "device-a", "initial", "", parser.AgentClaude)
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, outcome))
	before, err := f.sink.Resolve(t.Context(), "claude:split")
	require.NoError(t, err)

	readTotal := func(sessionID string) (total int64, version int) {
		t.Helper()
		require.NoError(t, f.runtime.QueryRowContext(t.Context(),
			`SELECT total_output_tokens, data_version FROM sessions WHERE id=$1`,
			sessionID,
		).Scan(&total, &version))
		return total, version
	}

	total, version := readTotal(before.SessionID)
	assert.Equal(t, int64(465), total)
	assert.Equal(t, db.CurrentMirrorDataVersion(), version)

	// Simulate a row stored before the split-response version with the old
	// doubled total, then let a shortened capture preserve the older payload.
	_, err = f.runtime.ExecContext(t.Context(),
		`UPDATE sessions SET total_output_tokens=925, data_version=234, pr_links='' WHERE id=$1`,
		before.SessionID,
	)
	require.NoError(t, err)
	var updatedBefore time.Time
	require.NoError(t, f.runtime.QueryRowContext(t.Context(),
		`SELECT updated_at FROM sessions WHERE id=$1`, before.SessionID,
	).Scan(&updatedBefore))
	var corpusBefore int64
	require.NoError(t, f.runtime.QueryRowContext(t.Context(),
		`SELECT corpus_revision FROM raw_corpus_state WHERE singleton=1`,
	).Scan(&corpusBefore))

	// A truncated Claude archive parse keeps the stored payload.
	outcome.Outcome.Results[0].Result.Messages = nil
	outcome.Outcome.Results[0].Result.Session.IsTruncated = true
	m, _ = f.accept(t, "device-a", "replay", receipt.Receipt, parser.AgentClaude)
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, outcome))

	after, err := f.sink.Resolve(t.Context(), "claude:split")
	require.NoError(t, err)
	assert.Equal(t, before.SessionID, after.SessionID)
	total, version = readTotal(after.SessionID)
	assert.Equal(t, int64(465), total)
	assert.Equal(t, db.CurrentMirrorDataVersion(), version)
	var updatedAfter time.Time
	require.NoError(t, f.runtime.QueryRowContext(t.Context(),
		`SELECT updated_at FROM sessions WHERE id=$1`, after.SessionID,
	).Scan(&updatedAfter))
	assert.True(t, updatedAfter.After(updatedBefore),
		"normalizing the total advances updated_at")
	var corpusAfter int64
	require.NoError(t, f.runtime.QueryRowContext(t.Context(),
		`SELECT corpus_revision FROM raw_corpus_state WHERE singleton=1`,
	).Scan(&corpusAfter))
	assert.Greater(t, corpusAfter, corpusBefore,
		"normalizing the total publishes a new corpus revision")
}

// TestRawProjectionSplitResponseReparseOneDeviceResolvesUniquely shares one
// pre-fix Claude capture between two devices, reparses only device-a with the
// split-response parser, and checks that the public identifier still resolves
// to one revision: the stale aggregate is an older reading of the same
// messages, not a conflicting capture.
func TestRawProjectionSplitResponseReparseOneDeviceResolvesUniquely(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := t.Context()

	// Both devices captured the session before the split-response version,
	// whose stored total counts the split response twice.
	mA, receiptA := f.accept(t, "device-a", "initial", "", parser.AgentClaude)
	require.NoError(t, f.sink.Project(ctx, f.lease(t, mA), mA, claudeSplitOutcome()))
	mB, _ := f.accept(t, "device-b", "initial", "", parser.AgentClaude)
	require.NoError(t, f.sink.Project(ctx, f.lease(t, mB), mB, claudeSplitOutcome()))
	before, err := f.sink.Resolve(ctx, "claude:split")
	require.NoError(t, err)
	require.Equal(t, RawIdentityUnique, before.State)

	// Reparse only device-a with the corrected total.
	corrected := claudeSplitOutcome()
	corrected.Outcome.Results[0].Result.Session.TotalOutputTokens = 465
	reparse, _ := f.accept(t, "device-a", "reparse", receiptA.Receipt, parser.AgentClaude)
	require.NoError(t, f.sink.Project(ctx, f.lease(t, reparse), reparse, corrected))

	resolved, err := f.sink.Resolve(ctx, "claude:split")
	require.NoError(t, err)
	assert.Equal(t, RawIdentityUnique, resolved.State,
		"reparsing one device keeps the shared public identifier unique")
	var total int
	require.NoError(t, f.runtime.QueryRowContext(ctx,
		`SELECT total_output_tokens FROM sessions WHERE id=$1`, resolved.SessionID).Scan(&total))
	assert.Equal(t, 465, total, "the corrected capture is the selected revision")

	var groupID string
	require.NoError(t, f.runtime.QueryRowContext(ctx,
		`SELECT raw_group_id FROM sessions WHERE id=$1`, resolved.SessionID).Scan(&groupID))
	var branches, captured, selected int
	require.NoError(t, f.runtime.QueryRowContext(ctx, `
		SELECT count(*), count(DISTINCT captured_session_id), count(DISTINCT session_id)
		FROM raw_session_branches WHERE group_id=$1 AND active`, groupID,
	).Scan(&branches, &captured, &selected))
	assert.Equal(t, 2, branches)
	assert.Equal(t, 2, captured, "each device keeps its captured revision")
	assert.Equal(t, 1, selected, "both branches select one current revision")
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

	m, receipt = f.accept(t, "device-a", "reparse", receipt.Receipt, parser.AgentClaude)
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
	assert.Equal(t, 465, usagedb.SessionOutputTotalForUsage(total, 460, version),
		"the normalized total is not subtracted or counted twice")

	// A later pass leaves the normalized total alone.
	m, _ = f.accept(t, "device-a", "refresh", receipt.Receipt, parser.AgentClaude)
	require.NoError(t, f.sink.Project(ctx, f.lease(t, m), m, outcome))
	require.NoError(t, f.runtime.QueryRowContext(ctx,
		`SELECT total_output_tokens, data_version FROM sessions WHERE id=$1`, after.SessionID,
	).Scan(&total, &version))
	assert.Equal(t, 465, total)
	assert.Equal(t, db.CurrentMirrorDataVersion(), version)
}
