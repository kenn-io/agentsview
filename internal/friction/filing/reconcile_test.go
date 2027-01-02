package filing_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/friction/filing"
	"go.kenn.io/agentsview/internal/kata"
	"go.kenn.io/agentsview/internal/kata/katatest"
)

var allKinds = filing.Policy{Kinds: friction.FileableKinds, Since: digestDate}

// clock lets a test move the filer's time forward between passes.
type clock struct{ now time.Time }

func (c *clock) advance(d time.Duration) { c.now = c.now.Add(d) }

func withClock(f *filing.Filer) *clock {
	c := &clock{now: f.Now()}
	f.Now = func() time.Time { return c.now }
	return c
}

// issueRequests counts issue lookups and creates, leaving out readiness probes.
func issueRequests(s *katatest.Server) int {
	return len(s.RequestsMatching(http.MethodGet, "/issues")) + len(s.RequestsMatching(http.MethodPost, "/issues"))
}

func TestReconcileFilesEachRecentPatternOfAnEnabledKind(t *testing.T) {
	tests := []struct {
		name   string
		policy filing.Policy
		filed  []friction.Signal
	}{
		{name: "all_fileable_kinds", policy: allKinds, filed: []friction.Signal{correction, diagnostic}},
		{
			name:   "chosen_kinds_only",
			policy: filing.Policy{Kinds: []friction.Kind{friction.KindCorrection}, Since: digestDate},
			filed:  []friction.Signal{correction},
		},
		{name: "older_than_the_window", policy: filing.Policy{Kinds: friction.FileableKinds, Since: "2026-09-15"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := katatest.New(t)
			f, d := newFiler(t, s, katatest.DefaultProjectName, correction, diagnostic, frustration)

			rep, err := f.Reconcile(t.Context(), tt.policy)
			require.NoError(t, err)
			assert.Equal(t, filing.ReconcileReport{Created: len(tt.filed)}, rep)
			for _, sig := range tt.filed {
				assert.NotNil(t, patternRow(t, d, sig.Fingerprint()).Issue, "%s is linked", sig.Kind)
			}
			assert.Nil(t, patternRow(t, d, frustration.Fingerprint()).Issue, "frustration is never filed")

			rep, err = f.Reconcile(t.Context(), tt.policy)
			require.NoError(t, err)
			assert.Zero(t, rep, "a linked pattern is not filed again")
			assert.Len(t, s.RequestsMatching(http.MethodPost, "/issues"), len(tt.filed))
		})
	}
}

func TestReconcileRetriesWithGrowingDelays(t *testing.T) {
	s := katatest.New(t)
	f, d := newFiler(t, s, katatest.DefaultProjectName, correction)
	c := withClock(f)
	fp := correction.Fingerprint()
	start := c.now
	for range 2 {
		s.Fail(http.MethodPost, "/issues", katatest.Fault{Status: 503, Code: "unavailable"})
	}

	rep, err := f.Reconcile(t.Context(), allKinds)
	require.NoError(t, err)
	assert.Equal(t, filing.ReconcileReport{Retry: 1}, rep)
	st := patternRow(t, d, fp).Filing
	require.NotNil(t, st)
	assert.Equal(t, frictiondb.FrictionFilingRetry, st.State)
	assert.Equal(t, 1, st.Attempts)
	assert.Contains(t, st.LastError, "503")
	assert.Equal(t, start.Add(time.Hour), st.NextAttemptAt.UTC())

	c.advance(30 * time.Minute)
	rep, err = f.Reconcile(t.Context(), allKinds)
	require.NoError(t, err)
	assert.Zero(t, rep, "a pattern waits until its next attempt")
	assert.Len(t, s.RequestsMatching(http.MethodPost, "/issues"), 1)

	c.advance(30 * time.Minute)
	_, err = f.Reconcile(t.Context(), allKinds)
	require.NoError(t, err)
	st = patternRow(t, d, fp).Filing
	require.NotNil(t, st)
	assert.Equal(t, 2, st.Attempts)
	assert.Equal(t, start, st.FirstFailedAt.UTC())
	assert.Equal(t, c.now.Add(2*time.Hour), st.NextAttemptAt.UTC(), "the delay doubles")

	c.advance(2 * time.Hour)
	rep, err = f.Reconcile(t.Context(), allKinds)
	require.NoError(t, err)
	assert.Equal(t, filing.ReconcileReport{Created: 1}, rep)
	row := patternRow(t, d, fp)
	assert.NotNil(t, row.Issue)
	assert.Nil(t, row.Filing, "linking clears the filing state")
}

func TestReconcileStopsRetryingAfterTwoWeeks(t *testing.T) {
	s := katatest.New(t)
	f, d := newFiler(t, s, katatest.DefaultProjectName, correction)
	fp := correction.Fingerprint()
	now := f.Now()
	first, next := now.Add(-15*24*time.Hour), now.Add(-time.Minute)
	require.NoError(t, d.SaveFrictionFilingState(t.Context(), frictiondb.FrictionFilingState{
		Fingerprint: fp, State: frictiondb.FrictionFilingRetry, Attempts: 20,
		FirstFailedAt: &first, NextAttemptAt: &next, UpdatedAt: next,
	}))
	s.Fail(http.MethodPost, "/issues", katatest.Fault{Status: 503, Code: "unavailable", Message: "still down"})

	rep, err := f.Reconcile(t.Context(), allKinds)
	require.NoError(t, err)
	assert.Equal(t, filing.ReconcileReport{NeedsPerson: 1}, rep)
	st := patternRow(t, d, fp).Filing
	require.NotNil(t, st)
	assert.Equal(t, frictiondb.FrictionFilingNeedsPerson, st.State)
	assert.Equal(t, 21, st.Attempts)
	assert.Contains(t, st.LastError, "stopped retrying after 14 days")
	assert.Nil(t, st.NextAttemptAt)
}

func TestReconcileLeavesUnfixableFailuresToAPerson(t *testing.T) {
	tests := []struct {
		name  string
		setup func(s *katatest.Server)
	}{
		{
			name: "several_candidate_issues",
			setup: func(s *katatest.Server) {
				for range 2 {
					s.AddIssue(katatest.Issue{Title: "dup", Status: "open", Metadata: map[string]any{
						filing.MetadataFingerprint: correction.Fingerprint(),
					}})
				}
			},
		},
		{
			name: "kata_rejects_the_request",
			setup: func(s *katatest.Server) {
				s.Fail(http.MethodPost, "/issues", katatest.Fault{Status: 422, Code: "validation", Message: "title too long"})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := katatest.New(t)
			f, d := newFiler(t, s, katatest.DefaultProjectName, correction)
			c := withClock(f)
			fp := correction.Fingerprint()
			tt.setup(s)

			rep, err := f.Reconcile(t.Context(), allKinds)
			require.NoError(t, err)
			assert.Equal(t, filing.ReconcileReport{NeedsPerson: 1}, rep)
			st := patternRow(t, d, fp).Filing
			require.NotNil(t, st)
			assert.Equal(t, frictiondb.FrictionFilingNeedsPerson, st.State)
			assert.NotEmpty(t, st.LastError)

			before := issueRequests(s)
			c.advance(48 * time.Hour)
			rep, err = f.Reconcile(t.Context(), allKinds)
			require.NoError(t, err)
			assert.Zero(t, rep)
			assert.Equal(t, before, issueRequests(s), "the pattern waits for a person")

			mine := s.AddIssue(katatest.Issue{Title: "picked by hand", Status: "open"})
			_, err = f.Link(t.Context(), fp, mine.UID)
			require.NoError(t, err)
			assert.Nil(t, patternRow(t, d, fp).Filing, "a manual link settles the pattern")
		})
	}
}

func TestReconcileSkipsAPatternAPersonUnlinked(t *testing.T) {
	s := katatest.New(t)
	f, d := newFiler(t, s, katatest.DefaultProjectName, correction)
	fp := correction.Fingerprint()
	_, err := f.File(t.Context(), fp)
	require.NoError(t, err)
	require.NoError(t, f.Unlink(t.Context(), fp))
	st := patternRow(t, d, fp).Filing
	require.NotNil(t, st)
	assert.Equal(t, frictiondb.FrictionFilingPaused, st.State)

	rep, err := f.Reconcile(t.Context(), allKinds)
	require.NoError(t, err)
	assert.Zero(t, rep)
	assert.Nil(t, patternRow(t, d, fp).Issue, "automatic filing does not undo an unlink")

	_, err = f.File(t.Context(), fp)
	require.NoError(t, err)
	row := patternRow(t, d, fp)
	assert.NotNil(t, row.Issue)
	assert.Nil(t, row.Filing, "filing by hand resumes the pattern")
}

func TestReconcileWaitsWhileKataIsNotReady(t *testing.T) {
	s := katatest.New(t)
	f, d := newFiler(t, s, "no-such-project", correction)

	rep, err := f.Reconcile(t.Context(), allKinds)
	require.NoError(t, err)
	assert.Zero(t, rep)
	assert.Nil(t, patternRow(t, d, correction.Fingerprint()).Filing, "an outage costs no attempts")
	assert.Empty(t, s.RequestsMatching(http.MethodPost, "/issues"))
}

func TestReconcileRetriesPatternsOlderThanTheWindow(t *testing.T) {
	s := katatest.New(t)
	f, d := newFiler(t, s, katatest.DefaultProjectName, correction)
	fp := correction.Fingerprint()
	now := f.Now()
	first, next := now.Add(-3*24*time.Hour), now.Add(-time.Minute)
	require.NoError(t, d.SaveFrictionFilingState(t.Context(), frictiondb.FrictionFilingState{
		Fingerprint: fp, State: frictiondb.FrictionFilingRetry, Attempts: 3,
		FirstFailedAt: &first, NextAttemptAt: &next, UpdatedAt: next,
	}))
	// The pattern was last seen before the window that finds new patterns.
	policy := filing.Policy{Kinds: friction.FileableKinds, Since: "2026-09-15"}

	rep, err := f.Reconcile(t.Context(), policy)
	require.NoError(t, err)
	assert.Equal(t, filing.ReconcileReport{Created: 1}, rep)
	assert.NotNil(t, patternRow(t, d, fp).Issue)
}

// unlinkDuringCreate is Kata that, while the create request is in flight,
// lets a person link the pattern and unlink it again, then answers fail.
type unlinkDuringCreate struct {
	filing.Kata
	store       *archivedb.DB
	fingerprint string
	fail        error
}

func (k unlinkDuringCreate) CreateIssue(ctx context.Context, key string, req kata.CreateIssue) (kata.CreateResult, error) {
	manual := frictiondb.FrictionIssueLink{
		Fingerprint: k.fingerprint, KataInstanceUID: "i", KataProjectUID: "p", IssueUID: "manual",
		QualifiedID: "agentsview#m001", Source: frictiondb.FrictionIssueSourceManual, LinkedAt: time.Now(),
	}
	if err := k.store.SaveFrictionIssueLink(ctx, manual); err != nil {
		return kata.CreateResult{}, err
	}
	if _, err := k.store.DeleteFrictionIssueLink(ctx, k.fingerprint); err != nil {
		return kata.CreateResult{}, err
	}
	if k.fail != nil {
		return kata.CreateResult{}, k.fail
	}
	return k.Kata.CreateIssue(ctx, key, req)
}

func TestReconcileKeepsAPauseAPersonSetMeanwhile(t *testing.T) {
	for _, tt := range []struct {
		name string
		fail error
	}{
		{name: "filing_succeeds"},
		{name: "filing_fails", fail: errors.New("kata: HTTP 503")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := katatest.New(t)
			f, d := newFiler(t, s, katatest.DefaultProjectName, correction)
			fp := correction.Fingerprint()
			f.Kata = unlinkDuringCreate{Kata: f.Kata, store: d, fingerprint: fp, fail: tt.fail}

			_, err := f.Reconcile(t.Context(), allKinds)
			require.NoError(t, err)
			row := patternRow(t, d, fp)
			assert.Nil(t, row.Issue, "the automatic result does not undo the unlink")
			require.NotNil(t, row.Filing)
			assert.Equal(t, frictiondb.FrictionFilingPaused, row.Filing.State)
		})
	}
}

func TestReconcileRetriesEveryPageOfOldRetries(t *testing.T) {
	n := frictiondb.MaxFrictionListLimit + 5
	sigs := make([]friction.Signal, n)
	for i := range sigs {
		sigs[i] = correction
		sigs[i].SubjectID = fmt.Sprintf("claude:s%d", i)
	}
	s := katatest.New(t)
	f, d := newFiler(t, s, katatest.DefaultProjectName, sigs...)
	now := f.Now()
	first, next := now.Add(-24*time.Hour), now.Add(-time.Minute)
	for _, sig := range sigs {
		require.NoError(t, d.SaveFrictionFilingState(t.Context(), frictiondb.FrictionFilingState{
			Fingerprint: sig.Fingerprint(), State: frictiondb.FrictionFilingRetry, Attempts: 1,
			FirstFailedAt: &first, NextAttemptAt: &next, UpdatedAt: next,
		}))
	}

	// Filing each one takes it out of the retry state while the pass reads.
	rep, err := f.Reconcile(t.Context(), filing.Policy{Kinds: friction.FileableKinds, Since: "2026-09-15"})
	require.NoError(t, err)
	assert.Equal(t, filing.ReconcileReport{Created: n}, rep)
}

// pauseOtherDuringCreate is Kata that, during the pass's first create,
// lets a person link and unlink another pattern still waiting its turn.
type pauseOtherDuringCreate struct {
	filing.Kata
	store  *archivedb.DB
	others []string
	done   *bool
}

func (k pauseOtherDuringCreate) CreateIssue(ctx context.Context, key string, req kata.CreateIssue) (kata.CreateResult, error) {
	if !*k.done {
		*k.done = true
		for _, fp := range k.others {
			if fp == req.Metadata[filing.MetadataFingerprint] {
				continue
			}
			manual := frictiondb.FrictionIssueLink{
				Fingerprint: fp, KataInstanceUID: "i", KataProjectUID: "p", IssueUID: "manual",
				QualifiedID: "agentsview#m001", Source: frictiondb.FrictionIssueSourceManual, LinkedAt: time.Now(),
			}
			if err := k.store.SaveFrictionIssueLink(ctx, manual); err != nil {
				return kata.CreateResult{}, err
			}
			if _, err := k.store.DeleteFrictionIssueLink(ctx, fp); err != nil {
				return kata.CreateResult{}, err
			}
		}
	}
	return k.Kata.CreateIssue(ctx, key, req)
}

func TestReconcileSkipsAQueuedPatternPausedMeanwhile(t *testing.T) {
	// Two patterns of one kind are chosen together, before either is filed.
	other := correction
	other.SubjectID = "claude:s2"
	s := katatest.New(t)
	f, d := newFiler(t, s, katatest.DefaultProjectName, correction, other)
	done := false
	f.Kata = pauseOtherDuringCreate{
		Kata: f.Kata, store: d, done: &done,
		others: []string{correction.Fingerprint(), other.Fingerprint()},
	}

	rep, err := f.Reconcile(t.Context(), allKinds)
	require.NoError(t, err)
	assert.Equal(t, filing.ReconcileReport{Created: 1}, rep)
	assert.Len(t, s.RequestsMatching(http.MethodPost, "/issues"), 1, "no issue is created for the paused pattern")
}

// toolError is an error signal; error fingerprints span sessions.
func toolError(text, subject string) friction.Signal {
	return friction.Signal{
		Kind: friction.KindError, SubjectID: subject, SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: text, Ordinal: new(4),
	}
}

func TestReconcileFilesOnlyPatternsSeenInEnoughSessions(t *testing.T) {
	recurring := toolError("go: cannot find main module", "claude:s1")
	again := toolError("go: cannot find main module", "claude:s2")
	once := toolError("permission denied", "claude:s1")
	s := katatest.New(t)
	f, d := newFiler(t, s, katatest.DefaultProjectName, recurring, again, once)
	require.Equal(t, 2, patternRow(t, d, recurring.Fingerprint()).SessionCount)

	rep, err := f.Reconcile(t.Context(), filing.Policy{Kinds: friction.FileableKinds, Since: digestDate, MinSessions: 2})
	require.NoError(t, err)
	assert.Equal(t, filing.ReconcileReport{Created: 1}, rep)
	assert.NotNil(t, patternRow(t, d, recurring.Fingerprint()).Issue)
	assert.Nil(t, patternRow(t, d, once.Fingerprint()).Issue, "a one-session pattern waits for a person")
}

type rebuildDuringCreate struct {
	filing.Kata
	rebuild func()
}

func (k *rebuildDuringCreate) CreateIssue(ctx context.Context, key string, req kata.CreateIssue) (kata.CreateResult, error) {
	if k.rebuild != nil {
		k.rebuild()
		k.rebuild = nil
	}
	return k.Kata.CreateIssue(ctx, key, req)
}

func TestReconcileUsesRebuiltDigest(t *testing.T) {
	const yesterday = "2026-09-13"
	for _, tc := range []struct {
		name      string
		firstDate string
	}{
		{"waiting pattern moves onto the cached day", yesterday},
		{"waiting pattern recurs on the cached day", digestDate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			early := toolError("build failed", "claude:early")
			late := toolError("build failed", "claude:late")
			signals := []friction.Signal{correction}
			if tc.firstDate == digestDate {
				signals = append(signals, early)
			}
			s := katatest.New(t)
			f, d := newFiler(t, s, katatest.DefaultProjectName, signals...)
			if tc.firstDate == yesterday {
				seedDigestRevision(t, d, yesterday, 1, early)
			}
			f.Kata = &rebuildDuringCreate{Kata: f.Kata, rebuild: func() {
				seedDigestRevision(t, d, digestDate, 2, append(signals, late)...)
			}}

			rep, err := f.Reconcile(t.Context(), filing.Policy{
				Kinds: []friction.Kind{friction.KindCorrection, friction.KindError}, Since: yesterday,
			})
			require.NoError(t, err)
			require.Equal(t, filing.ReconcileReport{Created: 2}, rep)
			link := patternIssue(t, d, early.Fingerprint())
			require.NotNil(t, link)
			assert.Contains(t, mustIssue(t, s, link.IssueUID).Body, "/sessions/claude/late?msg=4")
		})
	}
}

func TestReconcileCapsNewFilingsPerPassMostFrequentFirst(t *testing.T) {
	// Three recurring errors seen in 3, 2 and 2 sessions, and a recurring error
	// already waiting to retry.
	var sigs []friction.Signal
	for i, sessions := range []int{3, 2, 2} {
		for j := range sessions {
			sigs = append(sigs, toolError(fmt.Sprintf("failure %d", i), fmt.Sprintf("claude:s%d", j)))
		}
	}
	retrying := toolError("retrying failure", "claude:r0")
	sigs = append(sigs, retrying, toolError("retrying failure", "claude:r1"))
	s := katatest.New(t)
	f, d := newFiler(t, s, katatest.DefaultProjectName, sigs...)
	now := f.Now()
	next := now.Add(-time.Minute)
	require.NoError(t, d.SaveFrictionFilingState(t.Context(), frictiondb.FrictionFilingState{
		Fingerprint: retrying.Fingerprint(), State: frictiondb.FrictionFilingRetry, Attempts: 1,
		FirstFailedAt: &next, NextAttemptAt: &next, UpdatedAt: next,
	}))

	rep, err := f.Reconcile(t.Context(), filing.Policy{
		Kinds: friction.FileableKinds, Since: digestDate, MinSessions: 2, MaxNew: 1,
	})
	require.NoError(t, err)
	assert.Equal(t, filing.ReconcileReport{Created: 2}, rep, "the retry plus one new pattern")
	assert.NotNil(t, patternRow(t, d, retrying.Fingerprint()).Issue, "a retry does not count against the cap")
	assert.NotNil(t, patternRow(t, d, toolError("failure 0", "claude:s0").Fingerprint()).Issue, "the most frequent goes first")
	assert.Nil(t, patternRow(t, d, toolError("failure 1", "claude:s0").Fingerprint()).Issue)

	rep, err = f.Reconcile(t.Context(), filing.Policy{
		Kinds: friction.FileableKinds, Since: digestDate, MinSessions: 2, MaxNew: 1,
	})
	require.NoError(t, err)
	assert.Equal(t, filing.ReconcileReport{Created: 1}, rep, "the next pass takes the next one")
}

func TestReconcileDoesNotFileReplacedTranscriptCorrection(t *testing.T) {
	ctx := t.Context()
	s := katatest.New(t)
	d := dbtest.OpenTestDB(t)

	const sid = "chatgpt:replace-filer"
	const secretText = "DELETED-REPLACEMENT-CORRECTION-TEXT"
	require.NoError(t, d.UpsertSession(ctx, db.Session{
		ID: sid, Project: "proj", Machine: "machine-a", Agent: "chatgpt",
		StartedAt: new("2026-09-14T10:00:00Z"), EndedAt: new("2026-09-14T11:00:00Z"),
		MessageCount: 2,
	}))
	require.NoError(t, d.InsertMessages(ctx, []db.Message{
		{SessionID: sid, Ordinal: 0, Role: "user", Content: secretText, Timestamp: "2026-09-14T10:00:00Z"},
		{SessionID: sid, Ordinal: 1, Role: "assistant", Content: "fixed", Timestamp: "2026-09-14T10:01:00Z"},
	}))
	sig := friction.Signal{
		Kind: friction.KindCorrection, SubjectID: sid, SubjectKind: friction.SubjectSession,
		Detector: "correction.coding", Ordinal: new(0), Text: secretText,
	}
	snap := friction.StoredSnapshot{
		Date: digestDate, Timezone: "UTC", RulesVersion: friction.RulesVersion,
		SessionsScanned: 1, Signals: []friction.Signal{sig},
		Counted: []friction.PatternSubject{{Fingerprint: sig.Fingerprint(), SubjectID: sid}},
	}
	snapJSON, err := friction.EncodeStoredSnapshot(snap)
	require.NoError(t, err)
	require.NoError(t, d.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: digestDate, Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 15, 1, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(snap.DigestSnapshot), MarkdownSHA256: "sha-replace", RunID: "run-replace",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: sid, Date: digestDate, SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{{
		Fingerprint: sig.Fingerprint(), Kind: "correction", Title: sig.Title(),
		Date: digestDate, SubjectID: sid, Ordinal: sig.Ordinal, Occurrences: 1,
	}}))

	copyID, err := d.ReplaceSessionKeepingTrashedCopy(ctx, db.SessionBatchWrite{
		Session: db.Session{
			ID: sid, Project: "proj", Machine: "machine-a", Agent: "chatgpt",
			StartedAt: new("2026-09-14T10:00:00Z"), EndedAt: new("2026-09-14T11:00:00Z"),
			MessageCount: 2,
		},
		Messages: []db.Message{
			{SessionID: sid, Ordinal: 0, Role: "user", Content: "benign question", Timestamp: "2026-09-14T10:00:00Z"},
			{SessionID: sid, Ordinal: 1, Role: "assistant", Content: "benign answer", Timestamp: "2026-09-14T10:01:00Z"},
		},
	})
	require.NoError(t, err)
	require.NotEmpty(t, copyID)
	deleted, err := d.DeleteSessionIfTrashed(ctx, copyID)
	require.NoError(t, err)
	assert.EqualValues(t, 1, deleted)

	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: s.Endpoint(), Project: katatest.DefaultProjectName})
	f := &filing.Filer{
		Kata: conn, Store: d, PublicURL: "https://av.example.test/base",
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}
	rep, err := f.Reconcile(ctx, allKinds)
	require.NoError(t, err)
	assert.Zero(t, rep)
	assert.Empty(t, s.RequestsMatching(http.MethodPost, "/issues"), "deleted replacement transcript must never be filed")
}

func TestReconcileRespectsMinSessionsAfterLegacyDigestUpgradeCleanup(t *testing.T) {
	for _, tc := range []struct {
		name              string
		membershipDropped bool
	}{
		{name: "membership_present", membershipDropped: false},
		{name: "membership_dropped", membershipDropped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s := katatest.New(t)
			d := dbtest.OpenTestDB(t)
			dbPath := d.Path()

			sig1 := toolError("legacy threshold failure", "claude:legacy-d1")
			sig2 := toolError("legacy threshold failure", "claude:legacy-d2")
			fp := sig1.Fingerprint()

			for _, item := range []struct {
				sid, date string
				sig       friction.Signal
			}{
				{"claude:legacy-d1", "2026-09-13", sig1},
				{"claude:legacy-d2", "2026-09-14", sig2},
			} {
				require.NoError(t, d.UpsertSession(ctx, db.Session{
					ID: item.sid, Project: "proj", Machine: "machine-a", Agent: "claude",
					StartedAt: new(item.date + "T10:00:00Z"), EndedAt: new(item.date + "T11:00:00Z"),
					MessageCount: 2,
				}))
				_, err := d.Writer().Exec(ctx, `
					INSERT INTO friction_findings (session_id, kind, detector, message_ordinal, tool_name, label, text, evidence, title, fingerprint, seq, rules_version)
					VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?)`,
					item.sid, string(item.sig.Kind), item.sig.Detector, item.sig.Ordinal, item.sig.ToolName, item.sig.Label, item.sig.Text, item.sig.Evidence, item.sig.Title(), fp, friction.RulesVersion)
				require.NoError(t, err)
				snap := friction.StoredSnapshot{
					Date: item.date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
					SessionsScanned: 1, Signals: []friction.Signal{item.sig},
					Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: item.sid}},
				}
				snapJSON, err := friction.EncodeStoredSnapshot(snap)
				require.NoError(t, err)
				require.NoError(t, d.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
					Date: item.date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
					BuiltAt: time.Date(2026, 9, 15, 1, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
					SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
					Markdown: friction.RenderMarkdown(snap.DigestSnapshot), MarkdownSHA256: "sha-" + item.date, RunID: "run-" + item.date,
				}, []frictiondb.FrictionDigestSubject{
					{SubjectID: item.sid, Date: item.date, SubjectKind: friction.SubjectSession},
				}, []frictiondb.FrictionPatternUpdate{{
					Fingerprint: fp, Kind: "error", Title: item.sig.Title(),
					Date: item.date, SubjectID: item.sid, Ordinal: item.sig.Ordinal, Occurrences: 1,
				}}))
			}

			const legacySnap = `{"date":"2026-09-13","timezone":"UTC","rules_version":"friction-v12","sessions_scanned":0}`
			_, err := d.Writer().Exec(ctx,
				`UPDATE friction_digests SET snapshot_json = ?, sessions_scanned = 0 WHERE date = '2026-09-13'`,
				legacySnap)
			require.NoError(t, err)

			var store *archivedb.DB
			if tc.membershipDropped {
				_, err = d.Writer().Exec(ctx, `UPDATE sessions SET deleted_at = '2026-09-15T00:00:00Z' WHERE id = 'claude:legacy-d1'`)
				require.NoError(t, err)
				_, err = d.Writer().Exec(ctx, `DELETE FROM friction_digest_sessions WHERE date = '2026-09-13' AND subject_id = 'claude:legacy-d1'`)
				require.NoError(t, err)
				require.NoError(t, d.Close())

				reopened, err := archivedb.Wrap(db.Open(ctx, dbPath))
				require.NoError(t, err)
				t.Cleanup(func() { _ = reopened.Close() })
				store = reopened
			} else {
				_, err = d.SoftDeleteSessions(ctx, []string{"claude:legacy-d1"})
				require.NoError(t, err)
				store = d
			}

			row := patternRow(t, store, fp)
			assert.Equal(t, 1, row.SessionCount)

			conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: s.Endpoint(), Project: katatest.DefaultProjectName})
			f := &filing.Filer{
				Kata: conn, Store: store, PublicURL: "https://av.example.test/base",
				Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
			}
			rep, err := f.Reconcile(ctx, filing.Policy{
				Kinds: friction.FileableKinds, Since: "2026-09-13", MinSessions: 2,
			})
			require.NoError(t, err)
			assert.Zero(t, rep, "pattern with only 1 live session must stay below MinSessions=2")
			assert.Empty(t, s.RequestsMatching(http.MethodPost, "/issues"))
		})
	}
}
