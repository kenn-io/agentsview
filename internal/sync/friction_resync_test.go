package sync

import (
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/db/rebuilddb"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/friction/filing"
	"go.kenn.io/agentsview/internal/friction/review"
	"go.kenn.io/agentsview/internal/kata"
	"go.kenn.io/agentsview/internal/kata/katatest"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func writeTimedFrictionClaudeSession(t *testing.T, dir, name, tsPrefix, errMsg string) string {
	t.Helper()
	b := testjsonl.NewSessionBuilder().
		AddClaudeUser(tsPrefix+"00Z", "run tests").
		AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{{
			"type": "tool_use", "id": "toolu_1", "name": "Bash",
			"input": map[string]string{"command": "go test ./..."},
		}}, tsPrefix+"01Z")).
		AddRaw(testjsonl.ClaudeToolResultUserJSON("toolu_1", errMsg, tsPrefix+"02Z")).
		AddClaudeAssistant(tsPrefix+"03Z", "Done.")
	path := filepath.Join(dir, "proj", name+".jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(b.String()), 0o644))
	return path
}

func writeCleanClaudeSession(t *testing.T, path, tsPrefix string) {
	t.Helper()
	b := testjsonl.NewSessionBuilder().
		AddClaudeUser(tsPrefix+"00Z", "hello").
		AddClaudeAssistant(tsPrefix+"01Z", "all clear")
	require.NoError(t, os.WriteFile(path, []byte(b.String()), 0o644))
}

func TestResyncRewrittenTranscriptScrubsDeletedTextFromDigestsAndKata(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fx := newFrictionFixture(t)

	const marker = "bash: RESYNC-DELETED-MARKER: command not found"
	_ = writeTimedFrictionClaudeSession(t, fx.claudeDir, "s-old", "2026-09-14T10:00:", marker)
	newerPath := writeTimedFrictionClaudeSession(t, fx.claudeDir, "s-new", "2026-09-15T10:00:", marker)

	syncAndReview(t, fx)
	runner := &review.Runner{
		Store: fx.db, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}
	_, err := runner.CatchUp(ctx)
	require.NoError(t, err)

	patterns, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	require.Len(t, patterns, 1)
	require.Equal(t, 2, patterns[0].SessionCount)
	fp := patterns[0].Fingerprint

	// Rewrite the newer transcript under its existing ID with clean content.
	writeCleanClaudeSession(t, newerPath, "2026-09-15T10:00:")

	// Full resync + backfill + catch-up must scrub the rewritten session so
	// deleted text never reaches Kata at MinSessions=2.
	stats := fx.engine.ResyncAll(ctx, nil)
	require.False(t, stats.Aborted)
	_, err = fx.engine.BackfillFriction(ctx)
	require.NoError(t, err)
	_, err = runner.CatchUp(ctx)
	require.NoError(t, err)

	d2, err := fx.db.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, d2)
	assert.NotContains(t, string(d2.SnapshotJSON), "RESYNC-DELETED-MARKER")
	assert.NotContains(t, string(d2.Markdown), "RESYNC-DELETED-MARKER")

	after, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{fp}})
	require.NoError(t, err)
	require.Len(t, after, 1)
	assert.Equal(t, 1, after[0].SessionCount)

	ks := katatest.New(t)
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: ks.Endpoint(), Project: katatest.DefaultProjectName})
	filer := &filing.Filer{
		Kata: conn, Store: fx.db, PublicURL: "https://av.example.test/base",
		Now: func() time.Time { return time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC) },
	}
	rep, err := filer.Reconcile(ctx, filing.Policy{
		Kinds: friction.FileableKinds, Since: "2026-09-14", MinSessions: 2,
	})
	require.NoError(t, err)
	assert.Zero(t, rep)
	assert.Empty(t, ks.RequestsMatching(http.MethodPost, "/issues"))
}

func TestResyncUnchangedPreservesHistoricalPatternsAcrossReopenBeforeBackfill(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fx := newFrictionFixture(t)

	_ = writeTimedFrictionClaudeSession(t, fx.claudeDir, "hist-1", "2026-08-01T10:00:", "bash: hist_tool_alpha: command not found")
	_ = writeTimedFrictionClaudeSession(t, fx.claudeDir, "hist-2", "2026-08-02T10:00:", "bash: hist_tool_beta: command not found")

	syncAndReview(t, fx)
	histRunner := &review.Runner{
		Store: fx.db, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 8, 5, 9, 0, 0, 0, time.UTC) },
	}
	_, err := histRunner.CatchUp(ctx)
	require.NoError(t, err)

	before, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	require.Len(t, before, 2)

	// Full resync of unchanged transcripts, then close and reopen BEFORE
	// running BackfillFriction. Both historical patterns (>7 days outside the
	// later catch-up window) must survive reopen, backfill, and catch-up.
	dbPath := fx.db.Path()
	stats := fx.engine.ResyncAll(ctx, nil)
	require.False(t, stats.Aborted)
	require.NoError(t, fx.db.Close())

	reopened, err := archivedb.Wrap(db.Open(ctx, dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { _ = reopened.Close() })

	afterReopen, _, err := reopened.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	require.Len(t, afterReopen, 2, "reopening after unchanged resync before backfill must preserve historical patterns")

	laterRunner := &review.Runner{
		Store: reopened, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}
	_, err = laterRunner.CatchUp(ctx)
	require.NoError(t, err)

	afterCatchUp, _, err := reopened.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	assert.Len(t, afterCatchUp, 2, "historical patterns outside 7-day catch-up window must remain present")
}

func TestIncrementalSyncRewrittenTranscriptScrubsDeletedTextBeforeBackfill(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fx := newFrictionFixture(t)

	const sharedMarker = "bash: INCSYNC-SHARED-MARKER: command not found"
	const soleMarker = "bash: INCSYNC-SOLE-MARKER: command not found"
	_ = writeTimedFrictionClaudeSession(t, fx.claudeDir, "inc-old", "2026-09-14T10:00:", sharedMarker)
	newerPath := writeTimedFrictionClaudeSession(t, fx.claudeDir, "inc-new", "2026-09-15T10:00:", sharedMarker)
	solePath := writeTimedFrictionClaudeSession(t, fx.claudeDir, "inc-sole", "2026-09-13T10:00:", soleMarker)

	syncAndReview(t, fx)
	runner := &review.Runner{
		Store: fx.db, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}
	_, err := runner.CatchUp(ctx)
	require.NoError(t, err)

	patterns, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	require.Len(t, patterns, 2)
	var sharedFP, soleFP string
	for _, p := range patterns {
		if p.SessionCount == 2 {
			sharedFP = p.Fingerprint
		} else {
			soleFP = p.Fingerprint
		}
	}
	require.NotEmpty(t, sharedFP)
	require.NotEmpty(t, soleFP)

	// Rewrite both transcripts on disk and bump mtime so ordinary SyncAll
	// re-ingests them, WITHOUT running BackfillFriction afterward.
	writeCleanClaudeSession(t, newerPath, "2026-09-15T10:00:")
	writeCleanClaudeSession(t, solePath, "2026-09-13T10:00:")
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(newerPath, future, future))
	require.NoError(t, os.Chtimes(solePath, future, future))

	fx.engine.SyncAll(ctx, nil)

	// Even before BackfillFriction runs, the removed markers must be gone from
	// findings, digests, patterns, scheduled auto-filing, and manual filing.
	d2, err := fx.db.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, d2)
	assert.NotContains(t, string(d2.SnapshotJSON), "INCSYNC-SHARED-MARKER")
	assert.NotContains(t, string(d2.Markdown), "INCSYNC-SHARED-MARKER")

	dSole, err := fx.db.GetFrictionDigest(ctx, "2026-09-13")
	require.NoError(t, err)
	require.NotNil(t, dSole)
	assert.NotContains(t, string(dSole.SnapshotJSON), "INCSYNC-SOLE-MARKER")
	assert.NotContains(t, string(dSole.Markdown), "INCSYNC-SOLE-MARKER")

	afterShared, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{sharedFP}})
	require.NoError(t, err)
	require.Len(t, afterShared, 1)
	assert.Equal(t, 1, afterShared[0].SessionCount)

	afterSole, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{soleFP}})
	require.NoError(t, err)
	assert.Empty(t, afterSole)

	ks := katatest.New(t)
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: ks.Endpoint(), Project: katatest.DefaultProjectName})
	filer := &filing.Filer{
		Kata: conn, Store: fx.db, PublicURL: "https://av.example.test/base",
		Now: func() time.Time { return time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC) },
	}
	rep, err := filer.Reconcile(ctx, filing.Policy{
		Kinds: friction.FileableKinds, Since: "2026-09-13", MinSessions: 2,
	})
	require.NoError(t, err)
	assert.Zero(t, rep)
	_, err = filer.File(ctx, soleFP)
	require.ErrorIs(t, err, filing.ErrPatternNotFound)
	assert.Empty(t, ks.RequestsMatching(http.MethodPost, "/issues"))
}

func TestTrashRestoreMaskedFindingPreservesPausedFingerprint(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fx := newFrictionFixture(t)

	// Synthetic AWS access key (non-placeholder) triggers secret masking on
	// digest build while preserving the original unmasked fingerprint.
	const fakeKey = "AKIA9X8W7V6U5T4S3R2Q"
	const errMsg = "bash: " + fakeKey + ": command not found"
	_ = writeTimedFrictionClaudeSession(t, fx.claudeDir, "mask-1", "2026-09-14T10:00:", errMsg)
	_ = writeTimedFrictionClaudeSession(t, fx.claudeDir, "mask-2", "2026-09-15T10:00:", errMsg)

	syncAndReview(t, fx)
	runner := &review.Runner{
		Store: fx.db, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}
	_, err := runner.CatchUp(ctx)
	require.NoError(t, err)

	dBefore, err := fx.db.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, dBefore)
	require.NotContains(t, string(dBefore.SnapshotJSON), fakeKey, "digest must mask secret text")
	require.Contains(t, string(dBefore.SnapshotJSON), "AKIA…3R2Q", "digest must contain masked secret form")

	patterns, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	require.Len(t, patterns, 1)
	require.Equal(t, 2, patterns[0].SessionCount)
	origFP := patterns[0].Fingerprint

	// Pause automatic filing on the original fingerprint.
	require.NoError(t, fx.db.SaveFrictionFilingState(ctx, frictiondb.FrictionFilingState{
		Fingerprint: origFP,
		State:       frictiondb.FrictionFilingPaused,
		UpdatedAt:   time.Date(2026, 9, 16, 9, 5, 0, 0, time.UTC),
	}))

	// Trash and then restore mask-2.
	require.NoError(t, fx.db.SoftDeleteSession(ctx, "mask-2"))
	restored, err := fx.db.RestoreSession(ctx, "mask-2")
	require.NoError(t, err)
	require.Equal(t, int64(1), restored)

	after, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	require.Len(t, after, 1, "restoring a masked finding must keep its original fingerprint")
	assert.Equal(t, origFP, after[0].Fingerprint)
	assert.Equal(t, 2, after[0].SessionCount)
	require.NotNil(t, after[0].Filing)
	assert.Equal(t, frictiondb.FrictionFilingPaused, after[0].Filing.State)

	ks := katatest.New(t)
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: ks.Endpoint(), Project: katatest.DefaultProjectName})
	filer := &filing.Filer{
		Kata: conn, Store: fx.db, PublicURL: "https://av.example.test/base",
		Now: func() time.Time { return time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC) },
	}
	rep, err := filer.Reconcile(ctx, filing.Policy{
		Kinds: friction.FileableKinds, Since: "2026-09-14", MinSessions: 2,
	})
	require.NoError(t, err)
	assert.Zero(t, rep)
	assert.Empty(t, ks.RequestsMatching(http.MethodPost, "/issues"))
}

func TestReadOnlySQLiteHidesPreUpgradeReplacedTranscript(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fx := newFrictionFixture(t)

	const marker = "bash: RO-REPLACED-MARKER: command not found"
	_ = writeTimedFrictionClaudeSession(t, fx.claudeDir, "ro-1", "2026-09-14T10:00:", marker)
	_ = writeTimedFrictionClaudeSession(t, fx.claudeDir, "ro-2", "2026-09-15T10:00:", marker)

	syncAndReview(t, fx)
	runner := &review.Runner{
		Store: fx.db, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}
	_, err := runner.CatchUp(ctx)
	require.NoError(t, err)

	insightID, err := fx.db.InsertInsight(ctx, annotationdb.Insight{
		Type: "llm_canned", DateFrom: "2026-09-15", DateTo: "2026-09-15",
		Agent: "claude", Model: new("m"), Content: "summary containing " + marker,
		Kind: "friction_review", SchemaVersion: "1", TemplateID: "tpl", TemplateVersion: "1",
		AggregateHash: "h", CacheKey: "ro-cache-d2", CacheStatus: "hit",
		ProvenanceJSON: `{"source_versions":{"friction_digest_revision":"1"}}`,
		StructuredJSON: `{}`,
	})
	require.NoError(t, err)

	// Simulate pre-upgrade DB where ro-2's transcript was replaced with clean
	// messages and its findings were cleared without reconciling its
	// already-saved digest or cached review insight.
	require.NoError(t, fx.db.Update(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`DELETE FROM tool_result_events WHERE session_id = 'ro-2'`,
			`DELETE FROM tool_calls WHERE session_id = 'ro-2'`,
			`DELETE FROM messages WHERE session_id = 'ro-2'`,
			`DELETE FROM friction_findings WHERE session_id = 'ro-2'`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO messages (session_id, ordinal, role, content, timestamp, content_length)
			VALUES ('ro-2', 0, 'user', 'hello', '2026-09-15T10:00:00Z', 5),
			       ('ro-2', 1, 'assistant', 'clean replacement', '2026-09-15T10:00:01Z', 17)`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET message_count = 2, friction_count = 0, friction_rules_version = '', friction_hash = '' WHERE id = 'ro-2'`)
		return err
	}))

	dbPath := fx.db.Path()
	require.NoError(t, fx.db.Close())

	roDB, err := archivedb.Wrap(db.OpenReadOnly(ctx, dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { _ = roDB.Close() })

	d2, err := roDB.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, d2)
	assert.Zero(t, d2.SessionsScanned)
	assert.NotContains(t, string(d2.SnapshotJSON), "RO-REPLACED-MARKER")
	assert.NotContains(t, string(d2.Markdown), "RO-REPLACED-MARKER")

	roDigests, err := roDB.ListFrictionDigests(ctx, "2026-09-14", "2026-09-15")
	require.NoError(t, err)
	require.Len(t, roDigests, 2)
	assert.Equal(t, 0, roDigests[0].SessionsScanned, "read-only ListFrictionDigests must match GetFrictionDigest for stale 2026-09-15")
	assert.Equal(t, 1, roDigests[1].SessionsScanned)

	patterns, _, err := roDB.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	require.Len(t, patterns, 1)
	assert.Equal(t, 1, patterns[0].SessionCount)

	gotIns, err := roDB.GetInsight(ctx, insightID)
	require.NoError(t, err)
	assert.Nil(t, gotIns)
	cachedIns, err := roDB.GetCachedInsight(ctx, "ro-cache-d2")
	require.NoError(t, err)
	assert.Nil(t, cachedIns)
	listedIns, err := roDB.ListInsights(ctx, annotationdb.InsightFilter{Type: "llm_canned"})
	require.NoError(t, err)
	assert.Empty(t, listedIns)
}

func TestPreUpgradeUnbackfilledRewriteScrubbedOnOpenAndReadOnly(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fx := newFrictionFixture(t)

	const marker = "bash: PREUPG-UNBACKFILLED-MARKER: command not found"
	_ = writeTimedFrictionClaudeSession(t, fx.claudeDir, "upg-1", "2026-09-14T10:00:", marker)
	_ = writeTimedFrictionClaudeSession(t, fx.claudeDir, "upg-2", "2026-09-15T10:00:", marker)

	syncAndReview(t, fx)
	runner := &review.Runner{
		Store: fx.db, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}
	_, err := runner.CatchUp(ctx)
	require.NoError(t, err)

	origPatterns, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	require.Len(t, origPatterns, 1)
	require.Equal(t, 2, origPatterns[0].SessionCount)
	fp := origPatterns[0].Fingerprint

	insightID, err := fx.db.InsertInsight(ctx, annotationdb.Insight{
		Type: "llm_canned", DateFrom: "2026-09-15", DateTo: "2026-09-15",
		Agent: "claude", Model: new("m"), Content: "cached review quoting " + marker,
		Kind: "friction_review", SchemaVersion: "1", TemplateID: "tpl", TemplateVersion: "1",
		AggregateHash: "h", CacheKey: "preupg-cache-d2", CacheStatus: "hit",
		ProvenanceJSON: `{"source_versions":{"friction_digest_revision":"1"}}`,
		StructuredJSON: `{}`,
	})
	require.NoError(t, err)

	// Simulate an archive upgraded from pre-PR SyncAll (without backfill):
	// both sessions now store clean messages and empty friction_rules_version,
	// while stale friction_findings, digests, patterns, and insights remain.
	require.NoError(t, fx.db.Update(ctx, func(tx *sql.Tx) error {
		for _, sid := range []string{"upg-1", "upg-2"} {
			for _, q := range []string{
				`DELETE FROM tool_result_events WHERE session_id = ?`,
				`DELETE FROM tool_calls WHERE session_id = ?`,
				`DELETE FROM messages WHERE session_id = ?`,
			} {
				if _, err := tx.ExecContext(ctx, q, sid); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO messages (session_id, ordinal, role, content, timestamp, content_length)
				VALUES (?, 0, 'user', 'hello', '2026-09-15T10:00:00Z', 5),
				       (?, 1, 'assistant', 'all clear', '2026-09-15T10:00:01Z', 9)`,
				sid, sid); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions
				SET message_count = 2, friction_rules_version = ''
				WHERE id = ?`, sid); err != nil {
				return err
			}
		}
		return nil
	}))

	dbPath := fx.db.Path()
	require.NoError(t, fx.db.Close())

	// Read-only open must hide stale findings, digests, digest list counts,
	// patterns, and cached review summaries even when friction_findings rows
	// were never cleared before upgrade.
	roDB, err := archivedb.Wrap(db.OpenReadOnly(ctx, dbPath))
	require.NoError(t, err)
	roD2, err := roDB.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, roD2)
	assert.Zero(t, roD2.SessionsScanned)
	assert.NotContains(t, string(roD2.SnapshotJSON), "PREUPG-UNBACKFILLED-MARKER")
	assert.NotContains(t, string(roD2.Markdown), "PREUPG-UNBACKFILLED-MARKER")

	roList, err := roDB.ListFrictionDigests(ctx, "2026-09-14", "2026-09-15")
	require.NoError(t, err)
	require.Len(t, roList, 2)
	assert.Zero(t, roList[0].SessionsScanned)
	assert.Zero(t, roList[1].SessionsScanned)

	roFindings, _, err := roDB.ListFrictionFindings(ctx, frictiondb.FrictionFindingFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	assert.Empty(t, roFindings, "read-only ListFrictionFindings must hide stale unverified findings")
	roSessFindings, err := roDB.SessionFrictionFindings(ctx, "upg-2")
	require.NoError(t, err)
	assert.Empty(t, roSessFindings, "read-only SessionFrictionFindings must hide stale unverified findings")

	roPats, _, err := roDB.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	assert.Empty(t, roPats)

	roIns, err := roDB.GetInsight(ctx, insightID)
	require.NoError(t, err)
	assert.Nil(t, roIns)
	require.NoError(t, roDB.Close())

	// Reopening writable runs startup reconciliation and must scrub old
	// findings, digests, patterns, and cached insights without needing
	// BackfillFriction first so neither CatchUp nor filing leaks removed text.
	rwDB, err := archivedb.Wrap(db.Open(ctx, dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rwDB.Close() })

	for _, sid := range []string{"upg-1", "upg-2"} {
		findings, err := rwDB.SessionFrictionFindings(ctx, sid)
		require.NoError(t, err)
		assert.Empty(t, findings, "startup reconciliation must remove stale findings for %s", sid)
	}
	rwD2, err := rwDB.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, rwD2)
	assert.Zero(t, rwD2.SessionsScanned)
	assert.NotContains(t, string(rwD2.SnapshotJSON), "PREUPG-UNBACKFILLED-MARKER")
	assert.NotContains(t, string(rwD2.Markdown), "PREUPG-UNBACKFILLED-MARKER")

	rwPats, _, err := rwDB.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	assert.Empty(t, rwPats)

	rwIns, err := rwDB.GetInsight(ctx, insightID)
	require.NoError(t, err)
	assert.Nil(t, rwIns)

	rwRunner := &review.Runner{
		Store: rwDB, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 30, 0, 0, time.UTC) },
	}
	_, err = rwRunner.CatchUp(ctx)
	require.NoError(t, err)

	ks := katatest.New(t)
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: ks.Endpoint(), Project: katatest.DefaultProjectName})
	filer := &filing.Filer{
		Kata: conn, Store: rwDB, PublicURL: "https://av.example.test/base",
		Now: func() time.Time { return time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC) },
	}
	rep, err := filer.Reconcile(ctx, filing.Policy{
		Kinds: friction.FileableKinds, Since: "2026-09-14", MinSessions: 2,
	})
	require.NoError(t, err)
	assert.Zero(t, rep)
	_, err = filer.File(ctx, fp)
	require.ErrorIs(t, err, filing.ErrPatternNotFound)
	assert.Empty(t, ks.RequestsMatching(http.MethodPost, "/issues"))
}

func TestStreamingClaudeAppendPreservesEarlierFrictionFindings(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fx := newFrictionFixture(t)

	const marker = "bash: STREAM-KEEP-ERR: command not found"
	b := testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-09-15T10:00:00Z", "run tests").
		AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{{
			"type": "tool_use", "id": "toolu_1", "name": "Bash",
			"input": map[string]string{"command": "go test ./..."},
		}}, "2026-09-15T10:00:01Z")).
		AddRaw(testjsonl.ClaudeToolResultUserJSON("toolu_1", marker, "2026-09-15T10:00:02Z")).
		AddRaw(`{"type":"assistant","timestamp":"2026-09-15T10:00:03Z","message":{"id":"msg_stream_1","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"Working..."}]}}`)
	path := filepath.Join(fx.claudeDir, "proj", "stream-1.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(b.String()), 0o644))

	syncAndReview(t, fx)
	runner := &review.Runner{
		Store: fx.db, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}
	_, err := runner.CatchUp(ctx)
	require.NoError(t, err)

	// Append the final streamed chunk of the same assistant message (msg_stream_1),
	// triggering incremental suffix replacement at the tail ordinal while keeping
	// the earlier Bash error untouched.
	b.AddRaw(`{"type":"assistant","timestamp":"2026-09-15T10:00:04Z","message":{"id":"msg_stream_1","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"Working... Done."}]}}`)
	require.NoError(t, os.WriteFile(path, []byte(b.String()), 0o644))
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(path, future, future))

	fx.engine.SyncAll(ctx, nil)

	findings, err := fx.db.SessionFrictionFindings(ctx, "stream-1")
	require.NoError(t, err)
	require.Len(t, findings, 1, "streaming tail chunk must not erase earlier Bash error finding")

	d, err := fx.db.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, d)
	assert.Equal(t, 1, d.SessionsScanned)
	assert.Contains(t, string(d.SnapshotJSON), "STREAM-KEEP-ERR")

	pats, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	require.Len(t, pats, 1)
	assert.Equal(t, 1, pats[0].SessionCount)
}

func TestPartialRewritePreservesSurvivingHistoryInDigestsPatternsAndReadOnly(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fx := newFrictionFixture(t)

	const keepMarker = "bash: PARTIAL-KEEP-ERR: command not found"
	const dropMarker = "bash: PARTIAL-DROP-ERR: command not found"
	b := testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-09-15T10:00:00Z", "run first").
		AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{{
			"type": "tool_use", "id": "toolu_keep", "name": "Bash",
			"input": map[string]string{"command": "keep-cmd"},
		}}, "2026-09-15T10:00:01Z")).
		AddRaw(testjsonl.ClaudeToolResultUserJSON("toolu_keep", keepMarker, "2026-09-15T10:00:02Z")).
		AddRaw(`{"type":"assistant","timestamp":"2026-09-15T10:00:03Z","message":{"id":"msg_tail_1","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"tool_use","id":"toolu_drop","name":"Bash","input":{"command":"drop-cmd"}}]}}`).
		AddRaw(testjsonl.ClaudeToolResultUserJSON("toolu_drop", dropMarker, "2026-09-15T10:00:04Z"))
	path := filepath.Join(fx.claudeDir, "proj", "partial-1.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(b.String()), 0o644))

	syncAndReview(t, fx)
	runner := &review.Runner{
		Store: fx.db, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}
	_, err := runner.CatchUp(ctx)
	require.NoError(t, err)

	// Snapshot pre-rewrite digest JSON to also verify read-only partial-rewrite
	// sanitization on a copy whose digest still holds both signals.
	origDigest, err := fx.db.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.Contains(t, string(origDigest.SnapshotJSON), "PARTIAL-KEEP-ERR")
	require.Contains(t, string(origDigest.SnapshotJSON), "PARTIAL-DROP-ERR")

	// Rewrite only the tail turn so toolu_drop disappears while toolu_keep
	// remains untouched.
	rewritten := testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-09-15T10:00:00Z", "run first").
		AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{{
			"type": "tool_use", "id": "toolu_keep", "name": "Bash",
			"input": map[string]string{"command": "keep-cmd"},
		}}, "2026-09-15T10:00:01Z")).
		AddRaw(testjsonl.ClaudeToolResultUserJSON("toolu_keep", keepMarker, "2026-09-15T10:00:02Z")).
		AddRaw(`{"type":"assistant","timestamp":"2026-09-15T10:00:05Z","message":{"id":"msg_tail_1","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"All done."}]}}`)
	require.NoError(t, os.WriteFile(path, []byte(rewritten.String()), 0o644))
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(path, future, future))

	fx.engine.SyncAll(ctx, nil)

	findings, err := fx.db.SessionFrictionFindings(ctx, "partial-1")
	require.NoError(t, err)
	require.Len(t, findings, 1)
	assert.Contains(t, findings[0].Text, "PARTIAL-KEEP-ERR")

	d, err := fx.db.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, d)
	assert.Equal(t, 1, d.SessionsScanned, "partial rewrite must keep session in saved digest")
	assert.Contains(t, string(d.SnapshotJSON), "PARTIAL-KEEP-ERR")
	assert.NotContains(t, string(d.SnapshotJSON), "PARTIAL-DROP-ERR")
	assert.NotContains(t, string(d.Markdown), "PARTIAL-DROP-ERR")

	listed, err := fx.db.ListFrictionDigests(ctx, "2026-09-15", "2026-09-15")
	require.NoError(t, err)
	require.Len(t, listed, 1)
	assert.Equal(t, 1, listed[0].SessionsScanned)

	pats, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	require.Len(t, pats, 1, "surviving error pattern must stay while pruned suffix pattern disappears")
	assert.Equal(t, 1, pats[0].SessionCount)
	assert.Contains(t, pats[0].Title, "PARTIAL-KEEP-ERR")

	// Also verify read-only sanitization when an un-reconciled digest holds
	// both signals while current messages/findings retain only the surviving one.
	require.NoError(t, fx.db.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE friction_digests
			SET snapshot_json = ?, summary_json = ?, markdown = ?, sessions_scanned = 1
			WHERE date = '2026-09-15'`,
			string(origDigest.SnapshotJSON), string(origDigest.SummaryJSON), string(origDigest.Markdown))
		return err
	}))
	dbPath := fx.db.Path()
	require.NoError(t, fx.db.Close())

	roDB, err := archivedb.Wrap(db.OpenReadOnly(ctx, dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { _ = roDB.Close() })

	roD, err := roDB.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, roD)
	assert.Equal(t, 1, roD.SessionsScanned)
	assert.Contains(t, string(roD.SnapshotJSON), "PARTIAL-KEEP-ERR")
	assert.NotContains(t, string(roD.SnapshotJSON), "PARTIAL-DROP-ERR")

	roList, err := roDB.ListFrictionDigests(ctx, "2026-09-15", "2026-09-15")
	require.NoError(t, err)
	require.Len(t, roList, 1)
	assert.Equal(t, 1, roList[0].SessionsScanned)

	roPats, _, err := roDB.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	require.Len(t, roPats, 1)
	assert.Equal(t, 1, roPats[0].SessionCount)
	assert.Contains(t, roPats[0].Title, "PARTIAL-KEEP-ERR")
}

func TestToolPayloadRetentionSweepReconcilesSavedDigestAndBlocksManualFiling(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fx := newFrictionFixture(t)

	const expiredMarker = "bash: SWEEP-EXPIRED-SECRET: command not found"
	const freshMarker = "bash: SWEEP-FRESH-KEEP: command not found"
	b := testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-09-15T08:00:00Z", "old command").
		AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{{
			"type": "tool_use", "id": "toolu_old", "name": "Bash",
			"input": map[string]string{"command": "old-cmd"},
		}}, "2026-09-15T08:00:01Z")).
		AddRaw(testjsonl.ClaudeToolResultUserJSON("toolu_old", expiredMarker, "2026-09-15T08:00:02Z")).
		AddClaudeUser("2026-09-15T12:00:00Z", "fresh command").
		AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{{
			"type": "tool_use", "id": "toolu_fresh", "name": "Bash",
			"input": map[string]string{"command": "fresh-cmd"},
		}}, "2026-09-15T12:00:01Z")).
		AddRaw(testjsonl.ClaudeToolResultUserJSON("toolu_fresh", freshMarker, "2026-09-15T12:00:02Z"))
	path := filepath.Join(fx.claudeDir, "proj", "sweep-1.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(b.String()), 0o644))

	syncAndReview(t, fx)
	runner := &review.Runner{
		Store: fx.db, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}
	_, err := runner.CatchUp(ctx)
	require.NoError(t, err)

	origPats, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	require.Len(t, origPats, 2)
	var expiredFP, freshFP string
	for _, p := range origPats {
		if strings.Contains(p.Title, "SWEEP-EXPIRED-SECRET") {
			expiredFP = p.Fingerprint
		} else if strings.Contains(p.Title, "SWEEP-FRESH-KEEP") {
			freshFP = p.Fingerprint
		}
	}
	require.NotEmpty(t, expiredFP)
	require.NotEmpty(t, freshFP)

	// Sweep tool payloads older than 2026-09-15T10:00:00Z (expires toolu_old,
	// keeps toolu_fresh) WITHOUT running BackfillFriction or CatchUp afterward.
	fx.db.ToolPayloadRetentionDays = 1
	swept, err := rebuilddb.New(fx.db.DB).ExpireToolPayloads(ctx, time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	require.Equal(t, 1, swept)

	d, err := fx.db.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, d)
	assert.Equal(t, 1, d.SessionsScanned)
	assert.NotContains(t, string(d.SnapshotJSON), "SWEEP-EXPIRED-SECRET")
	assert.NotContains(t, string(d.Markdown), "SWEEP-EXPIRED-SECRET")
	assert.Contains(t, string(d.SnapshotJSON), "SWEEP-FRESH-KEEP")

	ks := katatest.New(t)
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: ks.Endpoint(), Project: katatest.DefaultProjectName})
	filer := &filing.Filer{
		Kata: conn, Store: fx.db, PublicURL: "https://av.example.test/base",
		Now: func() time.Time { return time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC) },
	}
	_, err = filer.File(ctx, expiredFP)
	require.ErrorIs(t, err, filing.ErrPatternNotFound)
	assert.Empty(t, ks.RequestsMatching(http.MethodPost, "/issues"))

	survivingPats, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{freshFP}})
	require.NoError(t, err)
	require.Len(t, survivingPats, 1)
	assert.Equal(t, 1, survivingPats[0].SessionCount)
}

func TestRestoreDoesNotResurrectPreUpgradeRewrittenTrashedFindings(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fx := newFrictionFixture(t)

	const marker = "bash: TRASHED-REWRITE-SECRET: command not found"
	_ = writeTimedFrictionClaudeSession(t, fx.claudeDir, "tr-1", "2026-09-14T10:00:", marker)
	_ = writeTimedFrictionClaudeSession(t, fx.claudeDir, "tr-2", "2026-09-15T10:00:", marker)

	syncAndReview(t, fx)
	runner := &review.Runner{
		Store: fx.db, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}
	_, err := runner.CatchUp(ctx)
	require.NoError(t, err)

	// Simulate pre-upgrade origin/main: both sessions were rewritten to clean
	// messages (friction_rules_version = '' with stale friction_findings left
	// behind) and then moved to Trash before upgrading.
	require.NoError(t, fx.db.Update(ctx, func(tx *sql.Tx) error {
		for _, sid := range []string{"tr-1", "tr-2"} {
			for _, q := range []string{
				`DELETE FROM tool_result_events WHERE session_id = ?`,
				`DELETE FROM tool_calls WHERE session_id = ?`,
				`DELETE FROM messages WHERE session_id = ?`,
			} {
				if _, err := tx.ExecContext(ctx, q, sid); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO messages (session_id, ordinal, role, content, timestamp, content_length)
				VALUES (?, 0, 'user', 'hi', '2026-09-15T10:00:00Z', 2),
				       (?, 1, 'assistant', 'clean', '2026-09-15T10:00:01Z', 5)`,
				sid, sid); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				UPDATE sessions
				SET message_count = 2, friction_rules_version = '',
				    deleted_at = '2026-09-16T09:15:00Z'
				WHERE id = ?`, sid); err != nil {
				return err
			}
		}
		return nil
	}))

	dbPath := fx.db.Path()
	require.NoError(t, fx.db.Close())

	rwDB, err := archivedb.Wrap(db.Open(ctx, dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rwDB.Close() })

	// Restore both sessions after upgrading; stale findings must NOT return.
	for _, sid := range []string{"tr-1", "tr-2"} {
		_, err := rwDB.RestoreSession(ctx, sid)
		require.NoError(t, err)
		findings, err := rwDB.SessionFrictionFindings(ctx, sid)
		require.NoError(t, err)
		assert.Empty(t, findings)
	}
	for _, date := range []string{"2026-09-14", "2026-09-15"} {
		d, err := rwDB.GetFrictionDigest(ctx, date)
		require.NoError(t, err)
		require.NotNil(t, d)
		assert.NotContains(t, string(d.SnapshotJSON), "TRASHED-REWRITE-SECRET")
		assert.NotContains(t, string(d.Markdown), "TRASHED-REWRITE-SECRET")
	}

	ks := katatest.New(t)
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: ks.Endpoint(), Project: katatest.DefaultProjectName})
	filer := &filing.Filer{
		Kata: conn, Store: rwDB, PublicURL: "https://av.example.test/base",
		Now: func() time.Time { return time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC) },
	}
	rep, err := filer.Reconcile(ctx, filing.Policy{
		Kinds: friction.FileableKinds, Since: "2026-09-14", MinSessions: 2,
	})
	require.NoError(t, err)
	assert.Zero(t, rep)
	assert.Empty(t, ks.RequestsMatching(http.MethodPost, "/issues"))
}

func TestOversizedUnverifiedSessionFailsClosedOnUpgradeAndFiling(t *testing.T) {
	restore := db.SetFrictionVerifyMaxRowsForTest(3)
	t.Cleanup(restore)

	ctx := t.Context()
	fx := newFrictionFixture(t)

	const marker = "bash: OVERSIZED-UNVERIFIED-SECRET: command not found"
	_ = writeTimedFrictionClaudeSession(t, fx.claudeDir, "big-1", "2026-09-15T10:00:", marker)

	syncAndReview(t, fx)
	runner := &review.Runner{
		Store: fx.db, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}
	_, err := runner.CatchUp(ctx)
	require.NoError(t, err)

	origPats, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	require.Len(t, origPats, 1)
	fp := origPats[0].Fingerprint

	insightID, err := fx.db.InsertInsight(ctx, annotationdb.Insight{
		Type: "llm_canned", DateFrom: "2026-09-15", DateTo: "2026-09-15",
		Agent: "claude", Model: new("m"), Content: "review quoting " + marker,
		Kind: "friction_review", SchemaVersion: "1", TemplateID: "tpl", TemplateVersion: "1",
		AggregateHash: "h", CacheKey: "big-cache-1", CacheStatus: "hit",
		ProvenanceJSON: `{"source_versions":{"friction_digest_revision":"1"}}`,
		StructuredJSON: `{}`,
	})
	require.NoError(t, err)

	// Mark the session unverified with > FrictionVerifyMaxRows (4 > 3) clean
	// messages while leaving stale friction_findings, digest, pattern, and
	// cached review behind.
	require.NoError(t, fx.db.Update(ctx, func(tx *sql.Tx) error {
		for _, q := range []string{
			`DELETE FROM tool_result_events WHERE session_id = 'big-1'`,
			`DELETE FROM tool_calls WHERE session_id = 'big-1'`,
			`DELETE FROM messages WHERE session_id = 'big-1'`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO messages (session_id, ordinal, role, content, timestamp, content_length)
			VALUES ('big-1', 0, 'user', 'm0', '2026-09-15T10:00:00Z', 2),
			       ('big-1', 1, 'assistant', 'm1', '2026-09-15T10:00:01Z', 2),
			       ('big-1', 2, 'user', 'm2', '2026-09-15T10:00:02Z', 2),
			       ('big-1', 3, 'assistant', 'm3', '2026-09-15T10:00:03Z', 2)`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET message_count = 4, friction_rules_version = '' WHERE id = 'big-1'`)
		return err
	}))

	dbPath := fx.db.Path()
	require.NoError(t, fx.db.Close())

	rwDB, err := archivedb.Wrap(db.Open(ctx, dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rwDB.Close() })

	findings, err := rwDB.SessionFrictionFindings(ctx, "big-1")
	require.NoError(t, err)
	assert.Empty(t, findings)

	d, err := rwDB.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, d)
	assert.Zero(t, d.SessionsScanned)
	assert.NotContains(t, string(d.SnapshotJSON), "OVERSIZED-UNVERIFIED-SECRET")
	assert.NotContains(t, string(d.Markdown), "OVERSIZED-UNVERIFIED-SECRET")

	ins, err := rwDB.GetInsight(ctx, insightID)
	require.NoError(t, err)
	assert.Nil(t, ins)

	ks := katatest.New(t)
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: ks.Endpoint(), Project: katatest.DefaultProjectName})
	filer := &filing.Filer{
		Kata: conn, Store: rwDB, PublicURL: "https://av.example.test/base",
		Now: func() time.Time { return time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC) },
	}
	_, err = filer.File(ctx, fp)
	require.ErrorIs(t, err, filing.ErrPatternNotFound)
	assert.Empty(t, ks.RequestsMatching(http.MethodPost, "/issues"))
}

func TestFullResyncAfterAppendPreservesHistoricalPatternsOutsideCatchUpWindow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fx := newFrictionFixture(t)

	const marker = "bash: HIST-APPEND-ERR: command not found"
	path := writeTimedFrictionClaudeSession(t, fx.claudeDir, "hist-1", "2026-09-01T10:00:", marker)

	syncAndReview(t, fx)
	earlyRunner := &review.Runner{
		Store: fx.db, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 9, 2, 9, 0, 0, 0, time.UTC) },
	}
	_, err := earlyRunner.CatchUp(ctx)
	require.NoError(t, err)

	// Append a clean follow-up message and run SyncAll without BackfillFriction
	// so friction_rules_version is empty when ResyncAll runs.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-09-01T10:05:00Z", "thanks").
		AddClaudeAssistant("2026-09-01T10:05:01Z", "you are welcome").
		String())
	require.NoError(t, err)
	require.NoError(t, f.Close())
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(path, future, future))

	fx.engine.SyncAll(ctx, nil)

	stats := fx.engine.ResyncAll(ctx, nil)
	require.False(t, stats.Aborted)
	_, err = fx.engine.BackfillFriction(ctx)
	require.NoError(t, err)

	// Run CatchUp well outside the 7-day window so the 2026-09-01 digest cannot
	// be rebuilt if resync reconciliation mistakenly erased it.
	lateRunner := &review.Runner{
		Store: fx.db, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 9, 20, 9, 0, 0, 0, time.UTC) },
	}
	_, err = lateRunner.CatchUp(ctx)
	require.NoError(t, err)

	findings, err := fx.db.SessionFrictionFindings(ctx, "hist-1")
	require.NoError(t, err)
	require.Len(t, findings, 1)

	d, err := fx.db.GetFrictionDigest(ctx, "2026-09-01")
	require.NoError(t, err)
	require.NotNil(t, d)
	assert.Equal(t, 1, d.SessionsScanned)
	assert.Contains(t, string(d.SnapshotJSON), "HIST-APPEND-ERR")

	pats, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	require.Len(t, pats, 1)
	assert.Equal(t, 1, pats[0].SessionCount)
}

func TestPartialRewriteSameOrdinalTwoCallsAndTruncatedCorrectionWindow(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fx := newFrictionFixture(t)

	// 1. Two failing Bash calls inside one assistant message (same ordinal).
	// Fixing only the first call must preserve the surviving error in findings,
	// digest membership, SessionsScanned, and pattern counts.
	const fixedMarker = "bash: SAME-ORD-FIX: command not found"
	const keepMarker = "bash: SAME-ORD-KEEP: command not found"
	buildTwoCalls := func(firstResult string) string {
		return testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-09-15T10:00:00Z", "run two checks").
			AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{
				{
					"type": "tool_use", "id": "toolu_a", "name": "Bash",
					"input": map[string]string{"command": "cmd-a"},
				},
				{
					"type": "tool_use", "id": "toolu_b", "name": "Bash",
					"input": map[string]string{"command": "cmd-b"},
				},
			}, "2026-09-15T10:00:01Z")).
			AddRaw(testjsonl.ClaudeToolResultUserJSON("toolu_a", firstResult, "2026-09-15T10:00:02Z")).
			AddRaw(testjsonl.ClaudeToolResultUserJSON("toolu_b", keepMarker, "2026-09-15T10:00:03Z")).
			String()
	}
	sameOrdPath := filepath.Join(fx.claudeDir, "proj", "same-ord-1.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(sameOrdPath), 0o755))
	require.NoError(t, os.WriteFile(sameOrdPath, []byte(buildTwoCalls(fixedMarker)), 0o644))

	// 2. A correction anchored before the final assistant response. Truncating
	// that final response invalidates the correction window and must scrub it
	// immediately so manual filing cannot send it.
	corrPrefix := testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-09-15T11:00:00Z", "build the widget").
		AddClaudeAssistant("2026-09-15T11:00:01Z", "I built the widget with option A.").
		AddClaudeUser("2026-09-15T11:00:02Z", "No, don't use option A, use option B instead. CORR-TRUNC-MARKER")
	corrFull := corrPrefix.String() + testjsonl.NewSessionBuilder().
		AddClaudeAssistant("2026-09-15T11:00:03Z", "Got it, switching to option B.").
		String()
	corrPath := filepath.Join(fx.claudeDir, "proj", "corr-trunc-1.jsonl")
	require.NoError(t, os.WriteFile(corrPath, []byte(corrFull), 0o644))

	syncAndReview(t, fx)
	runner := &review.Runner{
		Store: fx.db, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}
	_, err := runner.CatchUp(ctx)
	require.NoError(t, err)

	origCorrPats, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindCorrection)})
	require.NoError(t, err)
	require.Len(t, origCorrPats, 1)
	corrFP := origCorrPats[0].Fingerprint

	// Rewrite both transcripts and run ordinary SyncAll without BackfillFriction.
	require.NoError(t, os.WriteFile(sameOrdPath, []byte(buildTwoCalls("ok")), 0o644))
	require.NoError(t, os.WriteFile(corrPath, []byte(corrPrefix.String()), 0o644))
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(sameOrdPath, future, future))
	require.NoError(t, os.Chtimes(corrPath, future, future))
	fx.engine.SyncAll(ctx, nil)

	// Surviving sibling Bash error on the mutated ordinal must stay intact.
	sameOrdFindings, err := fx.db.SessionFrictionFindings(ctx, "same-ord-1")
	require.NoError(t, err)
	require.Len(t, sameOrdFindings, 1)
	assert.Contains(t, sameOrdFindings[0].Text, "SAME-ORD-KEEP")

	// Truncated correction must be gone from findings, digest, patterns, and filing.
	corrFindings, err := fx.db.SessionFrictionFindings(ctx, "corr-trunc-1")
	require.NoError(t, err)
	assert.Empty(t, corrFindings)

	d, err := fx.db.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, d)
	assert.Equal(t, 1, d.SessionsScanned)
	assert.Contains(t, string(d.SnapshotJSON), "SAME-ORD-KEEP")
	assert.NotContains(t, string(d.SnapshotJSON), "SAME-ORD-FIX")
	assert.NotContains(t, string(d.SnapshotJSON), "CORR-TRUNC-MARKER")

	errPats, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	require.Len(t, errPats, 1)
	assert.Equal(t, 1, errPats[0].SessionCount)
	assert.Contains(t, errPats[0].Title, "SAME-ORD-KEEP")

	ks := katatest.New(t)
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: ks.Endpoint(), Project: katatest.DefaultProjectName})
	filer := &filing.Filer{
		Kata: conn, Store: fx.db, PublicURL: "https://av.example.test/base",
		Now: func() time.Time { return time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC) },
	}
	_, err = filer.File(ctx, corrFP)
	require.ErrorIs(t, err, filing.ErrPatternNotFound)
	assert.Empty(t, ks.RequestsMatching(http.MethodPost, "/issues"))
}

func TestReadOnlySQLiteDateFilterExcludesReplacedSessionNewFindings(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fx := newFrictionFixture(t)

	const oldMarker = "bash: RO-DATE-OLD: command not found"
	const newMarker = "bash: RO-DATE-NEW: command not found"
	path := writeTimedFrictionClaudeSession(t, fx.claudeDir, "ro-date-1", "2026-09-15T10:00:", oldMarker)
	syncAndReview(t, fx)
	runner := &review.Runner{
		Store: fx.db, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}
	_, err := runner.CatchUp(ctx)
	require.NoError(t, err)

	// Simulate pre-reconciliation replacement: messages and friction_findings
	// now hold only the newer error, while 2026-09-15 digest & membership still
	// hold the replaced error.
	_ = path
	newSig := friction.Signal{
		Kind: friction.KindError, SubjectID: "ro-date-1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: newMarker, Ordinal: new(1),
	}
	_, err = fx.db.Writer().Exec(ctx, `DELETE FROM friction_findings WHERE session_id = 'ro-date-1'`)
	require.NoError(t, err)
	_, err = fx.db.Writer().Exec(ctx, `
		INSERT INTO friction_findings (session_id, kind, detector, message_ordinal, tool_name, label, text, evidence, title, fingerprint, occurred_at, seq, rules_version)
		VALUES ('ro-date-1', 'error', 'error', 1, 'Bash', '', ?, '', ?, ?, '2026-09-17T10:00:00Z', 0, ?)`,
		newMarker, newSig.Title(), newSig.Fingerprint(), friction.RulesVersion)
	require.NoError(t, err)

	dbPath := fx.db.Path()
	require.NoError(t, fx.db.Close())

	roDB, err := archivedb.Wrap(db.OpenReadOnly(ctx, dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { _ = roDB.Close() })

	roD, err := roDB.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	require.NotNil(t, roD)
	assert.Zero(t, roD.SessionsScanned)

	roFindings, _, err := roDB.ListFrictionFindings(ctx, frictiondb.FrictionFindingFilter{Date: "2026-09-15"})
	require.NoError(t, err)
	assert.Empty(t, roFindings, "read-only date-filtered findings must not return replacement findings for a dropped member")
}

func TestIdenticalSameOrdinalCallsPinnedRewriteAndResyncTrashRestoreBeforeBackfill(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("identical_same_ordinal_calls_keep_surviving_call_index", func(t *testing.T) {
		t.Parallel()
		fx := newFrictionFixture(t)
		const dupErr = "bash: DUP-CALL-ERR: command not found"
		build := func(firstResult string) string {
			return testjsonl.NewSessionBuilder().
				AddClaudeUser("2026-09-15T10:00:00Z", "run identical commands").
				AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{
					{"type": "tool_use", "id": "toolu_0", "name": "Bash", "input": map[string]string{"command": "dup-cmd"}},
					{"type": "tool_use", "id": "toolu_1", "name": "Bash", "input": map[string]string{"command": "dup-cmd"}},
				}, "2026-09-15T10:00:01Z")).
				AddRaw(testjsonl.ClaudeToolResultUserJSON("toolu_0", firstResult, "2026-09-15T10:00:02Z")).
				AddRaw(testjsonl.ClaudeToolResultUserJSON("toolu_1", dupErr, "2026-09-15T10:00:03Z")).
				String()
		}
		path := filepath.Join(fx.claudeDir, "proj", "dup-call-1.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(build(dupErr)), 0o644))

		syncAndReview(t, fx)
		runner := &review.Runner{
			Store: fx.db, Loc: time.UTC,
			Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
		}
		_, err := runner.CatchUp(ctx)
		require.NoError(t, err)

		// Fix call 0 while leaving call 1 failing with identical error text.
		require.NoError(t, os.WriteFile(path, []byte(build("ok")), 0o644))
		future := time.Now().Add(2 * time.Second)
		require.NoError(t, os.Chtimes(path, future, future))
		fx.engine.SyncAll(ctx, nil)

		findings, err := fx.db.SessionFrictionFindings(ctx, "dup-call-1")
		require.NoError(t, err)
		require.Len(t, findings, 1)
		require.NotNil(t, findings[0].CallIndex)
		assert.Equal(t, 1, *findings[0].CallIndex, "surviving finding must keep call_index=1")

		d, err := fx.db.GetFrictionDigest(ctx, "2026-09-15")
		require.NoError(t, err)
		snap, err := friction.DecodeStoredSnapshot(d.SnapshotJSON)
		require.NoError(t, err)
		require.Len(t, snap.Signals, 1)
		require.NotNil(t, snap.Signals[0].CallIndex)
		assert.Equal(t, 1, *snap.Signals[0].CallIndex, "saved digest signal must keep call_index=1")
	})

	t.Run("rewriting_pinned_tail_message_preserves_unaffected_earlier_error", func(t *testing.T) {
		t.Parallel()
		fx := newFrictionFixture(t)
		const keepMarker = "bash: PIN-KEEP-ERR: command not found"
		const dropMarker = "bash: PIN-DROP-ERR: command not found"
		prefix := testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-09-15T10:00:00Z", "run first").
			AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{{
				"type": "tool_use", "id": "toolu_keep", "name": "Bash",
				"input": map[string]string{"command": "keep-cmd"},
			}}, "2026-09-15T10:00:01Z")).
			AddRaw(testjsonl.ClaudeToolResultUserJSON("toolu_keep", keepMarker, "2026-09-15T10:00:02Z")).
			String()
		tailBad := testjsonl.NewSessionBuilder().
			AddRaw(`{"type":"assistant","timestamp":"2026-09-15T10:00:03Z","message":{"id":"msg_pin_1","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"tool_use","id":"toolu_drop","name":"Bash","input":{"command":"drop-cmd"}}]}}`).
			AddRaw(testjsonl.ClaudeToolResultUserJSON("toolu_drop", dropMarker, "2026-09-15T10:00:04Z")).
			String()
		tailGood := testjsonl.NewSessionBuilder().
			AddRaw(`{"type":"assistant","timestamp":"2026-09-15T10:00:03Z","message":{"id":"msg_pin_1","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"rewritten cleanly"}]}}`).
			String()
		path := filepath.Join(fx.claudeDir, "proj", "pin-rewrite-1.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(prefix+tailBad), 0o644))

		syncAndReview(t, fx)
		runner := &review.Runner{
			Store: fx.db, Loc: time.UTC,
			Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
		}
		_, err := runner.CatchUp(ctx)
		require.NoError(t, err)

		// Pin the final message so messageDiffNeedsPinRemapTx forces a pin-remap rewrite.
		msgs, err := fx.db.GetAllMessages(ctx, "pin-rewrite-1")
		require.NoError(t, err)
		require.NotEmpty(t, msgs)
		last := msgs[len(msgs)-1]
		_, err = fx.db.PinMessage(ctx, "pin-rewrite-1", last.ID, nil)
		require.NoError(t, err)

		require.NoError(t, os.WriteFile(path, []byte(prefix+tailGood), 0o644))
		future := time.Now().Add(2 * time.Second)
		require.NoError(t, os.Chtimes(path, future, future))
		fx.engine.SyncAll(ctx, nil)

		findings, err := fx.db.SessionFrictionFindings(ctx, "pin-rewrite-1")
		require.NoError(t, err)
		require.Len(t, findings, 1)
		assert.Contains(t, findings[0].Text, "PIN-KEEP-ERR")

		d, err := fx.db.GetFrictionDigest(ctx, "2026-09-15")
		require.NoError(t, err)
		assert.Equal(t, 1, d.SessionsScanned)
		assert.Contains(t, string(d.SnapshotJSON), "PIN-KEEP-ERR")
		assert.NotContains(t, string(d.SnapshotJSON), "PIN-DROP-ERR")
	})

	t.Run("append_sync_resync_trash_restore_before_backfill_keeps_historical_pattern", func(t *testing.T) {
		t.Parallel()
		fx := newFrictionFixture(t)
		const marker = "bash: HIST-RESTORE-ERR: command not found"
		path := writeTimedFrictionClaudeSession(t, fx.claudeDir, "hist-tr-1", "2026-09-01T10:00:", marker)

		syncAndReview(t, fx)
		earlyRunner := &review.Runner{
			Store: fx.db, Loc: time.UTC,
			Now: func() time.Time { return time.Date(2026, 9, 2, 9, 0, 0, 0, time.UTC) },
		}
		_, err := earlyRunner.CatchUp(ctx)
		require.NoError(t, err)

		// Append clean turn -> SyncAll (no backfill) -> ResyncAll -> Trash -> Restore (before backfill).
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = f.WriteString(testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-09-01T10:05:00Z", "thanks").
			AddClaudeAssistant("2026-09-01T10:05:01Z", "welcome").
			String())
		require.NoError(t, err)
		require.NoError(t, f.Close())
		future := time.Now().Add(2 * time.Second)
		require.NoError(t, os.Chtimes(path, future, future))

		fx.engine.SyncAll(ctx, nil)
		stats := fx.engine.ResyncAll(ctx, nil)
		require.False(t, stats.Aborted)

		require.NoError(t, fx.db.SoftDeleteSession(ctx, "hist-tr-1"))
		_, err = fx.db.RestoreSession(ctx, "hist-tr-1")
		require.NoError(t, err)

		_, err = fx.engine.BackfillFriction(ctx)
		require.NoError(t, err)
		lateRunner := &review.Runner{
			Store: fx.db, Loc: time.UTC,
			Now: func() time.Time { return time.Date(2026, 9, 20, 9, 0, 0, 0, time.UTC) },
		}
		_, err = lateRunner.CatchUp(ctx)
		require.NoError(t, err)

		d, err := fx.db.GetFrictionDigest(ctx, "2026-09-01")
		require.NoError(t, err)
		assert.Equal(t, 1, d.SessionsScanned)
		assert.Contains(t, string(d.SnapshotJSON), "HIST-RESTORE-ERR")

		pats, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
		require.NoError(t, err)
		require.Len(t, pats, 1)
		assert.Equal(t, 1, pats[0].SessionCount)
	})
}

func TestUnbackfilledRestoredSessionScrubsCorrectedAndExpiredToolErrors(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("corrected_error_before_backfill_blocked_from_auto_filing", func(t *testing.T) {
		t.Parallel()
		fx := newFrictionFixture(t)
		const marker = "bash: UNBACKFILLED-CORR-ERR: command not found"
		p1 := writeTimedFrictionClaudeSession(t, fx.claudeDir, "unbf-corr-1", "2026-09-15T10:00:", marker)
		_ = writeTimedFrictionClaudeSession(t, fx.claudeDir, "unbf-corr-2", "2026-09-15T11:00:", marker)

		syncAndReview(t, fx)
		runner := &review.Runner{
			Store: fx.db, Loc: time.UTC,
			Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
		}
		_, err := runner.CatchUp(ctx)
		require.NoError(t, err)

		// Append clean turn directly on disk (no incremental sync first), run
		// ResyncAll so friction_findings is empty and friction_rules_version='',
		// then trash and restore before backfill.
		f, err := os.OpenFile(p1, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = f.WriteString(testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-09-15T10:05:00Z", "thanks").
			AddClaudeAssistant("2026-09-15T10:05:01Z", "welcome").
			String())
		require.NoError(t, err)
		require.NoError(t, f.Close())
		future := time.Now().Add(2 * time.Second)
		require.NoError(t, os.Chtimes(p1, future, future))

		stats := fx.engine.ResyncAll(ctx, nil)
		require.False(t, stats.Aborted)
		require.NoError(t, fx.db.SoftDeleteSession(ctx, "unbf-corr-1"))
		_, err = fx.db.RestoreSession(ctx, "unbf-corr-1")
		require.NoError(t, err)

		// Correct the failing tool call to OK and run incremental SyncAll (no backfill).
		fixed := testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-09-15T10:00:00Z", "run tests").
			AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{{
				"type": "tool_use", "id": "toolu_1", "name": "Bash",
				"input": map[string]string{"command": "go test ./..."},
			}}, "2026-09-15T10:00:01Z")).
			AddRaw(testjsonl.ClaudeToolResultUserJSON("toolu_1", "OK", "2026-09-15T10:00:02Z")).
			AddClaudeAssistant("2026-09-15T10:00:03Z", "Done.").
			AddClaudeUser("2026-09-15T10:05:00Z", "thanks").
			AddClaudeAssistant("2026-09-15T10:05:01Z", "welcome").
			String()
		require.NoError(t, os.WriteFile(p1, []byte(fixed), 0o644))
		future = time.Now().Add(4 * time.Second)
		require.NoError(t, os.Chtimes(p1, future, future))
		fx.engine.SyncAll(ctx, nil)

		pats, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
		require.NoError(t, err)
		require.Len(t, pats, 1)
		assert.Equal(t, 1, pats[0].SessionCount, "corrected unbackfilled session must drop pattern count from 2 to 1")

		srv := katatest.New(t)
		conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: srv.Endpoint(), Project: katatest.DefaultProjectName})
		filer := &filing.Filer{Kata: conn, Store: fx.db}
		rep, err := filer.Reconcile(ctx, filing.Policy{
			Kinds: []friction.Kind{friction.KindError}, MinSessions: 2, MaxNew: 5, Since: "2026-09-01",
		})
		require.NoError(t, err)
		assert.Zero(t, rep.Created)
		assert.Empty(t, srv.RequestsMatching(http.MethodPost, "/issues"))
	})

	t.Run("retention_expiry_before_backfill_scrubs_digest_summary_and_manual_filing", func(t *testing.T) {
		t.Parallel()
		fx := newFrictionFixture(t)
		const marker = "bash: UNBACKFILLED-EXPIRE-ERR: command not found"
		p1 := writeTimedFrictionClaudeSession(t, fx.claudeDir, "unbf-exp-1", "2026-09-01T10:00:", marker)

		syncAndReview(t, fx)
		runner := &review.Runner{
			Store: fx.db, Loc: time.UTC,
			Now: func() time.Time { return time.Date(2026, 9, 2, 9, 0, 0, 0, time.UTC) },
		}
		_, err := runner.CatchUp(ctx)
		require.NoError(t, err)

		patsBefore, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
		require.NoError(t, err)
		require.Len(t, patsBefore, 1)
		fp := patsBefore[0].Fingerprint

		// Append clean turn on disk, run ResyncAll directly, trash and restore
		// before backfill, then seed a cached friction_review insight.
		f, err := os.OpenFile(p1, os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		_, err = f.WriteString(testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-09-01T10:05:00Z", "thanks").
			AddClaudeAssistant("2026-09-01T10:05:01Z", "welcome").
			String())
		require.NoError(t, err)
		require.NoError(t, f.Close())
		future := time.Now().Add(2 * time.Second)
		require.NoError(t, os.Chtimes(p1, future, future))

		stats := fx.engine.ResyncAll(ctx, nil)
		require.False(t, stats.Aborted)
		require.NoError(t, fx.db.SoftDeleteSession(ctx, "unbf-exp-1"))
		_, err = fx.db.RestoreSession(ctx, "unbf-exp-1")
		require.NoError(t, err)

		_, err = fx.db.InsertInsight(ctx, annotationdb.Insight{
			Type: "llm_canned", DateFrom: "2026-09-01", DateTo: "2026-09-01",
			Agent: "claude", Content: "Summary mentioning " + marker,
			Kind: "friction_review", SchemaVersion: "1",
			CacheKey: "unbf-exp-cache", CacheStatus: "hit",
			ProvenanceJSON: `{"source_versions":{"friction_digest_revision":"3"}}`,
		})
		require.NoError(t, err)

		// Expire tool payloads before backfill runs.
		fx.db.ToolPayloadRetentionDays = 1
		expired, err := rebuilddb.New(fx.db.DB).ExpireToolPayloads(ctx, time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC))
		require.NoError(t, err)
		assert.Equal(t, 1, expired)

		d, err := fx.db.GetFrictionDigest(ctx, "2026-09-01")
		require.NoError(t, err)
		assert.NotContains(t, string(d.SnapshotJSON), "UNBACKFILLED-EXPIRE-ERR")
		assert.NotContains(t, string(d.Markdown), "UNBACKFILLED-EXPIRE-ERR")

		insights, err := fx.db.ListInsights(ctx, annotationdb.InsightFilter{Type: "llm_canned"})
		require.NoError(t, err)
		assert.Empty(t, insights, "cached friction_review summary must be invalidated after retention expiry")

		srv := katatest.New(t)
		conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: srv.Endpoint(), Project: katatest.DefaultProjectName})
		filer := &filing.Filer{Kata: conn, Store: fx.db}
		_, err = filer.File(ctx, fp)
		require.ErrorIs(t, err, filing.ErrPatternNotFound)
		assert.Empty(t, srv.RequestsMatching(http.MethodPost, "/issues"))
	})
}

func TestClearSessionFrictionRewritePreservesSurvivingHistoricalFindings(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	t.Run("editing_opening_prompt_keeps_unchanged_bash_error", func(t *testing.T) {
		t.Parallel()
		fx := newFrictionFixture(t)
		const keepErr = "bash: PROMPT-EDIT-KEEP-ERR: command not found"
		build := func(prompt, toolResult string) string {
			return testjsonl.NewSessionBuilder().
				AddClaudeUser("2026-09-01T10:00:00Z", prompt).
				AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{{
					"type": "tool_use", "id": "toolu_keep", "name": "Bash",
					"input": map[string]string{"command": "keep-cmd"},
				}}, "2026-09-01T10:00:01Z")).
				AddRaw(testjsonl.ClaudeToolResultUserJSON("toolu_keep", toolResult, "2026-09-01T10:00:02Z")).
				AddClaudeAssistant("2026-09-01T10:00:03Z", "Done.").
				String()
		}
		path := filepath.Join(fx.claudeDir, "proj", "prompt-edit-1.jsonl")
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(build("original prompt", keepErr)), 0o644))

		syncAndReview(t, fx)
		runner := &review.Runner{
			Store: fx.db, Loc: time.UTC,
			Now: func() time.Time { return time.Date(2026, 9, 2, 9, 0, 0, 0, time.UTC) },
		}
		_, err := runner.CatchUp(ctx)
		require.NoError(t, err)

		// Rewrite only the opening user prompt (full-replace path without diff);
		// the unchanged Bash error must remain in the historical digest & pattern.
		require.NoError(t, os.WriteFile(path, []byte(build("edited opening prompt", keepErr)), 0o644))
		future := time.Now().Add(2 * time.Second)
		require.NoError(t, os.Chtimes(path, future, future))
		fx.engine.SyncAll(ctx, nil)

		d, err := fx.db.GetFrictionDigest(ctx, "2026-09-01")
		require.NoError(t, err)
		require.NotNil(t, d)
		assert.Equal(t, 1, d.SessionsScanned)
		assert.Contains(t, string(d.SnapshotJSON), "PROMPT-EDIT-KEEP-ERR")

		pats, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
		require.NoError(t, err)
		require.Len(t, pats, 1)
		assert.Equal(t, 1, pats[0].SessionCount)

		// Now remove the error in another opening-prompt rewrite: it must be scrubbed immediately.
		require.NoError(t, os.WriteFile(path, []byte(build("edited opening prompt again", "OK")), 0o644))
		future2 := future.Add(2 * time.Second)
		require.NoError(t, os.Chtimes(path, future2, future2))
		fx.engine.SyncAll(ctx, nil)

		dAfter, err := fx.db.GetFrictionDigest(ctx, "2026-09-01")
		require.NoError(t, err)
		require.NotNil(t, dAfter)
		assert.Zero(t, dAfter.SessionsScanned)
		assert.NotContains(t, string(dAfter.SnapshotJSON), "PROMPT-EDIT-KEEP-ERR")

		patsAfter, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
		require.NoError(t, err)
		assert.Empty(t, patsAfter)
	})

	t.Run("staged_import_fixing_one_of_two_errors_preserves_surviving_error", func(t *testing.T) {
		t.Parallel()
		fx := newFrictionFixture(t)
		const keepErr = "bash: STAGED-KEEP-ERR: command not found"
		const dropErr = "bash: STAGED-DROP-ERR: command not found"
		const sid = "codex:staged-rewrite-1"
		t0 := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)

		require.NoError(t, fx.db.UpsertSession(ctx, db.Session{
			ID: sid, Project: "proj", Machine: "machine-a", Agent: "codex",
			FirstMessage: new("run commands"), StartedAt: new(t0.Format(time.RFC3339)),
			EndedAt: new(t0.Add(time.Minute).Format(time.RFC3339)), MessageCount: 3,
			UserMessageCount: 1,
		}))
		makeMsgs := func(secondResult string) []db.Message {
			return []db.Message{
				{SessionID: sid, Ordinal: 0, Role: "user", Content: "run commands", Timestamp: t0.Format(time.RFC3339)},
				{
					SessionID: sid, Ordinal: 1, Role: "assistant", Content: "step 1", HasToolUse: true,
					Timestamp: t0.Add(time.Second).Format(time.RFC3339),
					ToolCalls: []db.ToolCall{{
						SessionID: sid, ToolUseID: "call_keep", ToolName: "exec_command", Category: "Bash",
						InputJSON: `{"cmd":"keep-cmd"}`, ResultContent: keepErr, ResultContentLength: len(keepErr),
					}},
				},
				{
					SessionID: sid, Ordinal: 2, Role: "assistant", Content: "step 2", HasToolUse: true,
					Timestamp: t0.Add(2 * time.Second).Format(time.RFC3339),
					ToolCalls: []db.ToolCall{{
						SessionID: sid, ToolUseID: "call_drop", ToolName: "exec_command", Category: "Bash",
						InputJSON: `{"cmd":"drop-cmd"}`, ResultContent: secondResult, ResultContentLength: len(secondResult),
					}},
				},
			}
		}
		require.NoError(t, fx.db.InsertMessages(ctx, makeMsgs(dropErr)))
		_, err := fx.engine.BackfillFriction(ctx)
		require.NoError(t, err)

		runner := &review.Runner{
			Store: fx.db, Loc: time.UTC,
			Now: func() time.Time { return time.Date(2026, 9, 2, 9, 0, 0, 0, time.UTC) },
		}
		_, err = runner.CatchUp(ctx)
		require.NoError(t, err)

		// Rewrite via ReplaceSessionContentStaged (nil signalsFn, matching large staged import):
		// call_drop becomes OK while call_keep remains failing.
		staged := coretest.NewScratchStagedResults(t)
		staged.AddEvent(t, "call_keep", keepErr)
		staged.AddEvent(t, "call_drop", "OK")
		_, err = staged.DB.ExecContext(ctx, `UPDATE stage_events SET status = 'errored' WHERE tool_use_id = 'call_keep'`)
		require.NoError(t, err)
		require.NoError(t, fx.db.ReplaceSessionContentStaged(
			ctx, sid, makeMsgs("OK"), staged, nil, nil,
		))

		d, err := fx.db.GetFrictionDigest(ctx, "2026-09-01")
		require.NoError(t, err)
		require.NotNil(t, d)
		assert.Equal(t, 1, d.SessionsScanned)
		assert.Contains(t, string(d.SnapshotJSON), "STAGED-KEEP-ERR")
		assert.NotContains(t, string(d.SnapshotJSON), "STAGED-DROP-ERR")

		pats, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
		require.NoError(t, err)
		require.Len(t, pats, 1, "surviving error pattern must remain while fixed error pattern is removed")
		assert.Contains(t, pats[0].Title, "STAGED-KEEP-ERR")
		assert.Equal(t, 1, pats[0].SessionCount)
	})
}

func TestIncrementalToolResultUpdateScrubsObsoleteErrorBeforeBackfill(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fx := newFrictionFixture(t)

	const marker = "bash: INCR-RESULT-OBSOLETE-ERR: command not found"
	path := filepath.Join(fx.claudeDir, "proj", "incr-result-1.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	initial := testjsonl.NewSessionBuilder().
		AddClaudeUser("2026-09-14T10:00:00Z", "run command").
		AddRaw(testjsonl.ClaudeAssistantJSON([]map[string]any{{
			"type": "tool_use", "id": "toolu_1", "name": "Bash",
			"input": map[string]string{"command": "run-cmd"},
		}}, "2026-09-14T10:00:01Z")).
		AddRaw(testjsonl.ClaudeToolResultUserJSON("toolu_1", marker, "2026-09-14T10:00:02Z")).
		String()
	require.NoError(t, os.WriteFile(path, []byte(initial), 0o644))

	syncAndReview(t, fx)
	runner := &review.Runner{
		Store: fx.db, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 9, 15, 9, 0, 0, 0, time.UTC) },
	}
	_, err := runner.CatchUp(ctx)
	require.NoError(t, err)

	origPats, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	require.Len(t, origPats, 1)
	fp := origPats[0].Fingerprint

	insightID, err := fx.db.InsertInsight(ctx, annotationdb.Insight{
		Type: "llm_canned", DateFrom: "2026-09-14", DateTo: "2026-09-14",
		Agent: "claude", Model: new("m"), Content: "review mentioning " + marker,
		Kind: "friction_review", SchemaVersion: "1", TemplateID: "tpl", TemplateVersion: "1",
		AggregateHash: "h", CacheKey: "incr-result-cache", CacheStatus: "hit",
		ProvenanceJSON: `{"source_versions":{"friction_digest_revision":"1"}}`,
		StructuredJSON: `{}`,
	})
	require.NoError(t, err)

	// Append a successful tool_result for toolu_1 and run SyncAll without backfill.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	require.NoError(t, err)
	_, err = f.WriteString(testjsonl.ClaudeToolResultUserJSON("toolu_1", "OK", "2026-09-14T10:00:03Z") + "\n")
	require.NoError(t, err)
	require.NoError(t, f.Close())
	future := time.Now().Add(2 * time.Second)
	require.NoError(t, os.Chtimes(path, future, future))

	fx.engine.SyncAll(ctx, nil)

	d, err := fx.db.GetFrictionDigest(ctx, "2026-09-14")
	require.NoError(t, err)
	require.NotNil(t, d)
	assert.Zero(t, d.SessionsScanned)
	assert.NotContains(t, string(d.SnapshotJSON), "INCR-RESULT-OBSOLETE-ERR")
	assert.NotContains(t, string(d.Markdown), "INCR-RESULT-OBSOLETE-ERR")

	findings, _, err := fx.db.ListFrictionFindings(ctx, frictiondb.FrictionFindingFilter{Date: "2026-09-14"})
	require.NoError(t, err)
	assert.Empty(t, findings)

	pats, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{fp}})
	require.NoError(t, err)
	assert.Empty(t, pats)

	ins, err := fx.db.GetInsight(ctx, insightID)
	require.NoError(t, err)
	assert.Nil(t, ins)
	cached, err := fx.db.GetCachedInsight(ctx, "incr-result-cache")
	require.NoError(t, err)
	assert.Nil(t, cached)

	ks := katatest.New(t)
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: ks.Endpoint(), Project: katatest.DefaultProjectName})
	filer := &filing.Filer{Kata: conn, Store: fx.db, Now: func() time.Time { return time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC) }}
	_, err = filer.File(ctx, fp)
	require.ErrorIs(t, err, filing.ErrPatternNotFound)
	assert.Empty(t, ks.RequestsMatching(http.MethodPost, "/issues"))
}

func TestReplaceSessionKeepingTrashedCopyPreservesSurvivingHistoricalFindings(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	fx := newFrictionFixture(t)

	const sid = "claude-ai:browser-sync-1"
	const keepErr = "bash: BROWSER-SYNC-KEEP-ERR: command not found"
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	makeWrite := func(prompt, toolResult string) db.SessionBatchWrite {
		return db.SessionBatchWrite{
			Session: db.Session{
				ID: sid, Project: "claude-ai", Machine: "machine-a", Agent: "claude-ai",
				FirstMessage: new(prompt), StartedAt: new(t0.Format(time.RFC3339)),
				EndedAt:      new(t0.Add(time.Minute).Format(time.RFC3339)),
				MessageCount: 3, UserMessageCount: 1,
			},
			Messages: []db.Message{
				{SessionID: sid, Ordinal: 0, Role: "user", Content: prompt, Timestamp: t0.Format(time.RFC3339)},
				{
					SessionID: sid, Ordinal: 1, Role: "assistant", Content: "running", HasToolUse: true,
					Timestamp: t0.Add(time.Second).Format(time.RFC3339),
					ToolCalls: []db.ToolCall{{
						SessionID: sid, ToolUseID: "toolu_1", ToolName: "Bash", Category: "Bash",
						InputJSON: `{"command":"run"}`, ResultContent: toolResult, ResultContentLength: len(toolResult),
					}},
				},
				{SessionID: sid, Ordinal: 2, Role: "assistant", Content: "done", Timestamp: t0.Add(2 * time.Second).Format(time.RFC3339)},
			},
			KeepTrashedCopyOnlyOnPinLoss: true,
		}
	}

	_, err := fx.db.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{makeWrite("original prompt", keepErr)})
	require.NoError(t, err)
	_, err = fx.engine.BackfillFriction(ctx)
	require.NoError(t, err)

	earlyRunner := &review.Runner{
		Store: fx.db, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 3, 2, 9, 0, 0, 0, time.UTC) },
	}
	_, err = earlyRunner.CatchUp(ctx)
	require.NoError(t, err)

	// Replace only the opening prompt via ReplaceSessionKeepingTrashedCopy;
	// backfill and run catch-up months later so March 1 is outside catch-up.
	_, err = fx.db.ReplaceSessionKeepingTrashedCopy(ctx, makeWrite("edited opening prompt", keepErr))
	require.NoError(t, err)
	_, err = fx.engine.BackfillFriction(ctx)
	require.NoError(t, err)

	lateRunner := &review.Runner{
		Store: fx.db, Loc: time.UTC,
		Now: func() time.Time { return time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC) },
	}
	_, err = lateRunner.CatchUp(ctx)
	require.NoError(t, err)

	d, err := fx.db.GetFrictionDigest(ctx, "2026-03-01")
	require.NoError(t, err)
	require.NotNil(t, d)
	assert.Equal(t, 1, d.SessionsScanned)
	assert.Contains(t, string(d.SnapshotJSON), "BROWSER-SYNC-KEEP-ERR")

	pats, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	require.Len(t, pats, 1)
	assert.Equal(t, 1, pats[0].SessionCount)

	// Replacing the failing result with OK must still scrub immediately before backfill.
	_, err = fx.db.ReplaceSessionKeepingTrashedCopy(ctx, makeWrite("edited opening prompt 2", "OK"))
	require.NoError(t, err)

	dAfter, err := fx.db.GetFrictionDigest(ctx, "2026-03-01")
	require.NoError(t, err)
	require.NotNil(t, dAfter)
	assert.Zero(t, dAfter.SessionsScanned)
	assert.NotContains(t, string(dAfter.SnapshotJSON), "BROWSER-SYNC-KEEP-ERR")

	patsAfter, _, err := fx.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	assert.Empty(t, patsAfter)
}
