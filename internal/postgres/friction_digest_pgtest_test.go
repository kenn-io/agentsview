//go:build pgtest

package postgres

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/friction"
)

// This contract also runs against CockroachDB through TEST_PG_URL. It needs
// only the existing replica session tables and the new digest tables.
func TestFrictionSessionVersionPreventsStaleSave(t *testing.T) {
	t.Parallel()
	const schema = "agentsview_friction_version_test"
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close()) })
	_, err = pg.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	// The first two core statements create sync_metadata and sessions. Commit
	// each DDL statement independently, as CockroachDB schema changes require.
	statements := append(strings.Split(coreDDL, ";\n")[:2], strings.Split(frictionReviewDDL, ";\n")...)
	for _, statement := range statements {
		if strings.TrimSpace(statement) != "" {
			_, err = pg.ExecContext(ctx, statement)
			require.NoError(t, err)
		}
	}
	store := &Store{pg: pg}
	store.DetectFrictionAvailability(ctx)
	require.True(t, store.FrictionAvailable())
	_, err = pg.ExecContext(ctx, `INSERT INTO sessions (id, machine, project, agent, ended_at, friction_rules_version)
		VALUES ('session', 'machine', 'project', 'claude', '2026-09-15T12:00:00Z', 'friction-v1')`)
	require.NoError(t, err)
	subjects, err := store.FrictionSubjectsForDate(ctx, "2026-09-15", time.UTC, false)
	require.NoError(t, err)
	require.Len(t, subjects, 1)
	_, err = pg.ExecContext(ctx, `UPDATE sessions SET ended_at = '2026-09-16T12:00:00Z' WHERE id = 'session'`)
	require.NoError(t, err)
	digest := frictiondb.FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", BuiltAt: time.Now(), Revision: 1,
		SnapshotJSON: []byte("{}"), SummaryJSON: []byte("{}"), Markdown: []byte("digest"), SessionsScanned: 1,
	}
	members := []frictiondb.FrictionDigestSubject{{
		SubjectID: "session", Date: digest.Date,
		SubjectKind: friction.SubjectSession, SessionVersion: subjects[0].SessionVersion,
	}}
	err = store.SaveFrictionDigest(ctx, digest, members, nil)
	require.ErrorIs(t, err, frictiondb.ErrFrictionSubjectsChanged)
	stored, err := store.GetFrictionDigest(ctx, digest.Date)
	require.NoError(t, err)
	assert.Nil(t, stored)
	subjects, err = store.FrictionSubjectsForDate(ctx, "2026-09-16", time.UTC, false)
	require.NoError(t, err)
	require.Len(t, subjects, 1)
	digest.Date = "2026-09-16"
	members[0].Date, members[0].SessionVersion = digest.Date, subjects[0].SessionVersion
	require.NoError(t, store.SaveFrictionDigest(ctx, digest, members, nil))
	stored, err = store.GetFrictionDigest(ctx, digest.Date)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, 1, stored.SessionsScanned)
}

type frictionReviewStore interface {
	ListFrictionPatterns(context.Context, frictiondb.FrictionPatternFilter) ([]frictiondb.FrictionPattern, string, error)
	FrictionSubjectsForDate(ctx context.Context, date string, loc *time.Location, includeDigested bool) ([]frictiondb.FrictionSubject, error)
	FrictionFindingsForSubjects(ctx context.Context, ids []string) ([]db.FrictionFinding, error)
	SaveFrictionDigest(ctx context.Context, d frictiondb.FrictionDigest, s []frictiondb.FrictionDigestSubject, p []frictiondb.FrictionPatternUpdate) error
	GetFrictionDigest(ctx context.Context, date string) (*frictiondb.FrictionDigest, error)
	LatestFrictionDigestDate(ctx context.Context) (string, error)
	FrictionDigestDates(ctx context.Context, first, last string) ([]string, error)
	EarliestSessionDate(ctx context.Context, loc *time.Location) (string, error)
	UpdateFrictionDigestRender(ctx context.Context, date string, md, summary []byte, revision int) error
}

func openFrictionParityStores(t *testing.T) (*archivedb.DB, *Store) {
	t.Helper()
	const schema = "agentsview_friction_digest_test"
	pgURL := testPGSchemaURL(t, schema)
	fresh := takeFreshSchemaCopy(t, pgURL, schema)
	if !fresh {
		cleanNamedPGSchema(t, pgURL, schema)
	}
	ctx := t.Context()
	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pg.Close() })
	if !fresh {
		require.NoError(t, EnsureSchema(ctx, pg, schema))
	}

	local, err := archivedb.Wrap(db.Open(ctx, filepath.Join(t.TempDir(), "local.db")))
	require.NoError(t, err)
	t.Cleanup(func() { _ = local.Close() })
	seed := func(id, ended string, parent *string) {
		s := db.Session{
			ID: id, Project: "p", Machine: "machine", Agent: "claude",
			EndedAt: &ended, MessageCount: 1, UserMessageCount: 1, ParentSessionID: parent,
		}
		if parent != nil {
			s.RelationshipType = "subagent"
		}
		require.NoError(t, local.UpsertSession(ctx, s))
		require.NoError(t, local.InsertMessages(ctx, []db.Message{{
			SessionID: id, Ordinal: 0,
			Role: "user", Content: "hi", ContentLength: 2, Timestamp: ended,
		}}))
		occurred := time.Date(2026, 9, 15, 1, 0, 0, 0, time.UTC)
		require.NoError(t, local.UpdateSessionSignals(ctx, id, db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{Findings: []db.FrictionFinding{{
			SessionID: id, Kind: "deferral", Detector: "deferral", MessageOrdinal: new(0),
			Label: "next session", Text: "t", Title: "[friction/deferral] " + id + ": next session",
			Fingerprint: "fl1:" + id, OccurredAt: &occurred, Seq: 0, RulesVersion: friction.RulesVersion,
		}}, RulesVersion: friction.RulesVersion, Hash: "h-" + id}}))
	}
	seed("a", "2026-09-15T01:00:00Z", nil)
	root := "a"
	seed("b", "2026-09-15T23:30:00Z", &root)
	seed("c", "2026-09-16T00:30:00Z", nil)
	seed("excluded", "2026-09-15T02:00:00Z", nil)
	require.NoError(t, local.UpdateSessionSignals(ctx, "excluded", db.SessionSignalUpdate{Friction: &db.SessionFrictionUpdate{Findings: nil, RulesVersion: friction.SkippedRulesVersion, Hash: "h-excluded"}}))

	syncer := &Sync{pg: pg, local: local, machine: "machine", schema: schema, schemaDone: true}
	_, err = syncer.Push(ctx, true, nil)
	require.NoError(t, err)

	store, err := NewStore(t.Context(), pgURL, schema, true)
	require.NoError(t, err)
	store.DetectFrictionAvailability(ctx)
	t.Cleanup(func() { _ = store.Close() })
	return local, store
}

func TestFrictionReviewStoreParity(t *testing.T) {
	t.Parallel()
	local, pgStore := openFrictionParityStores(t)
	for name, s := range map[string]frictionReviewStore{"sqlite": local, "postgres": pgStore} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			subjects, err := s.FrictionSubjectsForDate(ctx, "2026-09-15", time.UTC, false)
			require.NoError(t, err)
			ids := []string{}
			for _, sub := range subjects {
				ids = append(ids, sub.SubjectID)
				if sub.SubjectID == "b" {
					assert.True(t, sub.IsSubAgent)
				}
				if sub.SubjectID == "excluded" {
					assert.Equal(t, friction.SkippedRulesVersion, sub.RulesVersion)
				} else {
					assert.Equal(t, friction.RulesVersion, sub.RulesVersion)
				}
			}
			assert.ElementsMatch(t, []string{"a", "b", "excluded"}, ids)

			findings, err := s.FrictionFindingsForSubjects(ctx, []string{"b", "a"})
			require.NoError(t, err)
			require.Len(t, findings, 2)
			assert.Equal(t, "a", findings[0].SessionID)
			assert.Equal(t, "next session", findings[0].Label)

			earliest, err := s.EarliestSessionDate(ctx, time.UTC)
			require.NoError(t, err)
			assert.Equal(t, "2026-09-15", earliest)

			sigA := friction.Signal{
				Kind: friction.KindDeferral, SubjectID: "a", SubjectKind: friction.SubjectSession,
				Detector: "deferral", Label: "next session", Text: "t", Ordinal: new(0),
			}
			fpA := sigA.Fingerprint()
			snap1, err := friction.EncodeStoredSnapshot(friction.StoredSnapshot{
				Date: "2026-09-15", Timezone: "UTC", RulesVersion: "friction-v1",
				SessionsScanned: 2, Signals: []friction.Signal{sigA},
				Counted: []friction.PatternSubject{{Fingerprint: fpA, SubjectID: "a"}},
			})
			require.NoError(t, err)
			d := frictiondb.FrictionDigest{
				Date: "2026-09-15", Timezone: "UTC", RulesVersion: "friction-v1",
				BuiltAt: time.Date(2026, 9, 22, 1, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 2,
				SnapshotJSON: snap1, SummaryJSON: []byte("{}\n"),
				Markdown: []byte("md\n"), MarkdownSHA256: "abc", RunID: "run-1",
			}
			pats := []frictiondb.FrictionPatternUpdate{
				{Fingerprint: fpA, Kind: "deferral", Title: sigA.Title(), Date: "2026-09-15", SubjectID: "a", Ordinal: new(0), Occurrences: 1},
			}
			require.NoError(t, s.SaveFrictionDigest(ctx, d,
				[]frictiondb.FrictionDigestSubject{{SubjectID: "a", Date: "2026-09-15", SubjectKind: friction.SubjectSession}}, pats))
			require.ErrorIs(t, s.SaveFrictionDigest(ctx, d, nil, pats), frictiondb.ErrFrictionDigestConflict)
			got, err := s.GetFrictionDigest(ctx, "2026-09-15")
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, d, *got)

			otherDate := d
			otherDate.Date = "2026-09-16"
			require.ErrorIs(t, s.SaveFrictionDigest(ctx, otherDate,
				[]frictiondb.FrictionDigestSubject{
					{SubjectID: "b", Date: "2026-09-16", SubjectKind: friction.SubjectSession},
					{SubjectID: "a", Date: "2026-09-16", SubjectKind: friction.SubjectSession},
				}, pats), frictiondb.ErrFrictionMembershipConflict)
			loser, err := s.GetFrictionDigest(ctx, "2026-09-16")
			require.NoError(t, err)
			assert.Nil(t, loser, "the cross-date conflict rolls back the digest and all memberships")

			after, err := s.FrictionSubjectsForDate(ctx, "2026-09-15", time.UTC, false)
			require.NoError(t, err)
			require.Len(t, after, 2)
			assert.ElementsMatch(t, []string{"b", "excluded"}, []string{after[0].SubjectID, after[1].SubjectID})

			latest, err := s.LatestFrictionDigestDate(ctx)
			require.NoError(t, err)
			assert.Equal(t, "2026-09-15", latest)
			dates, err := s.FrictionDigestDates(ctx, "2026-09-15", "2026-09-21")
			require.NoError(t, err)
			assert.Equal(t, []string{"2026-09-15"}, dates)
			dates, err = s.FrictionDigestDates(ctx, "2026-09-16", "2026-09-21")
			require.NoError(t, err)
			assert.Empty(t, dates)
			require.NoError(t, s.UpdateFrictionDigestRender(ctx, "2026-09-15", []byte("md2\n"), []byte("{}\n"), 2))
			require.ErrorIs(t, s.UpdateFrictionDigestRender(ctx, "2026-09-15", []byte("x"), []byte("{}"), 2), frictiondb.ErrFrictionDigestConflict)
			missing, err := s.GetFrictionDigest(ctx, "2020-01-01")
			require.NoError(t, err)
			assert.Nil(t, missing)

			if name == "sqlite" {
				_, err = local.Writer().ExecContext(ctx, `UPDATE friction_findings SET message_ordinal = 11 WHERE session_id = 'a'`)
			} else {
				_, err = pgStore.pg.ExecContext(ctx, `UPDATE friction_findings SET message_ordinal = 11 WHERE session_id = 'a'`)
			}
			require.NoError(t, err)
			sigA.Ordinal = new(11)
			snap3, err := friction.EncodeStoredSnapshot(friction.StoredSnapshot{
				Date: "2026-09-15", Timezone: "UTC", RulesVersion: "friction-v1",
				SessionsScanned: 2, Signals: []friction.Signal{sigA},
				Counted: []friction.PatternSubject{{Fingerprint: fpA, SubjectID: "a"}},
			})
			require.NoError(t, err)
			d.Revision = 3
			d.SnapshotJSON = snap3
			pats[0].Occurrences, pats[0].Ordinal = 0, new(11)
			require.NoError(t, s.SaveFrictionDigest(ctx, d,
				[]frictiondb.FrictionDigestSubject{{SubjectID: "a", Date: d.Date, SubjectKind: friction.SubjectSession}}, pats))
			rows, _, err := s.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{})
			require.NoError(t, err)
			require.Len(t, rows, 1)
			assert.Equal(t, new(11), rows[0].LastOrdinal)
			assert.Equal(t, 1, rows[0].SessionCount)
			assert.Equal(t, 1, rows[0].OccurrenceCount)
		})
	}
}

func TestFrictionSubjectsSeekActivityAndMembership(t *testing.T) {
	t.Parallel()
	_, store := openFrictionParityStores(t)
	_, err := store.pg.ExecContext(t.Context(), `INSERT INTO friction_digest_sessions(subject_id, date, subject_kind)
  VALUES ('c', '2026-09-15', 'session')`)
	require.NoError(t, err)
	for _, history := range []int{1, 1024} {
		_, err = store.pg.ExecContext(t.Context(), `INSERT INTO sessions(id, project, machine, agent, ended_at, friction_rules_version)
   SELECT 'old-'||n, 'project', 'machine', 'claude', '2000-01-01T12:00:00Z', 'friction-v1'
   FROM generate_series(1,$1::int)n ON CONFLICT DO NOTHING`, history)
		require.NoError(t, err)
		_, err = store.pg.ExecContext(t.Context(), `ANALYZE sessions; ANALYZE friction_digest_sessions`)
		require.NoError(t, err)
		for _, rebuild := range []bool{false, true} {
			subjects, err := store.FrictionSubjectsForDate(t.Context(), "2026-09-15", time.UTC, rebuild)
			require.NoError(t, err)
			var ids []string
			for _, sub := range subjects {
				ids = append(ids, sub.SubjectID)
			}
			want := []string{"a", "b", "excluded"}
			if rebuild {
				want = append(want, "c")
			}
			assert.ElementsMatch(t, want, ids)
			for _, mode := range []string{"force_custom_plan", "force_generic_plan"} {
				t.Run(fmt.Sprintf("%d/%t/%s", history, rebuild, mode), func(t *testing.T) {
					tx, err := store.DB().BeginTx(t.Context(), nil)
					require.NoError(t, err)
					defer tx.Rollback()
					_, err = tx.ExecContext(t.Context(), `SET LOCAL plan_cache_mode=`+mode)
					require.NoError(t, err)
					_, err = tx.ExecContext(t.Context(), `PREPARE friction_subjects(timestamptz,timestamptz,bool,text) AS `+fmt.Sprintf(frictionSubjectsSQL, "xmin"))
					require.NoError(t, err)
					var encoded []byte
					err = tx.QueryRowContext(t.Context(), fmt.Sprintf(`EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) EXECUTE friction_subjects('2026-09-15T00:00:00Z','2026-09-16T00:00:00Z',%t,'2026-09-15')`, rebuild)).Scan(&encoded)
					require.NoError(t, err)
					_, err = tx.ExecContext(t.Context(), `DEALLOCATE friction_subjects`)
					require.NoError(t, err)
					var plans []struct{ Plan map[string]any }
					require.NoError(t, json.Unmarshal(encoded, &plans))
					require.Len(t, plans, 1)
					var visit func(map[string]any)
					visit = func(node map[string]any) {
						if node["Relation Name"] == "sessions" {
							rows, _ := node["Actual Rows"].(float64)
							removed, _ := node["Rows Removed by Filter"].(float64)
							assert.LessOrEqual(t, rows+removed, float64(8), "unchanged history was scanned: %v", node)
						}
						if children, ok := node["Plans"].([]any); ok {
							for _, child := range children {
								visit(child.(map[string]any))
							}
						}
					}
					visit(plans[0].Plan)
				})
			}
		}
	}
}
