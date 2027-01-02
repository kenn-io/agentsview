package server_test

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/friction/filing"
	"go.kenn.io/agentsview/internal/friction/review"
	"go.kenn.io/agentsview/internal/ingest"
	"go.kenn.io/agentsview/internal/kata"
	"go.kenn.io/agentsview/internal/kata/katatest"
	"go.kenn.io/agentsview/internal/server"
)

func seedClosedFrictionIssue(t *testing.T, d *archivedb.DB, s *katatest.Server, fp string) string {
	t.Helper()
	occurred := time.Date(2026, 9, 14, 10, 0, 0, 0, time.UTC)
	digest, err := d.GetFrictionDigest(t.Context(), "2026-09-14")
	require.NoError(t, err)
	require.NotNil(t, digest)
	snapshot, err := review.DecodeSnapshot(digest.SnapshotJSON)
	require.NoError(t, err)
	for i := range snapshot.Signals {
		if snapshot.Signals[i].Fingerprint() == fp {
			snapshot.Signals[i].OccurredAt = occurred
		}
	}
	digest.SnapshotJSON, err = review.EncodeSnapshot(snapshot)
	require.NoError(t, err)
	digest.Revision++
	require.NoError(t, d.SaveFrictionDigest(t.Context(), *digest, nil, nil))
	closed := time.Date(2026, 9, 13, 12, 0, 0, 0, time.UTC)
	is := s.AddIssue(katatest.Issue{Title: "issue", Status: "closed", ClosedReason: "done", ClosedAt: &closed})
	require.NoError(t, d.SaveFrictionIssueLink(t.Context(), frictiondb.FrictionIssueLink{
		Fingerprint: fp, KataInstanceUID: "instance", KataProjectUID: "project", IssueUID: is.UID,
		QualifiedID: "agentsview#" + is.ShortID, Source: frictiondb.FrictionIssueSourceManual, LinkedAt: closed,
	}))
	return is.UID
}

func TestFrictionJobFilesAutomaticallyOnTheHub(t *testing.T) {
	tests := []struct {
		name     string
		autoFile bool
		hub      bool
		// minSessions overrides the default of 2; the fixture's patterns
		// were each seen in one session.
		minSessions int
		filed       bool
	}{
		{name: "auto_file_on_hub", autoFile: true, hub: true, minSessions: 1, filed: true},
		{name: "single_session_patterns_wait_by_default", autoFile: true, hub: true},
		{name: "auto_file_off", hub: true, minSessions: 1},
		{name: "not_the_hub", autoFile: true, minSessions: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := katatest.New(t)
			fixed := time.Date(2026, 9, 16, 2, 30, 0, 0, time.UTC)
			runner := &review.Runner{Loc: time.UTC, Now: func() time.Time { return fixed }, BackfillDays: 7}
			te := setupWithServerOpts(t, []server.Option{
				server.WithFriction(runner, nil),
				server.WithKataConn(kata.NewConn(kata.Config{
					Enabled: true, Hub: tt.hub, Endpoint: s.Endpoint(), Project: katatest.DefaultProjectName,
				})),
			}, func(c *config.Config) {
				c.Friction.BackfillDays = 7
				c.Friction.Kata.AutoFile = tt.autoFile
				c.Friction.Kata.MinSessions = tt.minSessions
			})
			runner.Store = te.db
			const date = "2026-09-14"
			seedFrictionDigest(t, te.db, date)
			fp := frictionTestSnapshot(date).Signals[0].Fingerprint()

			linkedUID := seedClosedFrictionIssue(t, te.db, s, frictionTestSnapshot(date).Signals[1].Fingerprint())

			w := te.get(t, "/api/v1/version")
			assertStatus(t, w, http.StatusOK)
			version := decode[struct {
				FrictionAutoFile bool `json:"friction_auto_file"`
			}](t, w)
			assert.Equal(t, tt.autoFile && tt.hub, version.FrictionAutoFile, "the page learns whether a pause matters")

			require.NoError(t, review.Job(runner, nil).Run(t.Context()))
			got, ok := s.Issue(linkedUID)
			require.True(t, ok)
			if tt.autoFile && tt.hub {
				assert.Equal(t, "open", got.Status)
			} else {
				assert.Equal(t, "closed", got.Status)
			}
			if !tt.filed {
				assert.Nil(t, patternIssue(t, te, fp))
				assert.Empty(t, s.RequestsMatching(http.MethodPost, "/issues"))
				return
			}
			issue := patternIssue(t, te, fp)
			require.NotNil(t, issue, "the hourly job filed the recent pattern")
			assert.Equal(t, "created", issue.Source)
		})
	}
}

func TestFrictionJobDoesNotFileWhereLinksCannotBeSaved(t *testing.T) {
	t.Parallel()
	s := katatest.New(t)
	dir := tempDirWithRetryCleanup(t)
	cfg := config.Config{
		Host: "127.0.0.1", DataDir: dir, DBPath: filepath.Join(dir, "test.db"), WriteTimeout: 30 * time.Second,
	}
	cfg.Friction.BackfillDays = 7
	cfg.Friction.Kata.AutoFile = true
	cfg.Friction.Kata.MinSessions = 1
	database := dbtest.OpenTestDBAt(t, cfg.DBPath)
	seedFrictionDigest(t, database, "2026-09-14")
	fixed := time.Date(2026, 9, 16, 2, 30, 0, 0, time.UTC)
	runner := &review.Runner{Store: database, Loc: time.UTC, Now: func() time.Time { return fixed }, BackfillDays: 7}
	server.New(cfg, linksUnwritableStore{database}, nil,
		server.WithFriction(runner, nil),
		server.WithKataConn(kata.NewConn(kata.Config{
			Enabled: true, Hub: true, Endpoint: s.Endpoint(), Project: katatest.DefaultProjectName,
		})))

	require.NoError(t, review.Job(runner, nil).Run(t.Context()))
	assert.Empty(t, s.RequestsMatching(http.MethodPost, "/issues"), "no issue is created without a place for its link")
}

// The local daemon starts the friction job after the server exists and
// installs it with WithFriction then; automatic filing must still run.
func TestFrictionJobFilesWhenInstalledAfterTheServer(t *testing.T) {
	t.Parallel()
	s := katatest.New(t)
	fixed := time.Date(2026, 9, 16, 2, 30, 0, 0, time.UTC)
	runner := &review.Runner{Loc: time.UTC, Now: func() time.Time { return fixed }, BackfillDays: 7}
	te := setupWithServerOpts(t, []server.Option{
		server.WithKataConn(kata.NewConn(kata.Config{
			Enabled: true, Hub: true, Endpoint: s.Endpoint(), Project: katatest.DefaultProjectName,
		})),
	}, func(c *config.Config) {
		c.Friction.BackfillDays = 7
		c.Friction.Kata.AutoFile = true
		c.Friction.Kata.MinSessions = 1
	})
	runner.Store = te.db
	const date = "2026-09-14"
	seedFrictionDigest(t, te.db, date)
	server.WithFriction(runner, nil)(te.srv)

	require.NoError(t, review.Job(runner, nil).Run(t.Context()))
	require.NotNil(t, patternIssue(t, te, frictionTestSnapshot(date).Signals[0].Fingerprint()))
}

// Upgrading a v11 archive whose patterns contain secrets and then ingesting a
// late session for the same day must keep the original pattern fingerprints so
// recurring failures are not listed twice, already-filed patterns keep their
// links, unlinked patterns stay paused, and no raw or truncated secret survives
// in storage or API responses.
func TestV11UpgradeWithLateSessionPreservesFingerprintsAndFilingState(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	const (
		date = "2026-09-14"
		keyA = "AKIA" + "7QHWN2DKR4FYPLJM"
		keyB = "AKIA" + "9XKV3N8Q2M5RZZZZ"
	)
	errFiledText := "auth rejected for token=" + keyA + " on upload"
	errPausedText := strings.Repeat("x", 60) + " token=" + keyB + " on download"

	ks := katatest.New(t)
	fixed := time.Date(2026, 9, 16, 2, 30, 0, 0, time.UTC)
	runner := &review.Runner{Loc: time.UTC, Now: func() time.Time { return fixed }, BackfillDays: 7}
	conn := kata.NewConn(kata.Config{
		Enabled: true, Hub: true, Endpoint: ks.Endpoint(), Project: katatest.DefaultProjectName,
	})
	te := setupWithServerOpts(t, []server.Option{
		server.WithFriction(runner, nil),
		server.WithKataConn(conn),
	}, func(c *config.Config) {
		c.Friction.BackfillDays = 7
		c.Friction.Kata.AutoFile = true
		c.Friction.Kata.MinSessions = 1
	})
	runner.Store = te.db

	makeErrorMsgs := func(sid, ts string) []db.Message {
		return []db.Message{{
			SessionID: sid, Ordinal: 0, Role: "assistant", HasToolUse: true, Timestamp: ts,
			ToolCalls: []db.ToolCall{
				{
					SessionID: sid, CallIndex: 0, ToolName: "Bash", Category: "Bash",
					ResultEvents: []db.ToolResultEvent{{Status: "errored", Content: errFiledText}},
				},
				{
					SessionID: sid, CallIndex: 1, ToolName: "Bash", Category: "Bash",
					ResultEvents: []db.ToolResultEvent{{Status: "errored", Content: errPausedText}},
				},
			},
		}}
	}
	seedSessionWithTime := func(sid, started, ended string) []db.Message {
		dbtest.SeedSession(t, te.db, sid, "project-a")
		_, err := te.db.Writer().ExecContext(ctx,
			`UPDATE sessions SET started_at = ?, ended_at = ? WHERE id = ?`, started, ended, sid)
		require.NoError(t, err)
		msgs := makeErrorMsgs(sid, ended)
		require.NoError(t, te.db.InsertMessages(ctx, msgs))
		return msgs
	}

	// Step 1: Seed a pre-upgrade v11 archive (unmasked findings, v11 digest,
	// and v11 patterns) with one already-filed pattern and one unlinked pattern.
	s1Msgs := seedSessionWithTime("claude:s1", "2026-09-14T10:00:00Z", "2026-09-14T10:05:00Z")
	occurred1 := time.Date(2026, 9, 14, 10, 5, 0, 0, time.UTC)
	v11SigFiled := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:s1", SubjectKind: friction.SubjectSession,
		Detector: friction.DetectorError, ToolName: "Bash", Text: errFiledText,
		Ordinal: new(0), CallIndex: new(0), OccurredAt: occurred1, Seq: 0,
	}
	v11SigPaused := friction.Signal{
		Kind: friction.KindError, SubjectID: "claude:s1", SubjectKind: friction.SubjectSession,
		Detector: friction.DetectorError, ToolName: "Bash", Text: errPausedText,
		Ordinal: new(0), CallIndex: new(1), OccurredAt: occurred1, Seq: 1,
	}
	fpFiled := v11SigFiled.Fingerprint()
	fpPaused := v11SigPaused.Fingerprint()

	v11Findings := []db.FrictionFinding{
		{
			SessionID: "claude:s1", Kind: "error", Detector: "error", ToolName: "Bash",
			MessageOrdinal: new(0), CallIndex: new(0), Text: errFiledText,
			Title: v11SigFiled.Title(), Fingerprint: fpFiled, OccurredAt: &occurred1,
			Seq: 0, RulesVersion: "friction-v11",
		},
		{
			SessionID: "claude:s1", Kind: "error", Detector: "error", ToolName: "Bash",
			MessageOrdinal: new(0), CallIndex: new(1), Text: errPausedText,
			Title: v11SigPaused.Title(), Fingerprint: fpPaused, OccurredAt: &occurred1,
			Seq: 1, RulesVersion: "friction-v11",
		},
	}
	require.NoError(t, te.db.UpdateSessionSignals(ctx, "claude:s1", db.SessionSignalUpdate{
		Friction: &db.SessionFrictionUpdate{
			RulesVersion: "friction-v11",
			Hash:         db.FrictionHash(v11Findings, "friction-v11"),
			Findings:     v11Findings,
		},
	}))
	v11Snap := review.Snapshot{
		Timezone: "UTC", RulesVersion: "friction-v11",
		Date: date, SessionsScanned: 1, Signals: []friction.Signal{v11SigFiled, v11SigPaused},
	}
	v11SnapJSON, err := review.EncodeSnapshot(v11Snap)
	require.NoError(t, err)
	require.NoError(t, te.db.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: date, Timezone: "UTC", RulesVersion: "friction-v11",
		BuiltAt: time.Date(2026, 9, 15, 1, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: v11SnapJSON, SummaryJSON: friction.RenderSummaryJSON(v11Snap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(v11Snap.DigestSnapshot), MarkdownSHA256: "v11-sha", RunID: "v11-run",
	}, []frictiondb.FrictionDigestSubject{{
		SubjectID: "claude:s1", Date: date, SubjectKind: friction.SubjectSession,
	}}, []frictiondb.FrictionPatternUpdate{
		{Fingerprint: fpFiled, Kind: "error", Title: v11SigFiled.Title(), Date: date, SubjectID: "claude:s1", Ordinal: new(0), Occurrences: 1},
		{Fingerprint: fpPaused, Kind: "error", Title: v11SigPaused.Title(), Date: date, SubjectID: "claude:s1", Ordinal: new(0), Occurrences: 1},
	}))

	// Simulate pre-upgrade v11 filing state: one pattern was filed and linked,
	// and a second was filed and then unlinked (paused). Under friction-v13,
	// filer.File refuses pre-v13 error digests until they are rebuilt, so seed
	// the existing Kata issues and links directly.
	filer := &filing.Filer{Kata: conn, Store: te.db, Now: func() time.Time { return fixed }}
	seedPreUpgradeIssue := func(fp, title string) string {
		t.Helper()
		res, err := conn.CreateIssue(ctx, "pre-upgrade-"+fp, kata.CreateIssue{
			Title:    title,
			Body:     "pre-upgrade v11 issue",
			Metadata: map[string]any{filing.MetadataFingerprint: fp},
		})
		require.NoError(t, err)
		require.False(t, res.Reused)
		return res.Issue.QualifiedID
	}
	filedRef := seedPreUpgradeIssue(fpFiled, v11SigFiled.Title())
	filedLink, err := filer.Link(ctx, fpFiled, filedRef)
	require.NoError(t, err)
	pausedRef := seedPreUpgradeIssue(fpPaused, v11SigPaused.Title())
	_, err = filer.Link(ctx, fpPaused, pausedRef)
	require.NoError(t, err)
	require.NoError(t, filer.Unlink(ctx, fpPaused))
	createsBeforeUpgrade := len(ks.RequestsMatching(http.MethodPost, "/issues"))
	require.Equal(t, 2, createsBeforeUpgrade)

	// Step 2: Upgrade to v12 (backfill claude:s1) and ingest a late session on
	// the same date repeating both failures, then run scheduled catch-up + filing.
	computeAndSaveV12 := func(sid string, msgs []db.Message) {
		sess, err := te.db.GetSession(ctx, sid)
		require.NoError(t, err)
		require.NotNil(t, sess)
		u, err := ingest.ComputeSessionFriction(*sess, msgs, nil, ingest.FrictionOptions{})
		require.NoError(t, err)
		require.NoError(t, te.db.UpdateSessionSignals(ctx, sid, db.SessionSignalUpdate{Friction: &u}))
	}
	computeAndSaveV12("claude:s1", s1Msgs)
	s2Msgs := seedSessionWithTime("claude:s2", "2026-09-14T22:00:00Z", "2026-09-14T22:05:00Z")
	computeAndSaveV12("claude:s2", s2Msgs)

	require.NoError(t, review.Job(runner, nil).Run(ctx))

	// Step 3: Verify no duplicate patterns, no duplicate filing, working Preview,
	// and no leaked secrets in storage or API output.
	patterns, _, err := te.db.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Limit: 100})
	require.NoError(t, err)
	require.Len(t, patterns, 2, "upgraded patterns must not be duplicated")

	byFP := map[string]frictiondb.FrictionPattern{}
	for _, p := range patterns {
		byFP[p.Fingerprint] = p
	}
	require.Contains(t, byFP, fpFiled)
	require.Contains(t, byFP, fpPaused)

	gotFiled := byFP[fpFiled]
	assert.Equal(t, 2, gotFiled.OccurrenceCount)
	assert.Equal(t, 2, gotFiled.SessionCount)
	require.NotNil(t, gotFiled.Issue, "already-filed pattern must keep its Kata link")
	assert.Equal(t, filedLink.IssueUID, gotFiled.Issue.IssueUID)

	gotPaused := byFP[fpPaused]
	assert.Equal(t, 2, gotPaused.OccurrenceCount)
	assert.Equal(t, 2, gotPaused.SessionCount)
	assert.Nil(t, gotPaused.Issue, "unlinked pattern must stay unlinked")
	require.NotNil(t, gotPaused.Filing)
	assert.Equal(t, frictiondb.FrictionFilingPaused, gotPaused.Filing.State)

	assert.Len(t, ks.RequestsMatching(http.MethodPost, "/issues"), createsBeforeUpgrade,
		"automatic filing must not create duplicate Kata issues for filed or paused patterns")

	for _, fp := range []string{fpFiled, fpPaused} {
		req, err := filer.Preview(ctx, fp)
		require.NoError(t, err, "preview must still find %s in rebuilt digest", fp)
		assert.Equal(t, fp, req.Metadata[filing.MetadataFingerprint])
		for _, leak := range []string{keyA, keyB, keyA[:8], keyB[:8]} {
			assert.NotContains(t, req.Title, leak)
			assert.NotContains(t, req.Body, leak)
		}
	}

	// Check both API endpoints and persisted storage hold no raw or truncated keys.
	for _, path := range []string{"patterns", "findings", "digests/" + date, "digests/" + date + "/md"} {
		w := te.get(t, "/api/v1/friction/"+path)
		assertStatus(t, w, http.StatusOK)
		for _, leak := range []string{keyA, keyB, keyA[:8], keyB[:8]} {
			assert.NotContains(t, w.Body.String(), leak, "route %s leaked secret", path)
		}
	}
	rebuilt, err := te.db.GetFrictionDigest(ctx, date)
	require.NoError(t, err)
	require.NotNil(t, rebuilt)
	assert.Equal(t, 2, rebuilt.Revision)
	for _, leak := range []string{keyA, keyB, keyA[:8], keyB[:8]} {
		assert.NotContains(t, string(rebuilt.SnapshotJSON), leak, "rebuilt snapshot leaked secret")
		assert.NotContains(t, string(rebuilt.Markdown), leak, "rebuilt markdown leaked secret")
		assert.NotContains(t, gotFiled.Title, leak, "stored filed pattern title leaked secret")
		assert.NotContains(t, gotPaused.Title, leak, "stored paused pattern title leaked secret")
	}
	var storedTexts int
	err = te.db.Reader().QueryRowContext(ctx,
		`SELECT count(*) FROM friction_findings WHERE text LIKE ? OR title LIKE ? OR text LIKE ? OR title LIKE ?`,
		"%"+keyA[:8]+"%", "%"+keyA[:8]+"%", "%"+keyB[:8]+"%", "%"+keyB[:8]+"%").Scan(&storedTexts)
	require.NoError(t, err)
	assert.Zero(t, storedTexts, "persisted friction_findings must not store raw or truncated secrets")
}
