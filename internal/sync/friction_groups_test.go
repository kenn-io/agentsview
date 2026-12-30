package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestFrictionGroupsBackfillFromSavedTranscript(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fx := newFrictionFixture(t)
	const toolUse = `{"type":"assistant","uuid":"a1","timestamp":"2026-09-16T01:00:04Z","message":{"id":"msg_one","content":[{"type":"tool_use","id":"call-1","name":"Bash","input":{"command":"tsc"}}]}}`
	const result = `{"type":"user","uuid":"r1","parentUuid":"a1","timestamp":"2026-09-16T01:00:05Z","message":{"content":[{"type":"tool_result","tool_use_id":"call-1","content":"src/items.ts:%d:3: error TS2304: Cannot find name 'item'.","is_error":true}]}}`
	paths := []string{
		writeFrictionClaudeSession(t, fx.claudeDir, "group-a", toolUse, fmt.Sprintf(result, 8)),
		writeFrictionClaudeSession(t, fx.claudeDir, "group-b", toolUse, fmt.Sprintf(result, 15)),
	}
	require.Equal(t, 2, syncAndReview(t, fx).Synced)
	want, err := fx.db.FrictionErrorGroups(ctx, "", 100)
	require.NoError(t, err)
	require.Len(t, want, 1)
	assert.Equal(t, 2, want[0].OccurrenceCount)
	assert.Equal(t, 2, want[0].SessionCount)

	const oldVersion = "friction-v2"
	for _, path := range paths {
		id := fx.sessionIDFor(t, path)
		findings, err := fx.db.SessionFrictionFindings(ctx, id)
		require.NoError(t, err)
		for i := range findings {
			findings[i].ErrorGroupKey = nil
			findings[i].RulesVersion = oldVersion
		}
		require.NoError(t, fx.db.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{
			Findings: findings, RulesVersion: oldVersion, Hash: db.FrictionHash(findings, oldVersion),
		}}))
		require.NoError(t, os.Remove(path))
	}
	pending, err := fx.db.FrictionErrorGroups(ctx, "", 100)
	require.NoError(t, err)
	assert.Empty(t, pending)
	legacy, _, err := fx.db.ListFrictionFindings(ctx, frictiondb.FrictionFindingFilter{Kind: "error"})
	require.NoError(t, err)
	require.Len(t, legacy, 2, "legacy findings remain readable before upgrade")
	fingerprint := legacy[0].Fingerprint
	const date = "2026-09-16"
	require.NoError(t, fx.db.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{Date: date, Revision: 1}, nil,
		[]frictiondb.FrictionPatternUpdate{{Fingerprint: fingerprint, Kind: "error", Date: date, SubjectID: legacy[0].SessionID, Occurrences: 1}}))
	require.NoError(t, fx.db.SaveFrictionIssueLink(ctx, frictiondb.FrictionIssueLink{
		Fingerprint: fingerprint, IssueUID: "issue-1", Source: frictiondb.FrictionIssueSourceManual,
	}))

	processed, err := fx.engine.BackfillFriction(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, processed, "backfill uses the archive, even without the source files")
	processed, err = fx.engine.BackfillFriction(ctx)
	require.NoError(t, err)
	assert.Zero(t, processed)
	got, err := fx.db.FrictionErrorGroups(ctx, "", 100)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	findings, _, err := fx.db.ListFrictionFindings(ctx, frictiondb.FrictionFindingFilter{Kind: "error"})
	require.NoError(t, err)
	assert.Equal(t, legacyFingerprints(legacy), legacyFingerprints(findings))
	patterns, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{fingerprint}})
	require.NoError(t, err)
	require.Len(t, patterns, 1)
	assert.Equal(t, 1, patterns[0].OccurrenceCount)
	require.NotNil(t, patterns[0].Issue)
	assert.Equal(t, "issue-1", patterns[0].Issue.IssueUID)
}

func TestFrictionGroupsFromCodexPatchWallTime(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	day := filepath.Join(root, "2024", "01", "01")
	require.NoError(t, os.MkdirAll(day, 0o755))
	const start = "2024-01-01T10:00:00Z"
	failed := func(seconds string) string {
		return strings.Replace(codexPatchWriteFailed, "0.1 seconds", seconds+" seconds", 1)
	}
	var ids, paths []string
	for i, text := range []string{failed("0"), failed("0.03"), codexPatchWriteOK} {
		id := fmt.Sprintf("a0000000-0000-7000-8000-00000000000%d", i)
		name := filepath.Join(day, "rollout-2024-01-01T10-00-00-"+id+".jsonl")
		lines := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(id, "/workspace", "user", start),
			testjsonl.CodexMsgJSON("user", "apply the patch", start), codexPatchCallLine(0), codexPatchOutputLine(0, text))
		require.NoError(t, os.WriteFile(name, []byte(lines), 0o600))
		ids = append(ids, "codex:"+id)
		paths = append(paths, name)
	}
	ctx := t.Context()
	archive := openTestDB(t)
	engine := NewEngine(ctx, archive, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local", FrictionEnabled: true,
	})
	t.Cleanup(engine.Close)
	require.Equal(t, 3, engine.SyncAll(ctx, nil).Synced)
	// Model an archive from the previous rules that considered both failed patches completed.
	// Backfill must recover the failures from the stored results alone.
	const oldVersion = "friction-v10"
	for i, id := range ids {
		require.NoError(t, archive.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{
			RulesVersion: oldVersion, Hash: db.FrictionHash(nil, oldVersion),
		}}))
		require.NoError(t, os.Remove(paths[i]))
	}
	processed, err := engine.BackfillFriction(ctx)
	require.NoError(t, err)
	require.Equal(t, len(ids), processed)
	report, err := archive.FrictionErrorGroups(ctx, "", 100)
	require.NoError(t, err)
	require.Len(t, report, 1)
	group := report[0]
	assert.Equal(t, "apply_patch", group.ToolName)
	assert.Equal(t, 2, group.OccurrenceCount)
	assert.Equal(t, 2, group.SessionCount)
	assert.Contains(t, ids[:2], group.SessionID)
	msgs, err := archive.GetMessages(ctx, group.SessionID, group.MessageOrdinal, 1, true)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	require.Len(t, msgs[0].ToolCalls, 1)
	require.Len(t, msgs[0].ToolCalls[0].ResultEvents, 1)
	event := msgs[0].ToolCalls[0].ResultEvents[0]
	assert.Equal(t, "custom_tool_call_output", event.Source)
	assert.Equal(t, "completed", event.Status, "classification must not rewrite archived result events")
}

func legacyFingerprints(findings []db.FrictionFinding) []string {
	out := make([]string, len(findings))
	for i, finding := range findings {
		out[i] = finding.Fingerprint
	}
	slices.Sort(out)
	return out
}
