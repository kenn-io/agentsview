package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/testjsonl"
)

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

func frictionKinds(t *testing.T, d *archivedb.DB, id string) []string {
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
			"input": map[string]string{"command": "go test ./..."},
		}}, "2026-09-16T01:00:04Z"),
		testjsonl.ClaudeToolResultUserJSON("toolu_1",
			"bash: go: command not found", "2026-09-16T01:00:05Z"),
	)
	stats := fx.engine.SyncAll(t.Context(), nil)
	require.NotZero(t, stats.Synced)
	id := fx.sessionIDFor(t, path)
	synced, err := fx.db.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	assert.Empty(t, synced.FrictionRulesVersion, "sync leaves review to the background pass")
	assert.Empty(t, frictionKinds(t, fx.db, id))

	_, err = fx.engine.BackfillFriction(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{
		"correction:correction.coding",
		"error:error",
		"workaround:workaround",
	}, frictionKinds(t, fx.db, id))
	s, err := fx.db.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, 3, s.FrictionCount)
	assert.Equal(t, friction.RulesVersion, s.FrictionRulesVersion)
	assert.NotEmpty(t, s.FrictionHash)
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
				linked, err := fx.engine.writer.LinkSubagentSessions(ctx)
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
		{"signal recomputation disabled", EngineConfig{DisableSignalRecomputation: true, FrictionEnabled: true}, 0, "friction-v1"},
		{"friction disabled", EngineConfig{}, 0, "friction-v1"},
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
				Friction:       &db.SessionFrictionUpdate{RulesVersion: "friction-v1"},
			}))
			engine := NewEngine(t.Context(), store, tt.cfg)
			t.Cleanup(engine.Close)
			loads := store.MessagesLoads.Load()

			processed, err := engine.BackfillFriction(t.Context())
			require.NoError(t, err)
			assert.Equal(t, tt.wantProcessed, processed)
			stored, err := store.GetSessionFull(t.Context(), id)
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.Equal(t, tt.wantRules, stored.FrictionRulesVersion)
			assert.Empty(t, frictionKinds(t, store, id))
			assert.Equal(t, loads, store.MessagesLoads.Load(), "neither path reads transcript history")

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
	loads := fx.db.MessagesLoads.Load()
	_, err := fx.engine.recomputeFrictionFromDatabase(t.Context(), fx.db, id)
	require.NoError(t, err)
	session, err := fx.db.GetSessionFull(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, friction.SkippedRulesVersion, session.FrictionRulesVersion,
		"oversized history is marked skipped so backfill stops revisiting it")
	assert.Zero(t, session.FrictionCount)
	assert.Equal(t, loads, fx.db.MessagesLoads.Load(), "bounded recompute must not load all history")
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
func seedStaleFriction(ctx context.Context, store *archivedb.DB, ids ...string) error {
	for _, id := range ids {
		if err := store.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{RulesVersion: "friction-v1"}}); err != nil {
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

func TestResyncAllScrubsExcludedSessionFromFrictionDigestsAndPatterns(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fx := newFrictionFixture(t)
	path := writeFrictionClaudeSession(t, fx.claudeDir, "friction-replaced-by-usage")
	require.Equal(t, 1, syncAndReview(t, fx).Synced)
	id := fx.sessionIDFor(t, path)

	findings, err := fx.db.SessionFrictionFindings(ctx, id)
	require.NoError(t, err)
	require.NotEmpty(t, findings)

	sig := friction.Signal{
		Kind:        friction.Kind(findings[0].Kind),
		SubjectID:   id,
		SubjectKind: friction.SubjectSession,
		Detector:    findings[0].Detector,
		ToolName:    findings[0].ToolName,
		Text:        findings[0].Text,
		Ordinal:     findings[0].MessageOrdinal,
		OccurredAt:  time.Date(2026, 9, 16, 1, 0, 2, 0, time.UTC),
	}
	snap := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Date: "2026-09-16", SessionsScanned: 1, Signals: []friction.Signal{sig},
		Counted: []friction.PatternSubject{{Fingerprint: sig.Fingerprint(), SubjectID: id}},
	}
	snapJSON, err := friction.EncodeStoredSnapshot(snap)
	require.NoError(t, err)
	md := friction.RenderMarkdown(snap.DigestSnapshot)
	sum := sha256.Sum256(md)
	require.NoError(t, fx.db.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-16", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown: md, MarkdownSHA256: hex.EncodeToString(sum[:]), RunID: "run-resync",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: id, Date: "2026-09-16", SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{{
		Fingerprint: sig.Fingerprint(), Kind: string(sig.Kind), Title: sig.Title(),
		Date: "2026-09-16", Occurrences: 1, SubjectID: id, Ordinal: sig.Ordinal,
	}}))

	// Replace the Claude transcript with an excluded /usage probe before full resync.
	usageProbe := testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-09-16T02:00:00Z", "<command-name>/usage</command-name>").
		AddClaudeAssistant("2026-09-16T02:00:01Z", "usage summary")
	require.NoError(t, os.WriteFile(path, []byte(usageProbe.String()), 0o644))

	stats := fx.engine.ResyncAll(ctx, nil)
	require.False(t, stats.Aborted, "warnings: %v", stats.Warnings)
	require.True(t, stats.ArchiveRebuilt)

	sess, err := fx.db.GetSessionFull(ctx, id)
	require.NoError(t, err)
	assert.Nil(t, sess, "excluded /usage probe session must not survive full resync")

	digest, err := fx.db.GetFrictionDigest(ctx, "2026-09-16")
	require.NoError(t, err)
	require.NotNil(t, digest)
	assert.Zero(t, digest.SessionsScanned)
	assert.NotContains(t, string(digest.SnapshotJSON), id)

	patterns, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{})
	require.NoError(t, err)
	assert.Empty(t, patterns, "excluded session's findings must be scrubbed from friction_patterns on full resync")
}
