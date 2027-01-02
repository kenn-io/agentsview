package sync

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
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
