package sync

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestFrictionRawInput(t *testing.T) {
	t.Parallel()
	msgs := []db.Message{
		{
			Ordinal: 0, Role: "user", Content: "please fix it",
			Timestamp: "2026-09-16T01:00:00Z",
		},
		{
			Ordinal: 2, Role: "assistant", Content: "[Bash] make test",
			ThinkingText: "hmm", Timestamp: "2026-09-16T01:00:01.5Z",
			ContextTokens: 1200, HasContextTokens: true,
			ToolCalls: []db.ToolCall{
				{
					ToolName: "Bash", Category: "Bash",
					InputJSON: `{"command":"make test"}`, ResultContent: "old",
					ResultEvents: []db.ToolResultEvent{
						{Status: "running", Content: "partial"},
						{Status: "errored", Content: "boom"},
					},
				},
				{
					ToolName: "Read", Category: "Read", InputJSON: `{}`,
					ResultContent: "file body",
				},
			},
		},
		{
			Ordinal: 4, Role: "user", Content: "[Request interrupted by user]",
			IsSystem: true, SourceSubtype: "interrupted",
			Timestamp: "2026-09-16T01:00:04Z",
		},
		{
			Ordinal: 5, Role: "assistant", Content: "summary", IsSystem: true,
			IsCompactBoundary: true, SourceSubtype: "compact_boundary",
			Timestamp: "not a time",
		},
	}
	raw, calls := ingest.FrictionRawInput(msgs)
	require.Len(t, raw, 4, "every stored row is handed to the adapter")
	assert.Equal(t, 2, raw[1].Ordinal)
	assert.Equal(t, "hmm", raw[1].ThinkingText)
	assert.Equal(t, 1200, raw[1].ContextTokens)
	assert.True(t, raw[1].HasContextTokens)
	assert.True(t, raw[2].IsSystem)
	assert.Equal(t, "interrupted", raw[2].SourceSubtype)
	assert.True(t, raw[3].IsCompactBoundary)
	assert.True(t, raw[3].Timestamp.IsZero(), "unparseable timestamps map to zero")
	msgTime := time.Date(2026, 9, 16, 1, 0, 1, 500000000, time.UTC)
	require.Len(t, calls, 2)
	assert.Equal(t, friction.RawToolCall{
		MessageOrdinal: 2, CallIndex: 0, ToolName: "Bash", Category: "Bash",
		InputJSON: `{"command":"make test"}`, ResultContent: "old",
		LastEventContent: "boom", EventStatus: "errored",
		Timestamp: msgTime,
	}, calls[0])
	assert.Equal(t, 1, calls[1].CallIndex)
	assert.Empty(t, calls[1].EventStatus)
	assert.Equal(t, msgTime, calls[1].Timestamp,
		"calls take the owning message timestamp")
}

func TestComputeSessionFrictionEditChurnUsesTranscriptFilePath(t *testing.T) {
	t.Parallel()
	const sessionID = "friction-transcript-edit-churn"
	messages := make([]db.Message, 3)
	toolNames := []string{"Edit", "apply_patch", "write_file"}
	for i := range messages {
		messages[i] = db.Message{
			SessionID: sessionID, Ordinal: i, Role: "assistant",
			ToolCalls: []db.ToolCall{{
				ToolName: toolNames[i], Category: "Edit",
				InputJSON: `{"file_path":"src/main.go"}`,
				FilePath:  "src/main.go",
			}},
		}
	}

	session, projected := db.ProjectSessionForStoragePolicy(
		db.Session{ID: sessionID, Agent: "codex"},
		messages, config.ArchiveContentTranscripts,
	)
	for _, message := range projected {
		require.Len(t, message.ToolCalls, 1)
		assert.Empty(t, message.ToolCalls[0].InputJSON)
		assert.Equal(t, "src/main.go", message.ToolCalls[0].FilePath)
	}

	update, err := ingest.ComputeSessionFriction(session, projected, nil,
		ingest.FrictionOptions{RedactedToolRenderings: true},
	)
	require.NoError(t, err)
	require.Len(t, update.Findings, 1)
	assert.Equal(t, string(friction.KindPattern), update.Findings[0].Kind)
	assert.Equal(t, friction.PatternDetector(friction.PatternEditChurn),
		update.Findings[0].Detector)
	assert.Equal(t, "edit churn: `main.go` edited 3 times within 10 messages",
		update.Findings[0].Text)
}

func TestFrictionIsSubAgent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		s    db.Session
		want bool
	}{
		{"root", db.Session{}, false},
		{"subagent", db.Session{ParentSessionID: new("p"), RelationshipType: "subagent"}, true},
		{"continuation", db.Session{ParentSessionID: new("p"), RelationshipType: "continuation"}, false},
		{"empty parent", db.Session{ParentSessionID: new(""), RelationshipType: "subagent"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tt.want, ingest.FrictionIsSubAgent(tt.s))
		})
	}
}

func frictionTestMessages(sessionID string) []db.Message {
	return []db.Message{
		{
			SessionID: sessionID, Ordinal: 0, Role: "user", Content: "please fix the failing build",
			Timestamp: "2026-09-16T01:00:00Z",
		},
		{
			SessionID: sessionID, Ordinal: 1, Role: "assistant", Content: "Sure, I'll hardcode the path for now.",
			Timestamp: "2026-09-16T01:00:01Z",
		},
		{
			SessionID: sessionID, Ordinal: 2, Role: "user", Content: "no, use the config file instead",
			Timestamp: "2026-09-16T01:00:02Z",
		},
		{
			SessionID: sessionID, Ordinal: 3, Role: "assistant", Content: "Understood.",
			Timestamp: "2026-09-16T01:00:03Z",
		},
		{
			SessionID: sessionID, Ordinal: 4, Role: "user", Content: "this is broken again, same error!!!",
			Timestamp: "2026-09-16T01:00:04Z",
		},
		{
			SessionID: sessionID, Ordinal: 5, Role: "user", Content: "[Request interrupted by user]",
			IsSystem: true, SourceSubtype: "interrupted",
			Timestamp: "2026-09-16T01:00:05Z",
		},
	}
}

func TestComputeSessionFriction(t *testing.T) {
	t.Parallel()
	s := db.Session{ID: "s1", Agent: "claude", Machine: "local"}
	u, err := ingest.ComputeSessionFriction(s, frictionTestMessages("s1"), nil, ingest.FrictionOptions{})
	require.NoError(t, err)
	require.Len(t, u.Findings, 4)
	assert.Equal(t, friction.RulesVersion, u.RulesVersion)

	var kinds []string
	for i, f := range u.Findings {
		kinds = append(kinds, f.Kind+":"+f.Detector)
		assert.Equal(t, i, f.Seq)
		assert.Equal(t, "s1", f.SessionID)
		assert.Equal(t, friction.RulesVersion, f.RulesVersion)
		assert.Len(t, f.Fingerprint, len("fl1:")+64)
	}
	assert.Equal(t, []string{
		"correction:correction.coding",
		"workaround:workaround",
		"frustration:frustration",
		"interruption:interruption",
	}, kinds, "detector order; frustration and interruption persist")
	assert.Equal(t, db.FrictionHash(u.Findings, friction.RulesVersion), u.Hash)
	require.NotNil(t, u.Findings[0].MessageOrdinal)
	assert.Equal(t, 2, *u.Findings[0].MessageOrdinal)
	assert.Equal(t, "no, use the config file instead", u.Findings[0].Text)
	require.NotNil(t, u.Findings[3].MessageOrdinal)
	assert.Equal(t, 5, *u.Findings[3].MessageOrdinal)
	assert.Empty(t, u.Findings[3].Text, "interruption findings carry no text")
}

func TestComputeSessionFrictionRecoversPanic(t *testing.T) {
	t.Parallel()
	s := db.Session{ID: "s1"}
	_, err := ingest.ComputeSessionFriction(s, frictionTestMessages("s1"), nil,
		ingest.FrictionOptions{Review: func(friction.SessionInput) []friction.Signal {
			panic("detector bug")
		}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "detector bug")
}

func writeFrictionClaudeSession(t *testing.T, dir, name string, extra ...string) string {
	t.Helper()
	b := testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-09-16T01:00:00Z", "please fix the failing build").
		AddClaudeAssistant("2026-09-16T01:00:01Z", "Sure, I'll hardcode the path for now.").
		AddClaudeUser("2026-09-16T01:00:02Z", "no, use the config file instead").
		AddClaudeAssistant("2026-09-16T01:00:03Z", "Understood.")
	for _, line := range extra {
		b = b.AddRaw(line)
	}
	path := filepath.Join(dir, "proj", name+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(b.String()), 0o644))
	return path
}

// newFrictionFixture is newEngineFixture with Friction Log review enabled.
func newFrictionFixture(t *testing.T) *engineFixture {
	t.Helper()
	fx := newEngineFixture(t)
	fx.engine.frictionEnabled = true
	return fx
}

// syncAndReview syncs, then runs the review pass the daemon starts after a
// sync.
func syncAndReview(t *testing.T, fx *engineFixture) SyncStats {
	t.Helper()
	stats := fx.engine.SyncAll(t.Context(), nil)
	_, err := fx.engine.BackfillFriction(t.Context())
	require.NoError(t, err)
	return stats
}

func frictionKinds(t *testing.T, d *db.DB, id string) []string {
	t.Helper()
	got, err := d.SessionFrictionFindings(t.Context(), id)
	require.NoError(t, err)
	kinds := make([]string, 0, len(got))
	for _, f := range got {
		kinds = append(kinds, f.Kind+":"+f.Detector)
	}
	return kinds
}

func TestSyncPersistsFrictionFindings(t *testing.T) {
	t.Parallel()
	fx := newFrictionFixture(t)
	path := writeFrictionClaudeSession(t, fx.claudeDir, "friction-a",
		testjsonl.ClaudeAssistantJSON([]map[string]any{{
			"type": "tool_use", "id": "toolu_1", "name": "Bash",
			"input": map[string]string{"command": "go fmt ./..."},
		}}, "2026-09-16T01:00:04Z"),
		testjsonl.ClaudeToolResultUserJSON("toolu_1",
			"bash: go: command not found", "2026-09-16T01:00:05Z"),
		testjsonl.ClaudeAssistantJSON([]map[string]any{{
			"type": "tool_use", "id": "toolu_2", "name": "Bash",
			"input": map[string]string{"command": "go fmt ./..."},
		}}, "2026-09-16T01:00:06Z"),
		testjsonl.ClaudeToolResultUserJSON("toolu_2", "exit status 1", "2026-09-16T01:00:07Z"),
		testjsonl.ClaudeAssistantJSON([]map[string]any{{
			"type": "tool_use", "id": "toolu_3", "name": "Bash",
			"input": map[string]string{"command": "go fmt ./..."},
		}}, "2026-09-16T01:00:08Z"),
		testjsonl.ClaudeToolResultUserJSON("toolu_3", "", "2026-09-16T01:00:09Z"),
	)
	stats := fx.engine.SyncAll(t.Context(), nil)
	require.NotZero(t, stats.Synced)
	id := fx.sessionIDFor(t, path)
	synced, err := fx.db.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	assert.Empty(t, synced.FrictionRulesVersion, "sync leaves review to the background pass")
	assert.Empty(t, frictionKinds(t, fx.db, id))
	// A session already reviewed with the old semantics must be revisited.
	require.NoError(t, fx.db.UpdateSessionSignals(t.Context(), id, db.SessionSignalUpdate{
		Friction: &db.SessionFrictionUpdate{RulesVersion: "friction-v3"},
	}))
	_, err = fx.engine.BackfillFriction(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{
		"correction:correction.coding",
		"error:error",
		"workaround:workaround",
		"pattern:pattern.retry_loop",
	}, frictionKinds(t, fx.db, id))
	s, err := fx.db.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, 4, s.FrictionCount)
	assert.Equal(t, friction.RulesVersion, s.FrictionRulesVersion)
	assert.NotEmpty(t, s.FrictionHash)

	q := db.FrictionLookupQuery{Text: "bash: go: command not found", Tool: "Bash"}
	lookup, err := fx.db.LookupFrictionErrors(t.Context(), q)
	require.NoError(t, err)
	require.Len(t, lookup.Patterns, 1)
	require.Len(t, lookup.Repairs, 1)
	assert.Equal(t, id, lookup.Repairs[0].SessionID)
	assert.Equal(t, 8, lookup.Repairs[0].RepairOrdinal)
	assert.Equal(t, 1, lookup.Patterns[0].RepairedCount)
}

func TestFrictionRefreshesAfterIncrementalAppend(t *testing.T) {
	t.Parallel()
	fx := newFrictionFixture(t)
	path := writeFrictionClaudeSession(t, fx.claudeDir, "friction-grow")
	syncAndReview(t, fx)
	id := fx.sessionIDFor(t, path)
	before := frictionKinds(t, fx.db, id)

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	for _, line := range []string{
		testjsonl.ClaudeUserJSON("stop adding comments to every line", "2026-09-16T01:00:10Z"),
		testjsonl.ClaudeAssistantJSON("Leaving the rest for later; next session I will finish.", "2026-09-16T01:00:11Z"),
	} {
		_, err = f.WriteString(line + "\n")
		require.NoError(t, err)
	}
	require.NoError(t, f.Close())
	syncAndReview(t, fx)

	after := frictionKinds(t, fx.db, id)
	assert.Len(t, after, len(before)+2, "one new correction and one deferral")
	assert.Contains(t, after, "deferral:deferral")
	s, err := fx.db.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, friction.RulesVersion, s.FrictionRulesVersion)
}

func TestLinkSubagentSessionsRefreshesHierarchyDependentFriction(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"global", "changed_batch"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			fx := newFrictionFixture(t)
			ctx := t.Context()
			for _, session := range []db.Session{
				{ID: "parent", Project: "project", Machine: "local", Agent: "claude"},
				{ID: "child", Project: "project", Machine: "local", Agent: "claude", RelationshipType: "fork"},
			} {
				require.NoError(t, fx.db.UpsertSession(ctx, session))
			}
			require.NoError(t, fx.db.ReplaceSessionMessages(ctx, "child", []db.Message{{
				SessionID: "child", Ordinal: 0, Role: "user", Content: "run the task",
			}}))
			require.NoError(t, fx.db.ReplaceSessionMessages(ctx, "parent", []db.Message{{
				SessionID: "parent", Ordinal: 0, Role: "assistant", HasToolUse: true,
				ToolCalls: []db.ToolCall{{
					ToolName: "Agent", Category: "Task", SubagentSessionID: "child",
				}},
			}}))
			fx.engine.frictionReviewHook = func(in friction.SessionInput) []friction.Signal {
				if in.IsSubAgent {
					return nil
				}
				return []friction.Signal{{
					Kind: friction.KindPattern, SubjectID: in.SubjectID,
					SubjectKind: friction.SubjectSession, Detector: "test.hierarchy",
					Label: "hierarchy", Text: "root-only finding", Evidence: "root-only",
				}}
			}
			_, err := fx.engine.recomputeFrictionFromDatabase(ctx, fx.db, "child")
			require.NoError(t, err)
			require.Len(t, frictionKinds(t, fx.db, "child"), 1)

			if mode == "global" {
				linked, err := fx.engine.linkSubagentSessions(ctx)
				require.NoError(t, err)
				assert.Equal(t, 1, linked)
			} else {
				var stats SyncStats
				links := changedSessionLinks{"parent": {}}
				require.NoError(t, links.link(ctx, fx.engine, &stats))
				assert.Equal(t, 1, stats.LinksUpdated)
			}
			_, err = fx.engine.BackfillFriction(ctx)
			require.NoError(t, err)
			child, err := fx.db.GetSessionFull(ctx, "child")
			require.NoError(t, err)
			require.NotNil(t, child.ParentSessionID)
			assert.Equal(t, "parent", *child.ParentSessionID)
			assert.Equal(t, "subagent", child.RelationshipType)
			assert.Equal(t, friction.RulesVersion, child.FrictionRulesVersion)
			assert.Zero(t, child.FrictionCount)
			assert.Empty(t, frictionKinds(t, fx.db, "child"))
		})
	}
}

func TestQueuedSubagentParentRepairRefreshesFriction(t *testing.T) {
	t.Parallel()
	fx := newFrictionFixture(t)
	ctx := t.Context()
	oldParent := "old-parent"
	for _, session := range []db.Session{
		{ID: "spawner", Project: "project", Machine: "local", Agent: "claude"},
		{ID: "old-parent", Project: "project", Machine: "local", Agent: "claude"},
		{
			ID: "queued-child", Project: "project", Machine: "local",
			Agent: "claude", ParentSessionID: &oldParent,
			RelationshipType: "continuation",
		},
	} {
		require.NoError(t, fx.db.UpsertSession(ctx, session))
	}
	require.NoError(t, fx.db.ReplaceSessionMessages(ctx, "queued-child", []db.Message{{
		SessionID: "queued-child", Ordinal: 0, Role: "user", Content: "run the task",
	}}))
	require.NoError(t, fx.db.ReplaceSessionMessages(ctx, "spawner", []db.Message{{
		SessionID: "spawner", Ordinal: 0, Role: "assistant", HasToolUse: true,
		ToolCalls: []db.ToolCall{{
			ToolName: "Agent", Category: "Task", SubagentSessionID: "queued-child",
		}},
	}}))
	fx.engine.frictionReviewHook = func(in friction.SessionInput) []friction.Signal {
		if in.IsSubAgent {
			return nil
		}
		return []friction.Signal{{
			Kind: friction.KindPattern, SubjectID: in.SubjectID,
			SubjectKind: friction.SubjectSession, Detector: "test.hierarchy",
			Label: "hierarchy", Text: "root-only finding", Evidence: "root-only",
		}}
	}
	_, err := fx.engine.recomputeFrictionFromDatabase(ctx, fx.db, "queued-child")
	require.NoError(t, err)
	require.Len(t, frictionKinds(t, fx.db, "queued-child"), 1)
	require.NoError(t, fx.db.QueueSubagentParentRepairs(ctx, []string{"queued-child"}))

	fx.engine.syncMu.Lock()
	repaired, err := fx.db.RepairQueuedSubagentParentsContext(ctx, nil)
	fx.engine.syncMu.Unlock()
	require.NoError(t, err)
	assert.Equal(t, 1, repaired)
	_, err = fx.engine.BackfillFriction(ctx)
	require.NoError(t, err)

	child, err := fx.db.GetSessionFull(ctx, "queued-child")
	require.NoError(t, err)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "spawner", *child.ParentSessionID)
	assert.Equal(t, "subagent", child.RelationshipType)
	assert.Equal(t, friction.RulesVersion, child.FrictionRulesVersion)
	assert.Empty(t, frictionKinds(t, fx.db, "queued-child"))
}

func TestSyncPersistsInterruptionFinding(t *testing.T) {
	t.Parallel()
	fx := newFrictionFixture(t)
	path := writeFrictionClaudeSession(t, fx.claudeDir, "friction-interrupt",
		testjsonl.ClaudeUserJSON("[Request interrupted by user]", "2026-09-16T01:00:06Z"),
	)
	syncAndReview(t, fx)
	id := fx.sessionIDFor(t, path)

	got, err := fx.db.SessionFrictionFindings(t.Context(), id)
	require.NoError(t, err)
	var interruptions []db.FrictionFinding
	for _, f := range got {
		if f.Kind == "interruption" {
			interruptions = append(interruptions, f)
		}
	}
	require.Len(t, interruptions, 1, "one interrupted row, one finding")
	assert.Equal(t, "interruption", interruptions[0].Detector)
	assert.Empty(t, interruptions[0].Text)
	require.NotNil(t, interruptions[0].MessageOrdinal)
	s, err := fx.db.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, len(got), s.FrictionCount, "friction_count counts interruptions")
}

func TestFrictionSameOnSyncResyncAndBackfill(t *testing.T) {
	t.Parallel()
	fx := newFrictionFixture(t)
	path := writeFrictionClaudeSession(t, fx.claudeDir, "friction-stable")
	require.Equal(t, 1, syncAndReview(t, fx).Synced)
	id := fx.sessionIDFor(t, path)
	first, err := fx.db.SessionFrictionFindings(t.Context(), id)
	require.NoError(t, err)
	require.NotEmpty(t, first)
	firstSess, err := fx.db.GetSessionFull(t.Context(), id)
	require.NoError(t, err)

	stats := fx.engine.ResyncAll(t.Context(), nil)
	require.False(t, stats.Aborted, "warnings: %v", stats.Warnings)
	require.True(t, stats.ArchiveRebuilt)
	require.Equal(t, 1, stats.Synced)
	_, err = fx.engine.BackfillFriction(t.Context())
	require.NoError(t, err)
	afterResync, err := fx.db.SessionFrictionFindings(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, first, afterResync, "resync reproduces findings")

	require.NoError(t, seedStaleFriction(t.Context(), fx.db, id))
	processed, err := fx.engine.BackfillFriction(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, processed)
	afterBackfill, err := fx.db.SessionFrictionFindings(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, first, afterBackfill, "backfill reproduces findings")
	s, err := fx.db.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, firstSess.FrictionHash, s.FrictionHash)

	processed, err = fx.engine.BackfillFriction(t.Context())
	require.NoError(t, err)
	assert.Zero(t, processed, "nothing stale: the tick is a no-op")
	state, err := fx.db.FrictionBackfillState(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "completed", state)
}

func TestBackfillFrictionWithSignalRecomputationDisabled(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name          string
		cfg           EngineConfig
		wantProcessed int
		wantRules     string
	}{
		{"usage-only startup", EngineConfig{ArchiveContent: config.ArchiveContentUsage, FrictionEnabled: true}, 1, friction.RulesVersion},
		{"signal recomputation disabled", EngineConfig{DisableSignalRecomputation: true, FrictionEnabled: true}, 0, "older-rules"},
		{"friction disabled", EngineConfig{}, 0, "older-rules"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			store := openTestDB(t)
			const id = "archived-session"
			require.NoError(t, store.UpsertSession(t.Context(), db.Session{
				ID: id, Agent: "codex", Project: "project-a", Machine: "local",
			}))
			// Model an upgraded archive: quality signals are current, but the
			// friction snapshot still needs settlement before the next mirror push.
			require.NoError(t, store.UpdateSessionSignals(t.Context(), id, db.SessionSignalUpdate{
				QualitySignals: db.QualitySignals{Version: db.CurrentQualitySignalVersion},
				Friction:       &db.SessionFrictionUpdate{RulesVersion: "older-rules"},
			}))
			engine := NewEngine(t.Context(), store, tt.cfg)
			t.Cleanup(engine.Close)
			loads := store.MessagesLoadCount()

			processed, err := engine.BackfillFriction(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tt.wantProcessed, processed)
			stored, err := store.GetSessionFull(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.Equal(t, tt.wantRules, stored.FrictionRulesVersion)
			assert.Empty(t, frictionKinds(t, store, id))
			assert.Equal(t, loads, store.MessagesLoadCount(), "neither path reads transcript history")

			processed, err = engine.BackfillFriction(t.Context())
			require.NoError(t, err)
			assert.Zero(t, processed, "settled or disabled rows are not revisited")
		})
	}
}

func TestBackfillFrictionDuringResync(t *testing.T) {
	t.Parallel()
	fx := newFrictionFixture(t)
	t.Cleanup(fx.engine.Close)
	path := writeFrictionClaudeSession(t, fx.claudeDir, "friction-concurrent-resync")
	require.Equal(t, 1, fx.engine.SyncAll(t.Context(), nil).Synced)
	id := fx.sessionIDFor(t, path)
	require.NoError(t, seedStaleFriction(t.Context(), fx.db, id))

	// Exercise both stale-session and completed backfill passes while real
	// rebuilds replace the engine's database handle and close its connections.
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		var firstErr error
		for {
			select {
			case <-stop:
				done <- firstErr
				return
			default:
			}
			if _, err := fx.engine.BackfillFriction(t.Context()); err != nil && firstErr == nil {
				firstErr = err
			}
			runtime.Gosched()
		}
	}()
	for range 3 {
		assert.False(t, fx.engine.ResyncAll(t.Context(), nil).Aborted)
	}
	close(stop)
	require.NoError(t, <-done)
	_, err := fx.engine.BackfillFriction(t.Context())
	require.NoError(t, err)

	assert.Equal(t, []string{
		"correction:correction.coding", "workaround:workaround",
	}, frictionKinds(t, fx.db, id))
	stale, err := fx.db.CountStaleFrictionSessions(t.Context())
	require.NoError(t, err)
	assert.Zero(t, stale)
}

func TestBackfillFrictionSkipsDetectorFailureWithoutBlockingOthers(t *testing.T) {
	t.Parallel()
	fx := newFrictionFixture(t)
	bad := writeFrictionClaudeSession(t, fx.claudeDir, "friction-backfill-bad")
	good := writeFrictionClaudeSession(t, fx.claudeDir, "friction-backfill-good")
	require.Equal(t, 2, fx.engine.SyncAll(t.Context(), nil).Synced)
	badID, goodID := fx.sessionIDFor(t, bad), fx.sessionIDFor(t, good)
	require.NoError(t, seedStaleFriction(t.Context(), fx.db, badID, goodID))
	fx.engine.frictionReviewHook = func(in friction.SessionInput) []friction.Signal {
		if in.SubjectID == badID {
			panic("detector bug")
		}
		return friction.Review(in)
	}

	processed, err := fx.engine.BackfillFriction(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, processed, "both sessions settle in one tick")
	session, err := fx.db.GetSessionFull(t.Context(), badID)
	require.NoError(t, err)
	assert.Equal(t, friction.SkippedRulesVersion, session.FrictionRulesVersion,
		"a deterministic detector failure must not be retried every tick")
	assert.NotEmpty(t, frictionKinds(t, fx.db, goodID))
	state, err := fx.db.FrictionBackfillState(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "completed", state)
}

func TestFrictionRecomputeSkipsOversizedHistory(t *testing.T) {
	t.Parallel()
	fx := newFrictionFixture(t)
	const id = "large-friction"
	require.NoError(t, fx.db.UpsertSession(t.Context(), db.Session{ID: id, Agent: "codex", Project: "test", Machine: "local"}))
	require.NoError(t, fx.db.ReplaceSessionMessages(t.Context(), id, []db.Message{{SessionID: id, Role: "assistant", Content: strings.Repeat("x", 4<<20+1)}}))
	loads := fx.db.MessagesLoadCount()
	_, err := fx.engine.recomputeFrictionFromDatabase(t.Context(), fx.db, id)
	require.NoError(t, err)
	session, err := fx.db.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, friction.SkippedRulesVersion, session.FrictionRulesVersion,
		"oversized history is marked skipped so backfill stops revisiting it")
	assert.Zero(t, session.FrictionCount)
	assert.Equal(t, loads, fx.db.MessagesLoadCount(), "bounded recompute must not load all history")
}

func TestFrictionBackfillDrainsPagesInOneTick(t *testing.T) {
	t.Parallel()
	fx := newFrictionFixture(t)
	for i := range 25 {
		require.NoError(t, fx.db.UpsertSession(t.Context(), db.Session{ID: fmt.Sprintf("bounded-%02d", i), Agent: "codex", Project: "test", Machine: "local"}))
	}
	processed, err := fx.engine.BackfillFriction(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 25, processed)
	stale, err := fx.db.StaleFrictionSessions(t.Context(), 100)
	require.NoError(t, err)
	assert.Empty(t, stale)
}

// Seed the old detector version through the same signal write transaction as sync.
func seedStaleFriction(ctx context.Context, store *db.DB, ids ...string) error {
	for _, id := range ids {
		if err := store.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{RulesVersion: "older-rules"}}); err != nil {
			return err
		}
	}
	return nil
}

func TestDrainStaleFrictionLockedInsidePushWork(t *testing.T) {
	t.Parallel()
	fx := newFrictionFixture(t)
	for i := range 25 {
		require.NoError(t, fx.db.UpsertSession(t.Context(), db.Session{ID: fmt.Sprintf("push-%02d", i), Agent: "codex", Project: "test", Machine: "local"}))
	}
	_, err := fx.engine.SyncThenRun(t.Context(), false, nil, func(bool) error {
		require.NoError(t, fx.engine.DrainStaleFrictionLocked(t.Context()))
		stale, err := fx.db.CountStaleFrictionSessions(t.Context())
		require.NoError(t, err)
		assert.Zero(t, stale, "push work must see every session current")
		return nil
	})
	require.NoError(t, err)
}

func TestFrictionRepairEvidence(t *testing.T) {
	fx := newFrictionFixture(t)
	const input = `{"command":"build"}`
	terminal := db.ToolResultEvent{Source: "tool_result"}
	for _, tc := range []struct {
		name, agent, args, summary string
		event                      *db.ToolResultEvent
		linked                     bool
	}{
		{"silent result", "claude", input, "", &terminal, true},
		{"known cloud arguments", "codex-cloud", input, "ok", &db.ToolResultEvent{Source: "tool_result", Content: "ok"}, true},
		{"terminal status without source", "opencode", input, "", &db.ToolResultEvent{Status: "completed"}, true},
		{"known copilot zero args", "copilot", "{}", "", &db.ToolResultEvent{Source: "tool_execution", Status: "completed"}, true},
		{"known zero args", "claude", "{}", "", &terminal, true},
		{"ambiguous crush inputs", "crush", "{}", "ok", &terminal, false},
		{"output without arguments", "codex-cloud", "{}", "ok", &terminal, false},
		{"damaged input", "crush", "{", "ok", &terminal, false},
		{"no event", "claude", input, "stale summary", nil, false},
		{"child completed", "codex", input, "", &db.ToolResultEvent{Source: "wait_output", Status: "completed"}, false},
		{"child notification", "codex", input, "", &db.ToolResultEvent{Source: "subagent_notification", Status: "completed"}, false},
		{"only progress", "claude", input, "partial", &db.ToolResultEvent{Source: "progress", Content: "partial"}, false},
		{"pending", "claude", input, "", &db.ToolResultEvent{Source: "tool_execution", Status: "pending"}, false},
		{"running", "claude", input, "partial", &db.ToolResultEvent{Source: "tool_execution", Status: "running"}, false},
		{"cancelled", "claude", input, "", &db.ToolResultEvent{Source: "tool_execution", Status: "cancelled"}, false},
		{"suppressed result", "claude", input, "", &db.ToolResultEvent{Source: "tool_result", ContentLength: 19, Status: "completed"}, false},
		{"nonzero exit", "codex", input, "exit status 1", &db.ToolResultEvent{Source: "function_call_output", Content: "exit status 1"}, false},
		{"failed summary", "claude", input, "FAIL example/build", &db.ToolResultEvent{Source: "tool_result", Content: "FAIL example/build"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failure := db.ToolCall{ToolName: "Bash", Category: "Bash", InputJSON: tc.args, ResultEvents: []db.ToolResultEvent{{Source: "tool_result", Status: "errored", Content: "build failed"}}}
			retry := db.ToolCall{ToolName: "Bash", Category: "Bash", InputJSON: tc.args, ResultContent: tc.summary}
			if tc.event != nil {
				retry.ResultEvents = []db.ToolResultEvent{*tc.event}
			}
			id := tc.name
			msgs := []db.Message{{SessionID: id, Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{failure}}, {SessionID: id, Ordinal: 2, Role: "assistant", ToolCalls: []db.ToolCall{retry}}}
			require.NoError(t, fx.db.UpsertSession(t.Context(), db.Session{ID: id, Agent: tc.agent, Machine: "local", Project: "p"}))
			require.NoError(t, fx.db.ReplaceSessionMessages(t.Context(), id, msgs))
			// These events model the current parser, including explicit silent results.
			require.NoError(t, fx.db.SetSessionDataVersion(t.Context(), id, db.CurrentDataVersion()))
			_, err := fx.engine.BackfillFriction(t.Context())
			require.NoError(t, err)
			findings, err := fx.db.SessionFrictionFindings(t.Context(), id)
			require.NoError(t, err)
			require.NotEmpty(t, findings)
			assert.Equal(t, new(1), findings[0].MessageOrdinal)
			if tc.linked {
				assert.Equal(t, new(2), findings[0].RepairOrdinal)
			} else {
				assert.Nil(t, findings[0].RepairOrdinal)
			}
		})
	}
}
