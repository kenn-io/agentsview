package sync

import (
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/frictiondb"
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

	// Simulate pre-upgrade DB where ro-2's findings were cleared without
	// reconciling its already-saved digest or cached review insight.
	require.NoError(t, fx.db.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM friction_findings WHERE session_id = 'ro-2'`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE sessions SET friction_count = 0, friction_rules_version = '', friction_hash = '' WHERE id = 'ro-2'`)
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
