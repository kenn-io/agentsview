package review_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/friction/filing"
	"go.kenn.io/agentsview/internal/friction/review"
	"go.kenn.io/agentsview/internal/money"
)

var reviewNow = time.Date(2026, 9, 22, 10, 0, 0, 0, time.UTC)

type subject struct {
	id, ended, machine, agent, path string
	parent                          string
	findings                        []db.FrictionFinding
	rules                           string
	usage                           []db.UsageEvent
}

func seed(t *testing.T, d *db.DB, subjects ...subject) {
	t.Helper()
	for _, s := range subjects {
		ended := s.ended
		machine, agent := s.machine, s.agent
		if machine == "" {
			machine = "machine-a"
		}
		if agent == "" {
			agent = "claude"
		}
		dbtest.SeedSession(t, d, s.id, "proj", func(sess *db.Session) {
			sess.EndedAt = &ended
			sess.Machine = machine
			sess.Agent = agent
			if s.path != "" {
				sess.FilePath = &s.path
			}
			if s.parent != "" {
				sess.ParentSessionID = dbtest.Ptr(s.parent)
				sess.RelationshipType = "subagent"
			}
		})
		rules := s.rules
		if rules == "" {
			rules = friction.RulesVersion
		}
		require.NoError(t, d.UpdateSessionSignals(t.Context(), s.id, db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{Findings: s.findings, RulesVersion: rules, Hash: "h-" + s.id}}))
		if len(s.usage) > 0 {
			require.NoError(t, d.ReplaceSessionUsageEvents(t.Context(), s.id, s.usage))
		}
	}
}

func finding(sid string, kind friction.Kind, detector, text, label, tool string, ord, seq int) db.FrictionFinding {
	sig := friction.Signal{
		Kind: kind, SubjectID: sid, Detector: detector, Text: text,
		Label: label, ToolName: tool, Ordinal: dbtest.Ptr(ord), Seq: seq,
	}
	return db.FrictionFinding{
		SessionID: sid, Kind: string(kind), Detector: detector,
		MessageOrdinal: dbtest.Ptr(ord), ToolName: tool, Label: label, Text: text,
		Title: sig.Title(), Fingerprint: sig.Fingerprint(), Seq: seq, RulesVersion: friction.RulesVersion,
	}
}

func correction(sid, text string) db.FrictionFinding {
	return finding(sid, friction.KindCorrection, "correction.coding", text, "", "", 1, 0)
}

func tokens(in, out int, cost string) []db.UsageEvent {
	e := db.UsageEvent{
		Source: "shutdown", Model: "unpriced-test-model", InputTokens: in,
		OutputTokens: out, OccurredAt: "2026-09-15T01:00:00Z", DedupKey: "k",
	}
	if cost != "" {
		c := money.MustParseDollars(cost)
		e.Cost, e.CostStatus = &c, "exact"
	}
	return []db.UsageEvent{e}
}

func newRunner(d *db.DB) *review.Runner {
	return &review.Runner{Store: d, Loc: time.UTC, Now: func() time.Time { return reviewNow }, BackfillDays: 7}
}

func rowCount(t *testing.T, d *db.DB, table string) int {
	t.Helper()
	raw, err := sql.Open("sqlite3", d.Path())
	require.NoError(t, err)
	defer raw.Close()
	var n int
	require.NoError(t, raw.QueryRowContext(t.Context(), "SELECT count(*) FROM "+table).Scan(&n))
	return n
}

func stored(t *testing.T, d *db.DB, date string) *db.FrictionDigest {
	t.Helper()
	got, err := d.GetFrictionDigest(t.Context(), date)
	require.NoError(t, err)
	return got
}

func TestBuildDate(t *testing.T) {
	const day = "2026-09-15"
	tests := []struct {
		name string
		run  func(t *testing.T, d *db.DB, r *review.Runner)
	}{
		{name: "run_review_writes_digest_when_file_absent_even_with_no_sessions", run: func(t *testing.T, d *db.DB, r *review.Runner) {
			t.Helper()
			rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.NoError(t, err)
			assert.True(t, rep.Written)
			assert.Equal(t, 0, rep.Snapshot.SessionsScanned)
			got := stored(t, d, day)
			require.NotNil(t, got, "first build of a date writes even an empty digest")
			assert.Contains(t, string(got.Markdown), "signals_captured: 0")
			assert.True(t, strings.HasSuffix(string(got.Markdown), "## Interruptions\n\n_No interruptions detected._\n"),
				"the empty digest uses the current renderer")
			assert.Equal(t, 1, got.Revision)
			assert.NotEmpty(t, got.RunID)
		}},
		{name: "run_review_preserves_existing_digest_when_nothing_scanned", run: func(t *testing.T, d *db.DB, r *review.Runner) {
			t.Helper()
			seeded := db.FrictionDigest{
				Date: day, Timezone: "UTC", RulesVersion: friction.RulesVersion,
				BuiltAt: reviewNow, Revision: 1, SnapshotJSON: []byte(`{"date":"` + day + `"}`),
				SummaryJSON: []byte("{}\n"), Markdown: []byte("SEEDED-FROM-EARLIER-RUN\n"),
				MarkdownSHA256: "x", RunID: "r",
			}
			require.NoError(t, d.SaveFrictionDigest(t.Context(), seeded, nil, nil))
			seed(t, d, subject{id: "late", ended: "2026-09-15T12:00:00Z", findings: []db.FrictionFinding{correction("late", "no, use the other file please")}})
			rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.NoError(t, err)
			assert.False(t, rep.Written, "a plain build of an existing date is a no-op")
			assert.Equal(t, "SEEDED-FROM-EARLIER-RUN\n", string(stored(t, d, day).Markdown))
		}},
		{name: "processed_sessions_persist_across_load", run: func(t *testing.T, d *db.DB, r *review.Runner) {
			t.Helper()
			seed(t, d, subject{id: "s1", ended: "2026-09-15T12:00:00Z", findings: []db.FrictionFinding{correction("s1", "no, use the other file please")}})
			rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.NoError(t, err)
			assert.Equal(t, 1, rep.Snapshot.SessionsScanned)
			// The session is resumed; its last activity moves to the next date.
			seed(t, d, subject{id: "s1", ended: "2026-09-16T12:00:00Z", findings: []db.FrictionFinding{correction("s1", "no, use the other file please")}})
			next, err := r.BuildDate(t.Context(), "2026-09-16", review.BuildOptions{})
			require.NoError(t, err)
			assert.Equal(t, 0, next.Snapshot.SessionsScanned, "a subject enters one digest only")
		}},
		{name: "rebuild_keeps_membership", run: func(t *testing.T, d *db.DB, r *review.Runner) {
			t.Helper()
			seed(t, d, subject{id: "a", ended: "2026-09-15T10:00:00Z", findings: []db.FrictionFinding{correction("a", "no, use the other file please")}})
			_, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.NoError(t, err)
			seed(t, d,
				subject{id: "a", ended: "2026-09-17T10:00:00Z", findings: []db.FrictionFinding{correction("a", "no, use the other file please")}},
				subject{id: "b", ended: "2026-09-15T11:00:00Z", findings: []db.FrictionFinding{correction("b", "that is wrong, revert it now")}})
			rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{Rebuild: true})
			require.NoError(t, err)
			assert.True(t, rep.Written)
			assert.Equal(t, 2, rep.Snapshot.SessionsScanned)
			got := stored(t, d, day)
			assert.Equal(t, 2, got.Revision)
			assert.Contains(t, string(got.Markdown), "`a`")
			assert.Contains(t, string(got.Markdown), "`b`")
			// Pattern counts were not double-counted for the kept member.
			var occ int
			raw, err := sql.Open("sqlite3", d.Path())
			require.NoError(t, err)
			defer raw.Close()
			fp := correction("a", "no, use the other file please").Fingerprint
			require.NoError(t, raw.QueryRowContext(t.Context(),
				`SELECT occurrence_count FROM friction_patterns WHERE fingerprint = ?`, fp).Scan(&occ))
			assert.Equal(t, 1, occ)
		}},
		{name: "rebuild_counts_new_findings_on_old_member", run: func(t *testing.T, d *db.DB, r *review.Runner) {
			t.Helper()
			seed(t, d, subject{id: "quiet", ended: "2026-09-15T10:00:00Z"})
			_, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.NoError(t, err)
			assert.Equal(t, 0, rowCount(t, d, "friction_patterns"))
			require.NoError(t, d.UpdateSessionSignals(t.Context(), "quiet", db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{Findings: []db.FrictionFinding{correction("quiet", "no, use the other file please")}, RulesVersion: friction.RulesVersion, Hash: "h-quiet-new"}}))
			rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{Rebuild: true})
			require.NoError(t, err)
			require.Len(t, rep.Snapshot.Signals, 1)
			assert.Equal(t, 1, rowCount(t, d, "friction_patterns"))
		}},
		{name: "dry_run_writes_nothing", run: func(t *testing.T, d *db.DB, r *review.Runner) {
			t.Helper()
			seed(t, d, subject{id: "s1", ended: "2026-09-15T12:00:00Z", findings: []db.FrictionFinding{correction("s1", "no, use the other file please")}})
			rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{DryRun: true})
			require.NoError(t, err)
			assert.False(t, rep.Written)
			assert.Len(t, rep.Snapshot.Signals, 1)
			assert.Nil(t, stored(t, d, day))
			assert.Equal(t, 0, rowCount(t, d, "friction_digest_sessions"))
			assert.Equal(t, 0, rowCount(t, d, "friction_patterns"))
			built, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.NoError(t, err)
			assert.Equal(t, 1, built.Snapshot.SessionsScanned, "dry run did not consume the session")
		}},
		{name: "stats_only_session_counts_toward_spend", run: func(t *testing.T, d *db.DB, r *review.Runner) {
			t.Helper()
			seed(t, d, subject{
				id: "sess-counters", ended: "2026-09-15T01:00:00Z",
				usage: tokens(500, 25, ""),
			})
			rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.NoError(t, err)
			assert.Equal(t, 1, rep.Snapshot.SessionsScanned)
			require.NotNil(t, rep.Snapshot.Spend)
			assert.Equal(t, uint64(500), rep.Snapshot.Spend.InputTokens)
		}},
		{name: "agent_and_machine_tags_are_stamped_and_rendered", run: func(t *testing.T, d *db.DB, r *review.Runner) {
			t.Helper()
			const id = "a37ffc87-2799-4a09-830b-a92fde71d768"
			seed(t, d, subject{
				id: id, ended: "2026-09-15T01:00:00Z", machine: "laptop-01",
				findings: []db.FrictionFinding{correction(id, "no, use the other path")},
			})
			rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.NoError(t, err)
			require.Len(t, rep.Snapshot.Signals, 1)
			assert.Equal(t, "claude", rep.Snapshot.Signals[0].Dims.Agent)
			assert.Equal(t, "laptop-01", rep.Snapshot.Signals[0].Dims.Machine)
			assert.Contains(t, string(stored(t, d, day).Markdown),
				"- `agent:claude` `machine:laptop-01` `"+id+"` — `no, use the other path`")
		}},
		{name: "configured_seat_labels_digest_findings", run: func(t *testing.T, d *db.DB, r *review.Runner) {
			t.Helper()
			seed(t, d, subject{
				id: "seat-session", ended: "2026-09-15T01:00:00Z",
				path:     "archive/profiles/seat-a/projects/session.jsonl",
				findings: []db.FrictionFinding{correction("seat-session", "no, use the other file please")},
			})
			patterns, err := friction.CompileSeatPatterns([]string{"*/profiles/{seat}/projects/*"})
			require.NoError(t, err)
			r.SeatPatterns = patterns
			rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.NoError(t, err)
			require.Len(t, rep.Snapshot.Signals, 1)
			assert.Equal(t, "seat-a", rep.Snapshot.Signals[0].Dims.Seat)
			assert.Contains(t, string(stored(t, d, day).Markdown), "`seat:seat-a`")
		}},
		{name: "subagent_cost_lands_under_subagent_role", run: func(t *testing.T, d *db.DB, r *review.Runner) {
			t.Helper()
			seed(t, d,
				subject{id: "root", ended: "2026-09-15T01:00:00Z", usage: tokens(10, 1, "3.1")},
				subject{id: "child", ended: "2026-09-15T02:00:00Z", parent: "root", usage: tokens(10, 1, "1.1")})
			rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.NoError(t, err)
			require.NotNil(t, rep.Snapshot.Spend)
			assert.Equal(t, "3.100000", rep.Snapshot.Spend.RoleCosts["(root)"].String())
			assert.Equal(t, "1.100000", rep.Snapshot.Spend.RoleCosts["subagent"].String())
		}},
		{name: "p0_alert_needs_three_top_level_subjects", run: func(t *testing.T, d *db.DB, r *review.Runner) {
			t.Helper()
			errFinding := func(sid string) db.FrictionFinding {
				return finding(sid, friction.KindError, "error", "exit 2: boom", "", "Bash", 2, 0)
			}
			seed(t, d,
				subject{id: "e1", ended: "2026-09-15T01:00:00Z", findings: []db.FrictionFinding{errFinding("e1")}},
				subject{id: "e2", ended: "2026-09-15T02:00:00Z", findings: []db.FrictionFinding{errFinding("e2")}},
				subject{id: "e3", ended: "2026-09-15T03:00:00Z", parent: "e1", findings: []db.FrictionFinding{errFinding("e3")}})
			rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.NoError(t, err)
			assert.Empty(t, rep.Snapshot.P0Alerts, "sub-agent subjects never count toward P0")
		}},
		{name: "budget_skipped_sessions_are_not_recorded", run: func(t *testing.T, d *db.DB, r *review.Runner) {
			t.Helper()
			seed(t, d, subject{
				id: "x", ended: "2026-09-15T01:00:00Z",
				rules: friction.SkippedRulesVersion,
			})
			rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.NoError(t, err)
			assert.Equal(t, 0, rep.Snapshot.SessionsScanned)
			assert.Equal(t, []string{"x"}, rep.Snapshot.SessionsSkipped)
			assert.Equal(t, 0, rowCount(t, d, "friction_digest_sessions"))
			again, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.NoError(t, err)
			assert.Equal(t, []string{"x"}, again.Snapshot.SessionsSkipped)
		}},
		{name: "stale_rules_wait_regardless_of_age", run: func(t *testing.T, d *db.DB, r *review.Runner) {
			t.Helper()
			seed(t, d, subject{id: "stale", ended: "2026-09-15T01:00:00Z", rules: "friction-old"})
			r.Now = func() time.Time { return time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC) }
			_, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.ErrorIs(t, err, review.ErrStaleSubjects)
			assert.Nil(t, stored(t, d, day))
			r.Now = func() time.Time { return time.Date(2026, 9, 18, 0, 1, 0, 0, time.UTC) }
			_, err = r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.ErrorIs(t, err, review.ErrStaleSubjects)
			assert.Nil(t, stored(t, d, day))
			assert.Equal(t, 0, rowCount(t, d, "friction_digest_sessions"))
		}},
		{name: "today_is_refused_unless_dry_run", run: func(t *testing.T, d *db.DB, r *review.Runner) {
			t.Helper()
			_, err := r.BuildDate(t.Context(), "2026-09-22", review.BuildOptions{})
			require.ErrorIs(t, err, review.ErrIncompleteDate)
			_, err = r.BuildDate(t.Context(), "2026-09-22", review.BuildOptions{DryRun: true})
			require.NoError(t, err)
			_, err = r.BuildDate(t.Context(), "2026-9-1", review.BuildOptions{})
			require.Error(t, err)
		}},
		{name: "frustration_and_interruption_kinds_flow_through", run: func(t *testing.T, d *db.DB, r *review.Runner) {
			t.Helper()
			seed(t, d, subject{id: "s1", ended: "2026-09-15T12:00:00Z", findings: []db.FrictionFinding{
				correction("s1", "no, use the other file please"),
				finding("s1", friction.KindFrustration, "frustration", "this is still broken", "", "", 3, 1),
				finding("s1", friction.KindInterruption, "interruption", "", "", "", 4, 2),
			}})
			rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.NoError(t, err)
			kinds := []friction.Kind{}
			for _, s := range rep.Snapshot.Signals {
				kinds = append(kinds, s.Kind)
				assert.Equal(t, friction.SubjectSession, s.SubjectKind)
			}
			assert.Equal(t, []friction.Kind{friction.KindCorrection, friction.KindFrustration, friction.KindInterruption}, kinds)
			got := stored(t, d, day)
			md, summary := string(got.Markdown), string(got.SummaryJSON)
			assert.Contains(t, md, "frustrations: 1")
			assert.Contains(t, md, "interruptions: 1")
			assert.Contains(t, md, "signals_captured: 3")
			assert.Contains(t, md, "## Frustration")
			assert.Contains(t, md, "- `agent:claude` `machine:machine-a` `s1` interruptions=1")
			assert.Contains(t, summary, `"frustrations": 1`)
			assert.Contains(t, summary, `"interruptions": 1`)
			assert.Contains(t, summary, `"schema_version": 1`)
			assert.Equal(t, 3, rowCount(t, d, "friction_patterns"), "every kind feeds local recurrence")
		}},
		{name: "diagnostics_come_last_and_are_recorded", run: func(t *testing.T, d *db.DB, r *review.Runner) {
			t.Helper()
			seed(t, d, subject{id: "s1", ended: "2026-09-15T12:00:00Z", findings: []db.FrictionFinding{correction("s1", "no, use the other file please")}})
			diag := func(id string, hour int) friction.Signal {
				return friction.Signal{
					Kind: friction.KindDiagnostic, SubjectID: id, SubjectKind: friction.SubjectDiagnostic,
					Label: "worker", Text: "check failed", OccurredAt: time.Date(2026, 9, 15, hour, 0, 0, 0, time.UTC),
				}
			}
			r.Diagnostics = fakeDiagnostics{sigs: []friction.Signal{diag("diagnostic:00000000-0000-0000-0000-000000000001", 15), diag("diagnostic:00000000-0000-0000-0000-000000000002", 13), diag("diagnostic:00000000-0000-0000-0000-000000000003", 14)}}
			rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.NoError(t, err)
			ids := []string{}
			for _, s := range rep.Snapshot.Signals {
				ids = append(ids, s.SubjectID)
			}
			assert.Equal(t, []string{"s1", "diagnostic:00000000-0000-0000-0000-000000000002", "diagnostic:00000000-0000-0000-0000-000000000003", "diagnostic:00000000-0000-0000-0000-000000000001"}, ids)
			assert.Equal(t, friction.SubjectDiagnostic, rep.Snapshot.Signals[1].SubjectKind)
			assert.Equal(t, 1, rep.Snapshot.SessionsScanned)
			assert.Equal(t, 1, stored(t, d, day).SessionsScanned)
			assert.Equal(t, 1, rowCount(t, d, "friction_patterns"))
			raw, err := sql.Open("sqlite3", d.Path())
			require.NoError(t, err)
			defer raw.Close()
			var n int
			require.NoError(t, raw.QueryRowContext(t.Context(),
				`SELECT count(*) FROM friction_digest_sessions WHERE subject_kind = 'diagnostic'`).Scan(&n))
			assert.Equal(t, 3, n)

			r.Diagnostics = fakeDiagnostics{}
			rebuilt, err := r.BuildDate(t.Context(), day, review.BuildOptions{Rebuild: true})
			require.NoError(t, err)
			assert.Len(t, rebuilt.Snapshot.Signals, 4, "rebuild keeps diagnostic members")
		}},
		{name: "diagnostic_source_error_fails_the_build", run: func(t *testing.T, d *db.DB, r *review.Runner) {
			t.Helper()
			r.Diagnostics = fakeDiagnostics{err: assert.AnError}
			_, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.ErrorIs(t, err, assert.AnError)
			assert.Nil(t, stored(t, d, day), "no partial digest")
		}},
		{name: "concurrent_builder_loses_cleanly", run: func(t *testing.T, d *db.DB, r *review.Runner) {
			t.Helper()
			seed(t, d, subject{id: "s1", ended: "2026-09-15T12:00:00Z", findings: []db.FrictionFinding{correction("s1", "no, use the other file please")}})
			racing := &raceStore{Store: d, beforeSave: func() {
				require.NoError(t, d.SaveFrictionDigest(t.Context(), db.FrictionDigest{
					Date: day, Timezone: "UTC",
					RulesVersion: friction.RulesVersion, BuiltAt: reviewNow, Revision: 1,
					SnapshotJSON: []byte("{}"), SummaryJSON: []byte("{}\n"), Markdown: []byte("OTHER\n"),
					MarkdownSHA256: "x", RunID: "other",
				}, nil, nil))
			}}
			r.Store = racing
			rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.NoError(t, err)
			assert.False(t, rep.Written)
			assert.Equal(t, "OTHER\n", string(stored(t, d, day).Markdown))
			assert.Equal(t, 0, rowCount(t, d, "friction_patterns"), "losing save rolled back")
		}},
		{name: "archive_spend_failure_hides_block", run: func(t *testing.T, d *db.DB, r *review.Runner) {
			t.Helper()
			r.Store = &raceStore{Store: d, archiveErr: assert.AnError}
			rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.NoError(t, err)
			assert.True(t, rep.Written)
			assert.Nil(t, rep.Snapshot.ArchiveSpend)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			tt.run(t, d, newRunner(d))
		})
	}
}

// raceStore wraps a real store to inject a competing writer or a failing
// archive-spend query.
type raceStore struct {
	review.Store
	beforeSave func()
	archiveErr error
}

func (s *raceStore) SaveFrictionDigest(ctx context.Context, d db.FrictionDigest, subj []db.FrictionDigestSubject, p []db.FrictionPatternUpdate) error {
	if s.beforeSave != nil {
		s.beforeSave()
	}
	return s.Store.SaveFrictionDigest(ctx, d, subj, p)
}

func (s *raceStore) FrictionArchiveSpend(ctx context.Context, from, to string, loc *time.Location) (*db.FrictionArchiveSpendSummary, error) {
	if s.archiveErr != nil {
		return nil, s.archiveErr
	}
	return s.Store.FrictionArchiveSpend(ctx, from, to, loc)
}

type fakeDiagnostics struct {
	sigs []friction.Signal
	err  error
}

func (f fakeDiagnostics) DiagnosticSignalsForDate(context.Context, string, *time.Location) ([]friction.Signal, error) {
	return f.sigs, f.err
}

func TestSignalsKeepSubjectOrderThenSeq(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	seed(t, d,
		subject{id: "b-session", ended: "2026-09-15T01:00:00Z", machine: "m1", findings: []db.FrictionFinding{
			finding("b-session", friction.KindWorkaround, "workaround", "hack two", "hack", "", 5, 1),
			finding("b-session", friction.KindWorkaround, "workaround", "hack one", "hack", "", 2, 0),
		}},
		subject{id: "a-session", ended: "2026-09-15T02:00:00Z", machine: "m2", findings: []db.FrictionFinding{
			finding("a-session", friction.KindWorkaround, "workaround", "for now", "for now", "", 1, 0),
		}})
	rep, err := newRunner(d).BuildDate(t.Context(), "2026-09-15", review.BuildOptions{})
	require.NoError(t, err)
	got := []string{}
	for _, s := range rep.Snapshot.Signals {
		got = append(got, s.Text)
	}
	assert.Equal(t, []string{"hack one", "hack two", "for now"}, got, "(machine, file_path, id) then seq")
	assert.True(t, strings.HasPrefix(string(stored(t, d, "2026-09-15").Markdown), "---\n"))
}

type interruptedUsageStore struct {
	review.Store
	err error
}

func (s interruptedUsageStore) FrictionUsageForSessions(context.Context, []string) (map[string]db.FrictionSessionUsage, error) {
	return nil, s.err
}

func TestBuildDateDoesNotSaveAfterUsageCancellation(t *testing.T) {
	for _, err := range []error{context.Canceled, context.DeadlineExceeded} {
		t.Run(err.Error(), func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			seed(t, d, subject{id: "session", ended: "2026-09-15T12:00:00Z"})
			r := newRunner(d)
			r.Store = interruptedUsageStore{Store: d, err: err}
			_, gotErr := r.BuildDate(t.Context(), "2026-09-15", review.BuildOptions{})
			require.ErrorIs(t, gotErr, err)
			assert.Nil(t, stored(t, d, "2026-09-15"))
		})
	}
}

func TestPatternLatestExample(t *testing.T) {
	const day = "2026-09-15"
	for _, tc := range []struct {
		name, morning, evening string
		late                   bool
	}{
		{"morning_first", "a", "b", false},
		{"evening_first", "b", "a", false},
		{"evening_path_first", "a", "a", false},
		{"late_morning", "a", "b", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			r := newRunner(d)
			session := func(name, machine string, hour, ordinal int) subject {
				id := "codex:" + name
				at := time.Date(2026, 9, 15, hour, 0, 0, 0, time.UTC)
				f := finding(id, friction.KindError, "error", strings.Repeat("sample output ", 6)+name, "", "Bash", ordinal, 0)
				f.OccurredAt = &at
				return subject{id: id, machine: machine, agent: "codex", path: name, ended: at.Add(time.Minute).Format(time.RFC3339), findings: []db.FrictionFinding{f}}
			}
			seed(t, d, session("evening", tc.evening, 18, 11))
			if tc.late {
				_, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
				require.NoError(t, err)
			}
			seed(t, d, session("morning", tc.morning, 8, 3))
			_, err := r.BuildDate(t.Context(), day, review.BuildOptions{Rebuild: tc.late})
			require.NoError(t, err)
			rows, _, err := d.ListFrictionPatterns(t.Context(), db.FrictionPatternFilter{MinSessions: 2})
			require.NoError(t, err)
			require.Len(t, rows, 1)
			assert.Equal(t, "codex:evening", rows[0].LastSubjectID)
			filer := filing.Filer{Store: d, PublicURL: "https://av.example.test"}
			req, err := filer.Preview(t.Context(), rows[0].Fingerprint)
			require.NoError(t, err)
			assert.Contains(t, req.Body, "sample output evening")
			assert.Contains(t, req.Body, "/sessions/codex/evening?msg=11")
		})
	}
}

func TestRebuildPatternCounts(t *testing.T) {
	const day = "2026-09-15"
	for _, tc := range []struct {
		name          string
		initialErrors int
		late, drop    bool
	}{
		{"both", 2, false, false},
		{"one", 1, false, false},
		{"neither", 0, false, false},
		{"late_session", 1, true, false},
		{"disappears_and_returns", 1, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			r := newRunner(d)
			sessions := []subject{{id: "a", ended: day + "T08:00:00Z"}, {id: "b", ended: day + "T18:00:00Z"}}
			if tc.drop {
				sessions = sessions[:1]
			}
			failures := func(id string) []db.FrictionFinding {
				return []db.FrictionFinding{finding(id, friction.KindError, "error", "Sample receipt file missing", "", "Bash", 3, 0)}
			}
			for i := range tc.initialErrors {
				sessions[i].findings = failures(sessions[i].id)
			}
			if tc.late {
				seed(t, d, sessions[0])
			} else {
				seed(t, d, sessions...)
			}
			_, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.NoError(t, err)
			if tc.late {
				seed(t, d, sessions[1])
			}
			if tc.drop {
				require.NoError(t, d.UpdateSessionSignals(t.Context(), "a", db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{RulesVersion: friction.RulesVersion, Hash: "removed"}}))
				rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{Rebuild: true})
				require.NoError(t, err)
				require.Empty(t, rep.Snapshot.Signals)
			}
			for _, s := range sessions {
				require.NoError(t, d.UpdateSessionSignals(t.Context(), s.id, db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{Findings: failures(s.id), RulesVersion: friction.RulesVersion, Hash: "updated-" + s.id}}))
			}
			for range 2 {
				rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{Rebuild: true})
				require.NoError(t, err)
				require.Len(t, rep.Snapshot.Signals, len(sessions))
				rows, _, err := d.ListFrictionPatterns(t.Context(), db.FrictionPatternFilter{MinSessions: len(sessions)})
				require.NoError(t, err)
				require.Len(t, rows, 1)
				assert.Equal(t, len(sessions), rows[0].SessionCount)
				assert.Equal(t, len(sessions), rows[0].OccurrenceCount)
				filer := filing.Filer{Store: d}
				_, err = filer.Preview(t.Context(), rows[0].Fingerprint)
				require.NoError(t, err)
			}
		})
	}
}

func TestRebuildRefreshesPatternExample(t *testing.T) {
	const day = "2026-09-15"
	d := dbtest.OpenTestDB(t)
	r := newRunner(d)
	errorAt := func(id string, hour, ordinal int) db.FrictionFinding {
		f := finding(id, friction.KindError, "error", "Sample receipt file missing", "", "Bash", ordinal, 0)
		f.OccurredAt = new(time.Date(2026, 9, 15, hour, 0, 0, 0, time.UTC))
		return f
	}
	first := errorAt("a", 8, 3)
	seed(t, d, subject{id: "a", ended: day + "T18:00:00Z", findings: []db.FrictionFinding{first}},
		subject{id: "b", ended: day + "T12:00:00Z", findings: []db.FrictionFinding{errorAt("b", 12, 5)}})
	_, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
	require.NoError(t, err)
	require.NoError(t, d.UpdateSessionSignals(t.Context(), "a", db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{
		Findings: []db.FrictionFinding{first, errorAt("a", 18, 11)}, RulesVersion: friction.RulesVersion, Hash: "updated",
	}}))
	_, err = r.BuildDate(t.Context(), day, review.BuildOptions{Rebuild: true})
	require.NoError(t, err)
	rows, _, err := d.ListFrictionPatterns(t.Context(), db.FrictionPatternFilter{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "a", rows[0].LastSubjectID)
	assert.Equal(t, new(11), rows[0].LastOrdinal)
	assert.Equal(t, 2, rows[0].SessionCount)
	assert.Equal(t, 2, rows[0].OccurrenceCount)
}

func TestRebuildPreUpgradeSnapshot(t *testing.T) {
	const day = "2026-09-15"
	failure := func(id string) db.FrictionFinding {
		return finding(id, friction.KindError, "error", "Sample receipt file missing", "", "Bash", 3, 0)
	}
	counted := func(id string) db.FrictionPatternUpdate {
		f := failure(id)
		return db.FrictionPatternUpdate{Fingerprint: f.Fingerprint, Kind: f.Kind, Title: f.Title, Date: day, SubjectID: id, Occurrences: 1}
	}
	for _, tc := range []struct {
		name     string
		patterns []db.FrictionPatternUpdate
	}{
		{"never_counted", nil},
		{"already_counted", []db.FrictionPatternUpdate{counted("a"), counted("b")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			r := newRunner(d)
			seed(t, d, subject{id: "a", ended: day + "T08:00:00Z", findings: []db.FrictionFinding{failure("a")}},
				subject{id: "b", ended: day + "T18:00:00Z", findings: []db.FrictionFinding{failure("b")}})
			// A dry run's snapshot has no counted list, like a pre-upgrade one.
			rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{DryRun: true})
			require.NoError(t, err)
			snapshot, err := review.EncodeSnapshot(rep.Snapshot)
			require.NoError(t, err)
			require.NoError(t, d.SaveFrictionDigest(t.Context(), db.FrictionDigest{
				Date: day, Timezone: "UTC", RulesVersion: friction.RulesVersion, BuiltAt: reviewNow, Revision: 1,
				SnapshotJSON: snapshot, SummaryJSON: []byte("{}\n"), Markdown: []byte("old\n"), MarkdownSHA256: "x", RunID: "r",
			}, []db.FrictionDigestSubject{
				{SubjectID: "a", Date: day, SubjectKind: friction.SubjectSession},
				{SubjectID: "b", Date: day, SubjectKind: friction.SubjectSession},
			}, tc.patterns))
			for range 2 {
				_, err = r.BuildDate(t.Context(), day, review.BuildOptions{Rebuild: true})
				require.NoError(t, err)
				rows, _, err := d.ListFrictionPatterns(t.Context(), db.FrictionPatternFilter{MinSessions: 2})
				require.NoError(t, err)
				require.Len(t, rows, 1)
				assert.Equal(t, 2, rows[0].SessionCount)
				assert.Equal(t, 2, rows[0].OccurrenceCount)
				filer := filing.Filer{Store: d}
				_, err = filer.Preview(t.Context(), rows[0].Fingerprint)
				require.NoError(t, err)
			}
		})
	}
}
