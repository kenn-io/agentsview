package review_test

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/friction/review"
)

var reviewNow = time.Date(2026, 9, 22, 10, 0, 0, 0, time.UTC)

type subject struct {
	id, ended, machine, agent, path string
	parent                          string
	findings                        []db.FrictionFinding
	rules                           string
}

func seed(t *testing.T, d *archivedb.DB, subjects ...subject) {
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

func newRunner(d *archivedb.DB) *review.Runner {
	return &review.Runner{Store: d, Loc: time.UTC, Now: func() time.Time { return reviewNow }, BackfillDays: 7}
}

func rowCount(t *testing.T, d *archivedb.DB, table string) int {
	t.Helper()
	raw, err := sql.Open("sqlite3", d.Path())
	require.NoError(t, err)
	defer raw.Close()
	var n int
	require.NoError(t, raw.QueryRowContext(t.Context(), "SELECT count(*) FROM "+table).Scan(&n))
	return n
}

func stored(t *testing.T, d *archivedb.DB, date string) *frictiondb.FrictionDigest {
	t.Helper()
	got, err := d.GetFrictionDigest(t.Context(), date)
	require.NoError(t, err)
	return got
}

func TestBuildDate(t *testing.T) {
	const day = "2026-09-15"
	tests := []struct {
		name string
		run  func(t *testing.T, d *archivedb.DB, r *review.Runner)
	}{
		{name: "run_review_writes_digest_when_file_absent_even_with_no_sessions", run: func(t *testing.T, d *archivedb.DB, r *review.Runner) {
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
		{name: "run_review_preserves_existing_digest_when_nothing_scanned", run: func(t *testing.T, d *archivedb.DB, r *review.Runner) {
			t.Helper()
			seeded := frictiondb.FrictionDigest{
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
		{name: "processed_sessions_persist_across_load", run: func(t *testing.T, d *archivedb.DB, r *review.Runner) {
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
		{name: "rebuild_keeps_membership", run: func(t *testing.T, d *archivedb.DB, r *review.Runner) {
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
		{name: "dry_run_writes_nothing", run: func(t *testing.T, d *archivedb.DB, r *review.Runner) {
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
		{name: "agent_and_machine_tags_are_stamped_and_rendered", run: func(t *testing.T, d *archivedb.DB, r *review.Runner) {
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
		{name: "configured_seat_labels_digest_findings", run: func(t *testing.T, d *archivedb.DB, r *review.Runner) {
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
		{name: "p0_alert_needs_three_top_level_subjects", run: func(t *testing.T, d *archivedb.DB, r *review.Runner) {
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
		{name: "budget_skipped_sessions_are_not_recorded", run: func(t *testing.T, d *archivedb.DB, r *review.Runner) {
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
		{name: "stale_rules_wait_regardless_of_age", run: func(t *testing.T, d *archivedb.DB, r *review.Runner) {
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
		{name: "today_is_refused_unless_dry_run", run: func(t *testing.T, d *archivedb.DB, r *review.Runner) {
			t.Helper()
			_, err := r.BuildDate(t.Context(), "2026-09-22", review.BuildOptions{})
			require.ErrorIs(t, err, review.ErrIncompleteDate)
			_, err = r.BuildDate(t.Context(), "2026-09-22", review.BuildOptions{DryRun: true})
			require.NoError(t, err)
			_, err = r.BuildDate(t.Context(), "2026-9-1", review.BuildOptions{})
			require.Error(t, err)
		}},
		{name: "frustration_and_interruption_kinds_flow_through", run: func(t *testing.T, d *archivedb.DB, r *review.Runner) {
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
		{name: "diagnostics_come_last_and_are_recorded", run: func(t *testing.T, d *archivedb.DB, r *review.Runner) {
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
		{name: "diagnostic_source_error_fails_the_build", run: func(t *testing.T, d *archivedb.DB, r *review.Runner) {
			t.Helper()
			r.Diagnostics = fakeDiagnostics{err: assert.AnError}
			_, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.ErrorIs(t, err, assert.AnError)
			assert.Nil(t, stored(t, d, day), "no partial digest")
		}},
		{name: "concurrent_builder_loses_cleanly", run: func(t *testing.T, d *archivedb.DB, r *review.Runner) {
			t.Helper()
			seed(t, d, subject{id: "s1", ended: "2026-09-15T12:00:00Z", findings: []db.FrictionFinding{correction("s1", "no, use the other file please")}})
			racing := &raceStore{Store: d, beforeSave: func() {
				require.NoError(t, d.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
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
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			tt.run(t, d, newRunner(d))
		})
	}
}

// raceStore wraps a real store to inject a competing writer.
type raceStore struct {
	review.Store
	beforeSave func()
}

func (s *raceStore) SaveFrictionDigest(ctx context.Context, d frictiondb.FrictionDigest, subj []frictiondb.FrictionDigestSubject, p []frictiondb.FrictionPatternUpdate) error {
	if s.beforeSave != nil {
		s.beforeSave()
	}
	return s.Store.SaveFrictionDigest(ctx, d, subj, p)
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

func TestPatternLatestExample(t *testing.T) {
	const day = "2026-09-15"
	errorAt := func(id string, hour, ordinal int) db.FrictionFinding {
		f := finding(id, friction.KindError, "error", "Sample receipt file missing", "", "Bash", ordinal, 0)
		f.OccurredAt = new(time.Date(2026, 9, 15, hour, 0, 0, 0, time.UTC))
		return f
	}
	for _, tc := range []struct {
		name          string
		late, refresh bool
	}{
		{name: "evening_first"},
		{name: "late_morning", late: true},
		{name: "refresh_example", refresh: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			r := newRunner(d)
			evening := subject{id: "evening", machine: "a", ended: day + "T18:00:00Z", findings: []db.FrictionFinding{errorAt("evening", 18, 11)}}
			earlier := subject{id: "earlier", machine: "b", ended: day + "T12:00:00Z", findings: []db.FrictionFinding{errorAt("earlier", 12, 5)}}
			if tc.late {
				earlier.machine, evening.machine = "a", "b"
				earlier.ended = day + "T08:00:00Z"
				earlier.findings = []db.FrictionFinding{errorAt(earlier.id, 8, 3)}
			}
			if tc.refresh {
				evening.findings = []db.FrictionFinding{errorAt("evening", 8, 3)}
			}
			seed(t, d, evening)
			if !tc.late {
				seed(t, d, earlier)
			}
			_, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
			require.NoError(t, err)
			if tc.late {
				seed(t, d, earlier)
			}
			if tc.refresh {
				require.NoError(t, d.UpdateSessionSignals(t.Context(), evening.id, db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{
					Findings: append(evening.findings, errorAt(evening.id, 18, 11)), RulesVersion: friction.RulesVersion, Hash: "updated",
				}}))
			}
			if tc.late || tc.refresh {
				_, err = r.BuildDate(t.Context(), day, review.BuildOptions{Rebuild: true})
				require.NoError(t, err)
			}
			rows, _, err := d.ListFrictionPatterns(t.Context(), frictiondb.FrictionPatternFilter{})
			require.NoError(t, err)
			require.Len(t, rows, 1)
			assert.Equal(t, evening.id, rows[0].LastSubjectID)
			assert.Equal(t, new(11), rows[0].LastOrdinal)
			assert.Equal(t, 2, rows[0].SessionCount)
			assert.Equal(t, 2, rows[0].OccurrenceCount)
		})
	}
}

func TestRebuildPatternCounts(t *testing.T) {
	const day = "2026-09-15"
	failure := func(id string) db.FrictionFinding {
		return finding(id, friction.KindError, "error", "Sample receipt file missing", "", "Bash", 3, 0)
	}
	counted := func(id string) frictiondb.FrictionPatternUpdate {
		f := failure(id)
		return frictiondb.FrictionPatternUpdate{Fingerprint: f.Fingerprint, Kind: f.Kind, Title: f.Title, Date: day, SubjectID: id, Occurrences: 1}
	}
	earlier, later := counted("c"), counted("c")
	earlier.Date, later.Date = "2026-09-14", "2026-09-16"
	for _, tc := range []struct {
		name             string
		initialErrors    int
		preUpgrade, drop bool
		patterns         []frictiondb.FrictionPatternUpdate
	}{
		{name: "only_earlier", initialErrors: 2, preUpgrade: true, patterns: []frictiondb.FrictionPatternUpdate{earlier}},
		{name: "only_later", initialErrors: 2, preUpgrade: true, patterns: []frictiondb.FrictionPatternUpdate{later}},
		{name: "never_counted", initialErrors: 2, preUpgrade: true},
		{name: "already_counted", initialErrors: 2, preUpgrade: true, patterns: []frictiondb.FrictionPatternUpdate{counted("a"), counted("b")}},
		{name: "one", initialErrors: 1},
		{name: "neither"},
		{name: "disappears_and_returns", initialErrors: 1, drop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			r := newRunner(d)
			sessions := []subject{{id: "a", ended: day + "T08:00:00Z"}, {id: "b", ended: day + "T18:00:00Z"}}
			if tc.drop {
				sessions = sessions[:1]
			}
			for i := range tc.initialErrors {
				sessions[i].findings = []db.FrictionFinding{failure(sessions[i].id)}
			}
			seed(t, d, sessions...)
			if tc.preUpgrade {
				// A dry run's snapshot has no counted list, like a pre-upgrade one.
				rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{DryRun: true})
				require.NoError(t, err)
				snapshot, err := review.EncodeSnapshot(rep.Snapshot)
				require.NoError(t, err)
				require.NoError(t, d.SaveFrictionDigest(t.Context(), frictiondb.FrictionDigest{
					Date: day, Timezone: "UTC", RulesVersion: friction.RulesVersion, BuiltAt: reviewNow, Revision: 1,
					SnapshotJSON: snapshot, SummaryJSON: []byte("{}\n"), Markdown: []byte("old\n"), MarkdownSHA256: "x", RunID: "r",
				}, []frictiondb.FrictionDigestSubject{
					{SubjectID: "a", Date: day, SubjectKind: friction.SubjectSession},
					{SubjectID: "b", Date: day, SubjectKind: friction.SubjectSession},
				}, tc.patterns))
			} else {
				_, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
				require.NoError(t, err)
				if tc.drop {
					require.NoError(t, d.UpdateSessionSignals(t.Context(), "a", db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{RulesVersion: friction.RulesVersion, Hash: "removed"}}))
					rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{Rebuild: true})
					require.NoError(t, err)
					require.Empty(t, rep.Snapshot.Signals)
				}
				for _, s := range sessions {
					require.NoError(t, d.UpdateSessionSignals(t.Context(), s.id, db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{Findings: []db.FrictionFinding{failure(s.id)}, RulesVersion: friction.RulesVersion, Hash: "updated-" + s.id}}))
				}
			}
			want := len(sessions)
			for _, pattern := range tc.patterns {
				if pattern.Date != day {
					want++
				}
			}
			for range 2 {
				rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{Rebuild: true})
				require.NoError(t, err)
				require.Len(t, rep.Snapshot.Signals, len(sessions))
				rows, _, err := d.ListFrictionPatterns(t.Context(), frictiondb.FrictionPatternFilter{MinSessions: len(sessions)})
				require.NoError(t, err)
				require.Len(t, rows, 1)
				assert.Equal(t, want, rows[0].SessionCount)
				assert.Equal(t, want, rows[0].OccurrenceCount)
			}
		})
	}
}

type readOnlyReviewStore struct{ review.Store }

func (readOnlyReviewStore) ReadOnly() bool { return true }

func TestReadOnlyHubPreservesOlderFindingRulesVersion(t *testing.T) {
	const day = "2026-09-15"
	d := dbtest.OpenTestDB(t)
	seed(t, d, subject{
		id: "openhands:old", ended: day + "T10:00:00Z",
		findings: []db.FrictionFinding{{
			SessionID: "openhands:old", Kind: string(friction.KindError), Detector: friction.DetectorError,
			ToolName: "terminal", Text: "private refusal reason",
			Title:          "[friction/error] terminal: private refusal reason",
			Fingerprint:    friction.FingerprintTitle("[friction/error] terminal: private refusal reason"),
			MessageOrdinal: new(1), CallIndex: new(0), RulesVersion: "friction-v12",
		}},
	})
	_, err := d.Writer().Exec(t.Context(),
		`UPDATE sessions SET friction_rules_version = 'friction-v12' WHERE id = 'openhands:old'`)
	require.NoError(t, err)
	_, err = d.Writer().Exec(t.Context(),
		`UPDATE friction_findings SET rules_version = 'friction-v12' WHERE session_id = 'openhands:old'`)
	require.NoError(t, err)

	r := &review.Runner{Store: readOnlyReviewStore{d}, Loc: time.UTC, Now: func() time.Time { return reviewNow }}
	rep, err := r.BuildDate(t.Context(), day, review.BuildOptions{})
	require.NoError(t, err)
	require.Len(t, rep.Snapshot.Signals, 1)
	assert.Equal(t, "friction-v12", rep.Snapshot.Signals[0].RulesVersion)

	stored, err := d.GetFrictionDigest(t.Context(), day)
	require.NoError(t, err)
	decoded, err := review.DecodeSnapshot(stored.SnapshotJSON)
	require.NoError(t, err)
	require.Len(t, decoded.Signals, 1)
	assert.Equal(t, "friction-v12", decoded.Signals[0].RulesVersion)
}

// TestReadOnlyMixedVersionCatchUpMasksLegacyFindings verifies that when a
// read-only mirror builds a current digest across a v11 session (still carrying
// unmasked text and a credential cut at the 500-rune boundary) and a late
// current-rules session, the resulting snapshot, Markdown, and pattern rows
// never retain raw or partial credentials while preserving the v11 fingerprints.
func TestReadOnlyMixedVersionCatchUpMasksLegacyFindings(t *testing.T) {
	const day = "2026-09-15"
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()

	fullKey := "AKIA9X8W7V6U5T4S3R2Q"
	cutKey := "AKIA7M6N5B4V3C2X1Z9W"
	workCutRaw := "AKIA5K4J3H2G1F0D9S8A"
	workCutJSON := "AKIA3Q2W1E4R5T6Y7U8I"
	// Legacy v11 error finding with an unmasked key AND an ESC-stripped SGR
	// colored key crossing the 500-rune truncation limit.
	v11Text := "auth failed with " + fullKey + " " + strings.Repeat("z", 450) + " [31m" + cutKey[:9] + friction.TruncatedMarker
	v11Finding := finding("s-v11", friction.KindError, "error", v11Text, "", "Bash", 0, 0)
	v11Finding.RulesVersion = "friction-v11"

	// Legacy v11 workaround findings whose truncated Evidence carries partial
	// credentials with ESC-stripped SGR and JSON-escaped ANSI escapes.
	v11WorkRaw := finding("s-v11", friction.KindWorkaround, "workaround", "workaround for now", "for now", "", 1, 1)
	v11WorkRaw.Evidence = "using workaround for now " + strings.Repeat("w", 160) + " [31m" + workCutRaw[:9] + friction.TruncatedMarker
	v11WorkRaw.RulesVersion = "friction-v11"

	v11WorkJSON := finding("s-v11", friction.KindWorkaround, "workaround", "temporary fix", "temporary", "", 2, 2)
	v11WorkJSON.Evidence = `temporary fix ` + strings.Repeat("v", 160) + ` \u001b[31m` + workCutJSON[:9] + friction.TruncatedMarker
	v11WorkJSON.RulesVersion = "friction-v11"

	// Legacy v11 200-rune frustration finding whose earlier AWS key shortens
	// the masked text to 189 runes while a newline-split "--password\nshortval"
	// sits at the truncation boundary.
	v11FrustText := "wtf " + fullKey + " " + strings.Repeat("q", 155) + " --password\nshortval"
	v11Frust := finding("s-v11", friction.KindFrustration, "frustration", v11FrustText, "", "", 3, 3)
	v11Frust.RulesVersion = "friction-v11"

	// Late current-rules session with already-masked text and preserved v11 fingerprint.
	v12Finding := finding("s-v12", friction.KindError, "error", "auth failed with AKIA…3R2Q", "", "Bash", 0, 0)
	v12Finding.RulesVersion = friction.RulesVersion
	v12Finding.Fingerprint = v11Finding.Fingerprint

	seed(t, d,
		subject{id: "s-v11", ended: day + "T08:00:00Z", rules: "friction-v11", findings: []db.FrictionFinding{v11Finding, v11WorkRaw, v11WorkJSON, v11Frust}},
		subject{id: "s-v12", ended: day + "T18:00:00Z", rules: friction.RulesVersion, findings: []db.FrictionFinding{v12Finding}},
	)

	r := newRunner(d)
	r.Store = readOnlyReviewStore{Store: d}
	rep, err := r.BuildDate(ctx, day, review.BuildOptions{Rebuild: true})
	require.NoError(t, err)
	require.True(t, rep.Written)

	got := stored(t, d, day)
	require.NotNil(t, got)
	assert.Equal(t, friction.RulesVersion, got.RulesVersion)
	for _, secretBody := range []string{fullKey, cutKey[4:9], workCutRaw[4:9], workCutJSON[4:9]} {
		assert.NotContains(t, string(got.SnapshotJSON), secretBody)
		assert.NotContains(t, string(got.Markdown), secretBody)
	}
	assert.NotContains(t, string(got.Markdown), "shortval")
	assert.NotContains(t, string(review.RedactDigestMarkdown(got.SnapshotJSON, got.Markdown)), "shortval")
	assert.Contains(t, string(got.Markdown), "--password …`\n")
	require.NoError(t, r.Rerender(ctx, day))
	rebuilt := stored(t, d, day)
	require.NotNil(t, rebuilt)
	assert.NotContains(t, string(rebuilt.Markdown), "shortval")
	assert.Contains(t, string(got.SnapshotJSON), "AKIA…3R2Q")
	assert.Contains(t, string(got.SnapshotJSON), "AKIA…"+friction.TruncatedMarker)

	patterns, _, err := d.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	require.Len(t, patterns, 1, "v11 and current-rules sessions must share one pattern identity")
	assert.Equal(t, v11Finding.Fingerprint, patterns[0].Fingerprint)
	assert.Equal(t, 2, patterns[0].SessionCount)
	assert.NotContains(t, patterns[0].Title, fullKey)
}
