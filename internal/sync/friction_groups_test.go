package sync

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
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
	require.Len(t, want.Groups, 1)
	assert.Equal(t, 2, want.Groups[0].OccurrenceCount)
	assert.Equal(t, 2, want.Groups[0].SessionCount)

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
	assert.Equal(t, 2, pending.PendingSessions)
	assert.Empty(t, pending.Groups)
	legacy, _, err := fx.db.ListFrictionFindings(ctx, db.FrictionFindingFilter{Kind: "error"})
	require.NoError(t, err)
	require.Len(t, legacy, 2, "legacy findings remain readable before upgrade")
	fingerprint := legacy[0].Fingerprint
	const date = "2026-09-16"
	require.NoError(t, fx.db.SaveFrictionDigest(ctx, db.FrictionDigest{Date: date, Revision: 1}, nil,
		[]db.FrictionPatternUpdate{{Fingerprint: fingerprint, Kind: "error", Date: date, SubjectID: legacy[0].SessionID, Occurrences: 1}}))
	require.NoError(t, fx.db.SaveFrictionIssueLink(ctx, db.FrictionIssueLink{
		Fingerprint: fingerprint, IssueUID: "issue-1", Source: db.FrictionIssueSourceManual,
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
	findings, _, err := fx.db.ListFrictionFindings(ctx, db.FrictionFindingFilter{Kind: "error"})
	require.NoError(t, err)
	assert.Equal(t, legacyFingerprints(legacy), legacyFingerprints(findings))
	patterns, _, err := fx.db.ListFrictionPatterns(ctx, db.FrictionPatternFilter{Fingerprints: []string{fingerprint}})
	require.NoError(t, err)
	require.Len(t, patterns, 1)
	assert.Equal(t, 1, patterns[0].OccurrenceCount)
	require.NotNil(t, patterns[0].Issue)
	assert.Equal(t, "issue-1", patterns[0].Issue.IssueUID)
}

func TestFrictionGroupsFromCodexPatchWallTime(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	day := filepath.Join(root, "2026", "07", "08")
	require.NoError(t, os.MkdirAll(day, 0o755))
	const start = "2026-07-08T03:20:43Z"
	const call = `{"timestamp":"2026-07-08T03:20:43.339Z","type":"response_item","payload":{"type":"custom_tool_call","status":"completed","call_id":"call_abc","name":"apply_patch","input":"*** Begin Patch\n*** Update File: sample.txt\n@@\n-original\n+changed\n*** End Patch"}}`
	const output = `{"timestamp":"2026-07-08T03:20:43.376Z","type":"response_item","payload":{"type":"custom_tool_call_output","call_id":"call_abc","output":%q}}`
	const failed = "Exit code: 1\nWall time: %s seconds\nOutput:\nFailed to write file /workspace/sample.txt\n"
	const succeeded = "Exit code: 0\nWall time: 0 seconds\nOutput:\nSuccess. Updated the following files:\nM sample.txt\n"
	var ids, paths []string
	for i, text := range []string{fmt.Sprintf(failed, "0"), fmt.Sprintf(failed, "0.03"), succeeded} {
		id := fmt.Sprintf("a0000000-0000-7000-8000-00000000000%d", i)
		name := filepath.Join(day, "rollout-2026-07-08T03-20-43-"+id+".jsonl")
		lines := testjsonl.JoinJSONL(testjsonl.CodexSessionMetaJSON(id, "/workspace", "user", start),
			testjsonl.CodexMsgJSON("user", "apply the patch", start), call, fmt.Sprintf(output, text))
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
	// Model a pre-grouping archive that considered both failed patches completed.
	// Backfill must recover the failures from the stored results alone.
	const oldVersion = "friction-v2"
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
	require.Len(t, report.Groups, 1)
	assert.Zero(t, report.PendingSessions)
	group := report.Groups[0]
	assert.Equal(t, "apply_patch", group.ToolName)
	assert.Equal(t, 2, group.OccurrenceCount)
	assert.Equal(t, 2, group.SessionCount)
	require.Len(t, group.References, 2)
	var referenced []string
	for _, ref := range group.References {
		referenced = append(referenced, ref.SessionID)
		msgs, err := archive.GetMessages(ctx, ref.SessionID, ref.MessageOrdinal, 1, true)
		require.NoError(t, err)
		require.Len(t, msgs, 1)
		assert.Equal(t, ref.MessageOrdinal, msgs[0].Ordinal)
		require.Len(t, msgs[0].ToolCalls, 1)
		require.Zero(t, ref.CallIndex)
		require.Len(t, msgs[0].ToolCalls[0].ResultEvents, 1)
		event := msgs[0].ToolCalls[0].ResultEvents[0]
		assert.Equal(t, "custom_tool_call_output", event.Source)
		assert.Equal(t, "completed", event.Status, "classification must not rewrite archived result events")
		assert.Contains(t, event.Content, "Wall time:")
	}
	assert.ElementsMatch(t, ids[:2], referenced)
}

func legacyFingerprints(findings []db.FrictionFinding) []string {
	out := make([]string, len(findings))
	for i, finding := range findings {
		out[i] = finding.Fingerprint
	}
	slices.Sort(out)
	return out
}
