package review

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/friction"
)

func TestRunnerRunReviewsUnreviewedSessions(t *testing.T) {
	now := time.Date(2026, 9, 16, 2, 30, 0, 0, time.UTC)
	setup := func(t *testing.T, days map[string]string) (*db.DB, *Runner) {
		t.Helper()
		d := dbtest.OpenTestDB(t)
		for id, date := range days {
			ended := date + "T12:00:00Z"
			dbtest.SeedSession(t, d, id, "proj", func(s *db.Session) { s.EndedAt = &ended })
		}
		return d, &Runner{Store: d, Loc: time.UTC, Now: func() time.Time { return now }, BackfillDays: 7}
	}
	stamp := func(t *testing.T, d *db.DB, id, rules string) {
		t.Helper()
		require.NoError(t, d.UpdateSessionSignals(t.Context(), id, db.SessionSignalUpdate{
			Friction: &db.SessionFrictionUpdate{RulesVersion: rules, Hash: "h-" + rules},
		}))
	}
	reviewer := func(t *testing.T, d *db.DB, reviewed *[]string) func(context.Context, string) error {
		t.Helper()
		return func(_ context.Context, id string) error {
			*reviewed = append(*reviewed, id)
			stamp(t, d, id, friction.RulesVersion)
			return nil
		}
	}
	rulesOf := func(t *testing.T, d *db.DB, id string) string {
		t.Helper()
		s, err := d.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, s)
		return s.FrictionRulesVersion
	}
	scanned := func(reports []Report) map[string]int {
		out := map[string]int{}
		for _, r := range reports {
			if r.Written {
				out[r.Date] = r.Snapshot.SessionsScanned
			}
		}
		return out
	}

	t.Run("catch_up_counts_them", func(t *testing.T) {
		d, r := setup(t, map[string]string{"a": "2026-09-14", "b": "2026-09-15", "old": "2026-09-01"})
		var reviewed []string
		reports, err := runReports(t, r, RunRequest{ReviewSession: reviewer(t, d, &reviewed)})
		require.NoError(t, err)
		assert.Equal(t, 1, scanned(reports)["2026-09-14"])
		assert.Equal(t, 1, scanned(reports)["2026-09-15"])
		assert.ElementsMatch(t, []string{"a", "b"}, reviewed)
		assert.Empty(t, rulesOf(t, d, "old"), "a day outside the window stays unreviewed")
	})
	t.Run("single_date_counts_them", func(t *testing.T) {
		d, r := setup(t, map[string]string{"a": "2026-09-14", "b": "2026-09-15"})
		var reviewed []string
		reports, err := runReports(t, r, RunRequest{Date: "2026-09-14", ReviewSession: reviewer(t, d, &reviewed)})
		require.NoError(t, err)
		assert.Equal(t, map[string]int{"2026-09-14": 1}, scanned(reports))
		assert.Equal(t, []string{"a"}, reviewed)
	})
	t.Run("bare_rebuild_reviews_a_changed_digest_member", func(t *testing.T) {
		d, r := setup(t, map[string]string{"a": "2026-09-15"})
		var reviewed []string
		req := RunRequest{ReviewSession: reviewer(t, d, &reviewed)}
		req.Date = "2026-09-15"
		_, err := runReports(t, r, req)
		require.NoError(t, err)
		stamp(t, d, "a", "")
		req.Date, req.Rebuild = "", true
		reports, err := runReports(t, r, req)
		require.NoError(t, err)
		assert.Equal(t, map[string]int{"2026-09-15": 1}, scanned(reports))
		assert.Equal(t, []string{"a", "a"}, reviewed)
	})
	for _, req := range []RunRequest{{}, {Date: "2026-09-15"}} {
		t.Run("review_error_fails_the_run_"+req.Date, func(t *testing.T) {
			_, r := setup(t, map[string]string{"a": "2026-09-15"})
			boom := errors.New("boom")
			req.ReviewSession = func(context.Context, string) error { return boom }
			_, err := runReports(t, r, req)
			require.ErrorIs(t, err, boom)
		})
	}
	for name, req := range map[string]RunRequest{
		"invalid_date": {Date: "2026-09-16"},
		"dry_run":      {Date: "2026-09-15", DryRun: true},
		"bare_dry_run": {DryRun: true},
	} {
		t.Run(name+"_reviews_nothing", func(t *testing.T) {
			d, r := setup(t, map[string]string{"a": "2026-09-15", "today": "2026-09-16"})
			var reviewed []string
			req.ReviewSession = reviewer(t, d, &reviewed)
			_, _ = runReports(t, r, req)
			assert.Empty(t, reviewed)
		})
	}
	t.Run("older_rules_are_reviewed_before_the_day_builds", func(t *testing.T) {
		d, r := setup(t, map[string]string{"old": "2026-09-14"})
		stamp(t, d, "old", "friction-v2")
		var reviewed []string
		reports, err := runReports(t, r, RunRequest{Date: "2026-09-14", ReviewSession: reviewer(t, d, &reviewed)})
		require.NoError(t, err)
		assert.Equal(t, []string{"old"}, reviewed)
		assert.Equal(t, map[string]int{"2026-09-14": 1}, scanned(reports))
	})
	t.Run("existing_digest_is_returned_without_reviewing_late_sessions", func(t *testing.T) {
		d, r := setup(t, map[string]string{"a": "2026-09-14"})
		var reviewed []string
		req := RunRequest{Date: "2026-09-14", ReviewSession: reviewer(t, d, &reviewed)}
		_, err := runReports(t, r, req)
		require.NoError(t, err)
		ended := "2026-09-14T13:00:00Z"
		dbtest.SeedSession(t, d, "late", "proj", func(s *db.Session) { s.EndedAt = &ended })
		reviewed = nil
		_, err = runReports(t, r, req)
		require.NoError(t, err)
		assert.Empty(t, reviewed)
		req.Rebuild = true
		_, err = runReports(t, r, req)
		require.NoError(t, err)
		assert.Equal(t, []string{"late"}, reviewed)
	})
	t.Run("newer_rules_are_kept_and_later_days_still_build", func(t *testing.T) {
		d, r := setup(t, map[string]string{"newer": "2026-09-14", "b": "2026-09-15"})
		// A suffix this build doesn't know may come from a newer build.
		newer := "friction-v10:future"
		stamp(t, d, "newer", newer)
		var reviewed []string
		reports, err := runReports(t, r, RunRequest{ReviewSession: reviewer(t, d, &reviewed)})
		require.ErrorIs(t, err, ErrStaleSubjects)
		require.ErrorContains(t, err, "2026-09-14")
		assert.Equal(t, 1, scanned(reports)["2026-09-15"])
		assert.Equal(t, []string{"b"}, reviewed)
		assert.Equal(t, newer, rulesOf(t, d, "newer"))
	})
}

func TestRunnerRun(t *testing.T) {
	now := time.Date(2026, 9, 16, 2, 30, 0, 0, time.UTC)
	newRunner := func(t *testing.T) *Runner {
		t.Helper()
		return &Runner{
			Store: dbtest.OpenTestDB(t), Loc: time.UTC,
			Now: func() time.Time { return now }, BackfillDays: 7,
		}
	}
	t.Run("latest_complete_date_is_yesterday_in_zone", func(t *testing.T) {
		r := newRunner(t)
		assert.Equal(t, "2026-09-15", r.LatestCompleteDate())
		tokyo, err := time.LoadLocation("Asia/Tokyo")
		require.NoError(t, err)
		r.Loc = tokyo
		assert.Equal(t, "2026-09-15", r.LatestCompleteDate())
		r.Now = func() time.Time { return time.Date(2026, 9, 16, 16, 0, 0, 0, time.UTC) }
		assert.Equal(t, "2026-09-16", r.LatestCompleteDate())
		r.Loc = nil
		assert.Equal(t, "2026-09-15", r.LatestCompleteDate())
	})
	t.Run("latest_complete_date_after_a_skipped_midnight", func(t *testing.T) {
		// Chile skipped 2026-09-06 00:00; that day is complete half an hour
		// into September 7.
		santiago, err := time.LoadLocation("America/Santiago")
		require.NoError(t, err)
		r := newRunner(t)
		r.Loc = santiago
		r.Now = func() time.Time { return time.Date(2026, 9, 7, 0, 30, 0, 0, santiago) }
		assert.Equal(t, "2026-09-06", r.LatestCompleteDate())
	})
	invalid := []struct {
		name string
		req  RunRequest
	}{
		{"malformed", RunRequest{Date: "2026-9-1"}},
		{"today", RunRequest{Date: "2026-09-16"}},
		{"future_dry_run", RunRequest{Date: "2026-10-01", DryRun: true}},
	}
	for _, tt := range invalid {
		t.Run("rejects_"+tt.name, func(t *testing.T) {
			err := newRunner(t).Run(t.Context(), tt.req, nil, nil)
			require.ErrorIs(t, err, ErrInvalidRunDate)
		})
	}
	t.Run("dry_run_without_date_targets_yesterday_and_writes_nothing", func(t *testing.T) {
		r := newRunner(t)
		reports, err := runReports(t, r, RunRequest{DryRun: true})
		require.NoError(t, err)
		require.Len(t, reports, 1)
		assert.Equal(t, "2026-09-15", reports[0].Date)
		assert.False(t, reports[0].Written)
		d, err := r.Store.GetFrictionDigest(t.Context(), "2026-09-15")
		require.NoError(t, err)
		assert.Nil(t, d)
	})
	t.Run("explicit_date_builds_once", func(t *testing.T) {
		r := newRunner(t)
		reports, err := runReports(t, r, RunRequest{Date: "2026-09-14"})
		require.NoError(t, err)
		require.Len(t, reports, 1)
		assert.True(t, reports[0].Written)
		again, err := runReports(t, r, RunRequest{Date: "2026-09-14"})
		require.NoError(t, err)
		require.Len(t, again, 1)
		assert.False(t, again[0].Written)
	})
}

func runReports(t *testing.T, r *Runner, req RunRequest) ([]Report, error) {
	t.Helper()
	var reports []Report
	err := r.Run(t.Context(), req, nil, func(rep Report) { reports = append(reports, rep) })
	return reports, err
}
