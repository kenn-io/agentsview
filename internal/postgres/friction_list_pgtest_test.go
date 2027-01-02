//go:build pgtest

package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/frictiondb"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/friction"
	"go.kenn.io/agentsview/internal/friction/filing"
	"go.kenn.io/agentsview/internal/kata"
	"go.kenn.io/agentsview/internal/kata/katatest"
	"go.kenn.io/agentsview/internal/storage"
)

type frictionFixtureFinding struct {
	sid, kind, detector, fp string
	seq                     int
	ord                     *int
}

var frictionFixtureFindings = []frictionFixtureFinding{
	{"claude:s1", "correction", "correction.coding", "fl1:aaa", 0, new(3)},
	{"claude:s1", "error", "error", "fl1:bbb", 1, new(5)},
	{"claude:s2", "pattern", "pattern.retry_loop", "fl1:ccc", 0, nil},
	{"claude:gone", "error", "error", "fl1:bbb", 0, new(1)},
}

var frictionFixtureAt = time.Date(2026, 9, 14, 10, 0, 0, 0, time.UTC)

func frictionFixtureDigests() []struct {
	d        frictiondb.FrictionDigest
	subject  string
	patterns []frictiondb.FrictionPatternUpdate
} {
	built := time.Date(2026, 9, 15, 1, 0, 0, 0, time.UTC)
	mk := func(date string) frictiondb.FrictionDigest {
		return frictiondb.FrictionDigest{
			Date: date, Timezone: "UTC", RulesVersion: "friction-v1",
			BuiltAt: built, Revision: 1, SessionsScanned: 1,
			SnapshotJSON: []byte("{}"), SummaryJSON: []byte("{}\n"),
			Markdown:       []byte("# Friction Log — " + date + "\n"),
			MarkdownSHA256: "sha-" + date, RunID: "run-" + date,
		}
	}
	return []struct {
		d        frictiondb.FrictionDigest
		subject  string
		patterns []frictiondb.FrictionPatternUpdate
	}{
		{mk("2026-09-13"), "claude:s2", []frictiondb.FrictionPatternUpdate{
			{Fingerprint: "fl1:ccc", Kind: "pattern", Title: "ccc", Date: "2026-09-13", SubjectID: "claude:s2", Occurrences: 1},
		}},
		{mk("2026-09-14"), "claude:s1", []frictiondb.FrictionPatternUpdate{
			{Fingerprint: "fl1:aaa", Kind: "correction", Title: "aaa", Date: "2026-09-14", SubjectID: "claude:s1", Ordinal: new(3), Occurrences: 1},
			{Fingerprint: "fl1:bbb", Kind: "error", Title: "bbb", Date: "2026-09-14", SubjectID: "claude:s1", Ordinal: new(5), Occurrences: 2},
		}},
	}
}

func seedFrictionSQLite(t *testing.T) *archivedb.DB {
	t.Helper()
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()
	bySession := map[string][]db.FrictionFinding{}
	for _, f := range frictionFixtureFindings {
		dbtest.SeedSession(t, d, f.sid, "proj")
		bySession[f.sid] = append(bySession[f.sid], db.FrictionFinding{
			SessionID: f.sid, Kind: f.kind, Detector: f.detector,
			MessageOrdinal: f.ord, Title: "[friction/" + f.kind + "] " + f.sid,
			Fingerprint: f.fp, OccurredAt: &frictionFixtureAt, Seq: f.seq,
			RulesVersion: "friction-v1",
		})
	}
	for sid, rows := range bySession {
		require.NoError(t, d.UpdateSessionSignals(ctx, sid, db.SessionSignalUpdate{
			Friction: &db.SessionFrictionUpdate{Findings: rows, RulesVersion: "friction-v1", Hash: "hash-" + sid},
		}))
	}
	require.NoError(t, d.SoftDeleteSession(ctx, "claude:gone"))
	for _, dg := range frictionFixtureDigests() {
		require.NoError(t, d.SaveFrictionDigest(ctx, dg.d,
			[]frictiondb.FrictionDigestSubject{{SubjectID: dg.subject, Date: dg.d.Date, SubjectKind: "session"}},
			dg.patterns))
	}
	return d
}

func seedFrictionPG(t *testing.T, store *Store) {
	t.Helper()
	pg := store.DB()
	ctx := t.Context()
	for _, table := range []string{"friction_findings", "friction_digest_sessions", "friction_digest_skipped_sessions", "friction_patterns", "friction_digests", "friction_issue_links", "friction_filing_state"} {
		_, err := pg.ExecContext(ctx, "DELETE FROM "+table)
		require.NoError(t, err, table)
	}
	seen := map[string]bool{}
	for _, f := range frictionFixtureFindings {
		if !seen[f.sid] {
			seen[f.sid] = true
			_, err := pg.ExecContext(ctx, `DELETE FROM sessions WHERE id = $1`, f.sid)
			require.NoError(t, err)
			var deleted any
			if f.sid == "claude:gone" {
				deleted = frictionFixtureAt
			}
			_, err = pg.ExecContext(ctx, `
				INSERT INTO sessions (id, machine, project, agent, first_message,
					message_count, user_message_count, deleted_at)
				VALUES ($1, 'test-machine', 'proj', 'claude', 'test', 1, 0, $2)`,
				f.sid, deleted)
			require.NoError(t, err, "insert session %s", f.sid)
		}
		_, err := pg.ExecContext(ctx, `
			INSERT INTO friction_findings (session_id, kind, detector,
				message_ordinal, call_index, tool_name, label, text, evidence,
				title, fingerprint, occurred_at, seq, rules_version)
			VALUES ($1,$2,$3,$4,NULL,'','','','',$5,$6,$7,$8,'friction-v1')`,
			f.sid, f.kind, f.detector, f.ord, "[friction/"+f.kind+"] "+f.sid,
			f.fp, frictionFixtureAt, f.seq)
		require.NoError(t, err, "insert finding")
	}
	for _, dg := range frictionFixtureDigests() {
		require.NoError(t, store.SaveFrictionDigest(ctx, dg.d,
			[]frictiondb.FrictionDigestSubject{{SubjectID: dg.subject, Date: dg.d.Date, SubjectKind: "session"}},
			dg.patterns))
	}
}

func TestFrictionListParity(t *testing.T) {
	t.Parallel()
	pgURL := testPGStoreURL(t)
	ensureStoreSchema(t, pgURL)
	store, err := NewStore(t.Context(), pgURL, testSchema, true)
	require.NoError(t, err)
	defer store.Close()
	seedFrictionPG(t, store)
	local := seedFrictionSQLite(t)
	ctx := t.Context()

	findingFilters := map[string]frictiondb.FrictionFindingFilter{
		"all":         {},
		"kind":        {Kind: "error"},
		"session":     {SessionID: "claude:s2"},
		"fingerprint": {Fingerprint: "fl1:bbb"},
		"date":        {Date: "2026-09-14"},
		"page_one":    {Limit: 2},
		"page_two":    {Limit: 2, Cursor: "2"},
	}
	for name, f := range findingFilters {
		t.Run("findings_"+name, func(t *testing.T) {
			want, wantNext, err := local.ListFrictionFindings(ctx, f)
			require.NoError(t, err)
			got, gotNext, err := store.ListFrictionFindings(ctx, f)
			require.NoError(t, err)
			require.Len(t, got, len(want))
			for i := range want {
				require.NotNil(t, got[i].OccurredAt)
				assert.True(t, want[i].OccurredAt.Equal(*got[i].OccurredAt))
				want[i].OccurredAt, got[i].OccurredAt = nil, nil
			}
			assert.Equal(t, want, got)
			assert.Equal(t, wantNext, gotNext)
		})
	}

	for name, rng := range map[string][2]string{"all": {"", ""}, "from": {"2026-09-14", ""}, "to": {"", "2026-09-13"}} {
		t.Run("digests_"+name, func(t *testing.T) {
			want, err := local.ListFrictionDigests(ctx, rng[0], rng[1])
			require.NoError(t, err)
			got, err := store.ListFrictionDigests(ctx, rng[0], rng[1])
			require.NoError(t, err)
			require.Len(t, got, len(want))
			for i := range want {
				assert.True(t, want[i].BuiltAt.Equal(got[i].BuiltAt))
				want[i].BuiltAt, got[i].BuiltAt = time.Time{}, time.Time{}
			}
			assert.Equal(t, want, got)
		})
	}

	// Both stores join the same link into pattern reads.
	link := frictiondb.FrictionIssueLink{
		Fingerprint: "fl1:aaa", KataInstanceUID: "01J00000000000000000000009",
		KataProjectUID: "01J00000000000000000000001", IssueUID: "01J0ABCDEF0000000000000001",
		QualifiedID: "agentsview#f001", WebURL: "https://kata.example.test/issues/f001",
		Source: frictiondb.FrictionIssueSourceCreated, LinkedAt: time.Date(2026, 9, 15, 8, 0, 0, 0, time.UTC),
	}
	require.NoError(t, local.SaveFrictionIssueLink(ctx, link))
	store.DetectFrictionAvailability(ctx)
	assert.True(t, store.FrictionIssueLinksWritable())
	require.NoError(t, store.SaveFrictionIssueLink(ctx, link))
	failed, next := time.Date(2026, 9, 15, 9, 0, 0, 0, time.UTC), time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)
	retry := frictiondb.FrictionFilingState{
		Fingerprint: "fl1:ccc", State: frictiondb.FrictionFilingRetry, Attempts: 1,
		FirstFailedAt: &failed, NextAttemptAt: &next, LastError: "kata: HTTP 503", UpdatedAt: failed,
	}
	require.NoError(t, local.SaveFrictionFilingState(ctx, retry))
	require.NoError(t, store.SaveFrictionFilingState(ctx, retry))

	patternFilters := map[string]frictiondb.FrictionPatternFilter{
		"all":             {},
		"kind":            {Kind: "pattern"},
		"since":           {Since: "2026-09-14"},
		"page":            {Limit: 1},
		"fingerprints":    {Fingerprints: []string{"fl1:ccc", "fl1:aaa", "fl1:missing"}},
		"no_fingerprints": {Fingerprints: []string{}},
		"min_sessions":    {MinSessions: 2},
	}
	for name, f := range patternFilters {
		t.Run("patterns_"+name, func(t *testing.T) {
			want, wantNext, err := local.ListFrictionPatterns(ctx, f)
			require.NoError(t, err)
			got, gotNext, err := store.ListFrictionPatterns(ctx, f)
			require.NoError(t, err)
			assert.Equal(t, want, got)
			assert.Equal(t, wantNext, gotNext)
		})
	}

	t.Run("bad_cursor", func(t *testing.T) {
		_, _, err := store.ListFrictionFindings(ctx, frictiondb.FrictionFindingFilter{Cursor: "nope"})
		require.ErrorIs(t, err, listingdb.ErrInvalidCursor)
	})

	t.Run("issue_link_replace_and_delete", func(t *testing.T) {
		manual := link
		manual.IssueUID, manual.QualifiedID, manual.Source = "01J0ABCDEF0000000000000002", "agentsview#f002", frictiondb.FrictionIssueSourceManual
		for name, s := range map[string]interface {
			frictiondb.FrictionReader
			frictiondb.FrictionIssueLinkWriter
		}{"sqlite": local, "postgres": store} {
			require.NoError(t, s.SaveFrictionIssueLink(ctx, manual), name)
			rows, _, err := s.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{"fl1:aaa"}})
			require.NoError(t, err, name)
			require.Len(t, rows, 1, name)
			assert.Equal(t, &manual, rows[0].Issue, name)

			found := manual
			found.IssueUID, found.QualifiedID, found.Source = "01J0ABCDEF0000000000000003", "agentsview#f003", frictiondb.FrictionIssueSourceFound
			got, err := s.AddFrictionIssueLink(ctx, found)
			require.NoError(t, err, name)
			assert.Equal(t, manual, got, "%s: adding keeps the link a person chose", name)

			removed, err := s.DeleteFrictionIssueLink(ctx, "fl1:aaa")
			require.NoError(t, err, name)
			assert.True(t, removed, name)
			removed, err = s.DeleteFrictionIssueLink(ctx, "fl1:aaa")
			require.NoError(t, err, name)
			assert.False(t, removed, name)
			rows, _, err = s.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{"fl1:aaa"}})
			require.NoError(t, err, name)
			assert.Nil(t, rows[0].Issue, name)
			got, err = s.AddFrictionIssueLink(ctx, found)
			require.NoError(t, err, name)
			assert.Equal(t, found, got, "%s: adding to an unlinked pattern saves it", name)
			_, err = s.DeleteFrictionIssueLink(ctx, "fl1:aaa")
			require.NoError(t, err, name)
		}
	})

	t.Run("automatic_writes_keep_what_a_person_did", func(t *testing.T) {
		auto := link
		auto.Fingerprint, auto.Source = "fl1:bbb", frictiondb.FrictionIssueSourceCreated
		failed := frictiondb.FrictionFilingState{
			Fingerprint: "fl1:bbb", State: frictiondb.FrictionFilingRetry, Attempts: 1, UpdatedAt: link.LinkedAt,
		}
		for name, s := range map[string]interface {
			frictiondb.FrictionReader
			frictiondb.FrictionIssueLinkWriter
		}{"sqlite": local, "postgres": store} {
			require.NoError(t, s.SaveFrictionIssueLink(ctx, auto), name)
			removed, err := s.DeleteFrictionIssueLink(ctx, "fl1:bbb")
			require.NoError(t, err, name)
			require.True(t, removed, name)
			rows, _, err := s.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{"fl1:bbb"}})
			require.NoError(t, err, name)
			require.NotNil(t, rows[0].Filing, name)
			assert.Equal(t, frictiondb.FrictionFilingPaused, rows[0].Filing.State, "%s: unlinking pauses", name)

			_, linked, err := s.AddFrictionIssueLinkUnlessPaused(ctx, auto)
			require.NoError(t, err, name)
			assert.False(t, linked, "%s: automatic filing leaves a paused pattern unlinked", name)
			require.NoError(t, s.SaveFrictionFilingState(ctx, failed), name)
			rows, _, err = s.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{"fl1:bbb"}})
			require.NoError(t, err, name)
			assert.Nil(t, rows[0].Issue, name)
			assert.Equal(t, frictiondb.FrictionFilingPaused, rows[0].Filing.State, "%s: a failure does not replace the pause", name)

			_, err = s.AddFrictionIssueLink(ctx, auto)
			require.NoError(t, err, name)
			require.NoError(t, s.SaveFrictionFilingState(ctx, failed), name)
			rows, _, err = s.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{"fl1:bbb"}})
			require.NoError(t, err, name)
			assert.NotNil(t, rows[0].Issue, "%s: filing by hand resumes", name)
			assert.Nil(t, rows[0].Filing, "%s: no failure state beside a link", name)
			_, err = s.DeleteFrictionIssueLink(ctx, "fl1:bbb")
			require.NoError(t, err, name)
		}
	})

	t.Run("retry_filter", func(t *testing.T) {
		f := frictiondb.FrictionPatternFilter{FilingState: frictiondb.FrictionFilingRetry}
		want, _, err := local.ListFrictionPatterns(ctx, f)
		require.NoError(t, err)
		got, _, err := store.ListFrictionPatterns(ctx, f)
		require.NoError(t, err)
		require.Len(t, want, 1)
		assert.Equal(t, "fl1:ccc", want[0].Fingerprint)
		assert.Equal(t, want, got)
	})

	t.Run("linking_clears_filing_state", func(t *testing.T) {
		ccc := link
		ccc.Fingerprint = "fl1:ccc"
		for name, s := range map[string]interface {
			frictiondb.FrictionReader
			frictiondb.FrictionIssueLinkWriter
		}{"sqlite": local, "postgres": store} {
			rows, _, err := s.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{"fl1:ccc"}})
			require.NoError(t, err, name)
			require.Len(t, rows, 1, name)
			assert.Equal(t, &retry, rows[0].Filing, name)

			require.NoError(t, s.SaveFrictionIssueLink(ctx, ccc), name)
			rows, _, err = s.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{"fl1:ccc"}})
			require.NoError(t, err, name)
			assert.Equal(t, &ccc, rows[0].Issue, name)
			assert.Nil(t, rows[0].Filing, name)
		}
	})
}

// A read-only serve role cannot add the Kata link and filing-state tables
// to a schema that predates them; pattern reads must still work.
func TestFrictionPatternsReadWithoutTheLinksTable(t *testing.T) {
	t.Parallel()
	const schema = "agentsview_friction_nolinks_test"
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()
	pg, err := Open(ctx, pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close()) })
	_, err = pg.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	statements := append(strings.Split(coreDDL, ";\n")[:2], strings.Split(frictionReviewDDL, ";\n")...)
	for _, statement := range statements {
		if strings.TrimSpace(statement) != "" {
			_, err = pg.ExecContext(ctx, statement)
			require.NoError(t, err)
		}
	}
	for _, table := range []string{"friction_issue_links", "friction_filing_state"} {
		_, err = pg.ExecContext(ctx, "DROP TABLE "+table)
		require.NoError(t, err)
	}
	_, err = pg.ExecContext(ctx, `INSERT INTO friction_patterns (fingerprint, kind, title,
		first_seen_date, last_seen_date, occurrence_count, session_count, last_subject_id)
		VALUES ('fl1:aaa', 'error', 't', '2026-09-14', '2026-09-14', 2, 1, 's')`)
	require.NoError(t, err)
	// A direct store, as friction patterns --pg opens one, runs no startup
	// probe.
	store := &Store{pg: pg, ownedDB: pg}

	rows, _, err := store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "fl1:aaa", rows[0].Fingerprint)
	assert.Nil(t, rows[0].Issue)
	assert.Nil(t, rows[0].Filing)
	store.DetectFrictionAvailability(ctx)
	assert.False(t, store.FrictionIssueLinksWritable(), "filing refuses before contacting Kata")

	// Once a migration adds the tables, the same store reads links.
	for _, statement := range strings.Split(frictionReviewDDL, ";\n") {
		if strings.Contains(statement, "friction_issue_links") || strings.Contains(statement, "friction_filing_state") {
			_, err = pg.ExecContext(ctx, statement)
			require.NoError(t, err)
		}
	}
	link := frictiondb.FrictionIssueLink{
		Fingerprint: "fl1:aaa", KataInstanceUID: "i", KataProjectUID: "p", IssueUID: "u",
		QualifiedID: "agentsview#f001", Source: frictiondb.FrictionIssueSourceManual,
		LinkedAt: time.Date(2026, 9, 15, 8, 0, 0, 0, time.UTC),
	}
	store.DetectFrictionAvailability(ctx)
	assert.True(t, store.FrictionIssueLinksWritable())
	require.NoError(t, store.SaveFrictionIssueLink(ctx, link))
	rows, _, err = store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, &link, rows[0].Issue)
	assert.Nil(t, rows[0].Filing)
}

// Filing needs every link and filing-state write: the replacing saves' ON
// CONFLICT DO UPDATE needs UPDATE, and unlinking and linking need DELETE. A role missing any of them must
// fail the probe, or filing creates a Kata issue it cannot record.
func TestFrictionIssueLinkProbeNeedsEveryWritePrivilege(t *testing.T) {
	t.Parallel()
	const schema = "agentsview_friction_privs_test"
	const role = "agentsview_friction_link_writer"
	const password = "agentsview_friction_link_writer_pw"
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()
	pg, err := Open(ctx, pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = pg.ExecContext(context.WithoutCancel(ctx), "DROP OWNED BY "+role)
		_, _ = pg.ExecContext(context.WithoutCancel(ctx), "DROP ROLE IF EXISTS "+role)
		cleanNamedPGSchema(t, pgURL, schema)
		require.NoError(t, pg.Close())
	})
	_, err = pg.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	for _, statement := range append(strings.Split(coreDDL, ";\n")[:2], strings.Split(frictionReviewDDL, ";\n")...) {
		if strings.TrimSpace(statement) != "" {
			_, err = pg.ExecContext(ctx, statement)
			require.NoError(t, err)
		}
	}
	_, _ = pg.ExecContext(ctx, "DROP OWNED BY "+role)
	_, _ = pg.ExecContext(ctx, "DROP ROLE IF EXISTS "+role)
	_, err = pg.ExecContext(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD '"+password+"'")
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, "GRANT USAGE ON SCHEMA "+schema+" TO "+role)
	require.NoError(t, err)
	roleURL, err := url.Parse(pgURL)
	require.NoError(t, err)
	roleURL.User = url.UserPassword(role, password)

	for _, tt := range []struct {
		privileges string
		writable   bool
	}{
		{privileges: "SELECT, INSERT"},
		{privileges: "SELECT, INSERT, UPDATE"},
		{privileges: "SELECT, INSERT, UPDATE, DELETE", writable: true},
	} {
		t.Run(tt.privileges, func(t *testing.T) {
			// Every link write first locks the pattern's row.
			_, err := pg.ExecContext(ctx, "GRANT SELECT, UPDATE ON "+schema+".friction_patterns TO "+role)
			require.NoError(t, err)
			for _, table := range []string{"friction_issue_links", "friction_filing_state"} {
				_, err := pg.ExecContext(ctx, "REVOKE ALL ON "+schema+"."+table+" FROM "+role)
				require.NoError(t, err)
				_, err = pg.ExecContext(ctx, "GRANT "+tt.privileges+" ON "+schema+"."+table+" TO "+role)
				require.NoError(t, err)
			}
			rolePG, err := Open(ctx, roleURL.String(), schema, true)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, rolePG.Close()) })
			store := &Store{pg: rolePG, ownedDB: rolePG}
			store.DetectFrictionAvailability(ctx)
			assert.Equal(t, tt.writable, store.FrictionIssueLinksWritable())
		})
	}
}

// An insert-only link save that waits on a competing, uncommitted insert
// must return the competitor's link once it commits.
func TestAddFrictionIssueLinkReturnsAConcurrentWinner(t *testing.T) {
	t.Parallel()
	const schema = "agentsview_friction_race_test"
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()
	pg, err := Open(ctx, pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close()) })
	_, err = pg.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	for _, statement := range append(strings.Split(coreDDL, ";\n")[:2], strings.Split(frictionReviewDDL, ";\n")...) {
		if strings.TrimSpace(statement) != "" {
			_, err = pg.ExecContext(ctx, statement)
			require.NoError(t, err)
		}
	}
	store := &Store{pg: pg, ownedDB: pg}
	linkedAt := time.Date(2026, 9, 15, 8, 0, 0, 0, time.UTC)
	winner := frictiondb.FrictionIssueLink{
		Fingerprint: "fl1:race", KataInstanceUID: "i", KataProjectUID: "p", IssueUID: "manual-uid",
		QualifiedID: "agentsview#m001", Source: frictiondb.FrictionIssueSourceManual, LinkedAt: linkedAt,
	}
	loser := winner
	loser.IssueUID, loser.QualifiedID, loser.Source = "filed-uid", "agentsview#f001", frictiondb.FrictionIssueSourceCreated

	tx, err := pg.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(ctx, `INSERT INTO friction_issue_links (fingerprint, kata_instance_uid,
		kata_project_uid, issue_uid, qualified_id, web_url, source, linked_at)
		VALUES ($1, $2, $3, $4, $5, '', $6, $7)`,
		winner.Fingerprint, winner.KataInstanceUID, winner.KataProjectUID, winner.IssueUID,
		winner.QualifiedID, winner.Source, winner.LinkedAt)
	require.NoError(t, err)

	type result struct {
		link frictiondb.FrictionIssueLink
		err  error
	}
	done := make(chan result, 1)
	go func() {
		link, err := store.AddFrictionIssueLink(ctx, loser)
		done <- result{link, err}
	}()
	require.Eventually(t, func() bool {
		var waiting int
		err := pg.QueryRowContext(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&waiting)
		return err == nil && waiting > 0
	}, 10*time.Second, 20*time.Millisecond, "the add waits on the uncommitted insert")
	require.NoError(t, tx.Commit())

	got := <-done
	require.NoError(t, got.err)
	assert.Equal(t, winner, got.link)
}

// Every link and filing-state writer locks the pattern first, so a person
// linking while automatic filing records a retry never deadlocks.
func TestFrictionLinkWritersDoNotDeadlock(t *testing.T) {
	t.Parallel()
	const schema = "agentsview_friction_lock_test"
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()
	pg, err := Open(ctx, pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close()) })
	_, err = pg.ExecContext(ctx, "CREATE SCHEMA "+schema)
	require.NoError(t, err)
	for _, statement := range append(strings.Split(coreDDL, ";\n")[:2], strings.Split(frictionReviewDDL, ";\n")...) {
		if strings.TrimSpace(statement) != "" {
			_, err = pg.ExecContext(ctx, statement)
			require.NoError(t, err)
		}
	}
	_, err = pg.ExecContext(ctx, `INSERT INTO friction_patterns (fingerprint, kind, title,
		first_seen_date, last_seen_date, occurrence_count, session_count, last_subject_id)
		VALUES ('fl1:busy', 'error', 't', '2026-09-14', '2026-09-14', 1, 1, 's')`)
	require.NoError(t, err)
	store := &Store{pg: pg, ownedDB: pg}
	link := frictiondb.FrictionIssueLink{
		Fingerprint: "fl1:busy", KataInstanceUID: "i", KataProjectUID: "p", IssueUID: "u",
		QualifiedID: "agentsview#f001", Source: frictiondb.FrictionIssueSourceManual,
		LinkedAt: time.Date(2026, 9, 15, 8, 0, 0, 0, time.UTC),
	}
	retry := frictiondb.FrictionFilingState{Fingerprint: "fl1:busy", State: frictiondb.FrictionFilingRetry, Attempts: 1, UpdatedAt: link.LinkedAt}

	var wg sync.WaitGroup
	errs := make(chan error, 200)
	for i := range 40 {
		wg.Go(func() {
			var err error
			switch i % 4 {
			case 0:
				err = store.SaveFrictionIssueLink(ctx, link)
			case 1:
				_, err = store.AddFrictionIssueLink(ctx, link)
			case 2:
				err = store.SaveFrictionFilingState(ctx, retry)
			default:
				_, err = store.DeleteFrictionIssueLink(ctx, link.Fingerprint)
			}
			errs <- err
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
}

func TestPGReconcileRestoreRecoversDay1SkippedAndDay2ReviewedSession(t *testing.T) {
	t.Parallel()
	const schema = "agentsview_friction_skip_review_restore"
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()

	pg, err := Open(ctx, pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close()) })
	require.NoError(t, EnsureSchema(ctx, pg, schema))
	store := &Store{pg: pg, ownedDB: pg}

	_, err = pg.ExecContext(ctx, `
		INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, friction_rules_version)
		VALUES ('s-pg-skip-rev', 'proj', 'm1', 'claude', '2026-09-14T10:00:00Z', '2026-09-14T11:00:00Z', $1)`,
		friction.SkippedRulesVersion)
	require.NoError(t, err)

	day1Snap := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion, Date: "2026-09-14",
		SessionsScanned: 0, SessionsSkipped: []string{"s-pg-skip-rev"},
	}
	day1JSON, err := friction.EncodeStoredSnapshot(day1Snap)
	require.NoError(t, err)
	day1MD := friction.RenderMarkdown(day1Snap.DigestSnapshot)
	require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 0,
		SnapshotJSON: day1JSON, SummaryJSON: friction.RenderSummaryJSON(day1Snap.DigestSnapshot),
		Markdown: day1MD, MarkdownSHA256: "sha-day1", RunID: "run-day1",
	}, nil, nil))

	sig := friction.Signal{
		Kind: friction.KindError, SubjectID: "s-pg-skip-rev", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "pg day2 failure",
		Ordinal: new(2), OccurredAt: time.Date(2026, 9, 15, 14, 0, 0, 0, time.UTC),
	}
	_, err = pg.ExecContext(ctx, `
		UPDATE sessions SET ended_at = '2026-09-15T14:00:00Z', friction_rules_version = $1 WHERE id = 's-pg-skip-rev'`,
		friction.RulesVersion)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `
		INSERT INTO friction_findings (
			session_id, kind, detector, message_ordinal, tool_name, text, title, fingerprint, occurred_at, seq, rules_version
		) VALUES ('s-pg-skip-rev', $1, $2, 2, $3, $4, $5, $6, $7, 1, $8)`,
		string(sig.Kind), sig.Detector, sig.ToolName, sig.Text, sig.Title(), sig.Fingerprint(), sig.OccurredAt, friction.RulesVersion)
	require.NoError(t, err)

	day2Snap := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Date: "2026-09-15", SessionsScanned: 1, Signals: []friction.Signal{sig},
		Counted: []friction.PatternSubject{{Fingerprint: sig.Fingerprint(), SubjectID: "s-pg-skip-rev"}},
	}
	day2JSON, err := friction.EncodeStoredSnapshot(day2Snap)
	require.NoError(t, err)
	day2MD := friction.RenderMarkdown(day2Snap.DigestSnapshot)
	require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: day2JSON, SummaryJSON: friction.RenderSummaryJSON(day2Snap.DigestSnapshot),
		Markdown: day2MD, MarkdownSHA256: "sha-day2", RunID: "run-day2",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: "s-pg-skip-rev", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{{
		Fingerprint: sig.Fingerprint(), Kind: string(sig.Kind), Title: sig.Title(),
		Date: "2026-09-15", Occurrences: 1, SubjectID: "s-pg-skip-rev", Ordinal: sig.Ordinal,
	}}))

	_, err = store.SoftDeleteSessions(ctx, []string{"s-pg-skip-rev"})
	require.NoError(t, err)
	for _, date := range []string{"2026-09-14", "2026-09-15"} {
		d, err := store.GetFrictionDigest(ctx, date)
		require.NoError(t, err)
		assert.NotContains(t, string(d.SnapshotJSON), "s-pg-skip-rev", "Trash must scrub %s", date)
	}

	_, err = store.RestoreSession(ctx, "s-pg-skip-rev")
	require.NoError(t, err)

	d1, err := store.GetFrictionDigest(ctx, "2026-09-14")
	require.NoError(t, err)
	s1, err := friction.DecodeStoredSnapshot(d1.SnapshotJSON)
	require.NoError(t, err)
	assert.Equal(t, []string{"s-pg-skip-rev"}, s1.SessionsSkipped, "PG Restore must recover historical skipped day even after session was reviewed on Day 2")

	d2, err := store.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	s2, err := friction.DecodeStoredSnapshot(d2.SnapshotJSON)
	require.NoError(t, err)
	assert.Equal(t, 1, s2.SessionsScanned)
	require.Len(t, s2.Signals, 1)
	assert.Equal(t, "s-pg-skip-rev", s2.Signals[0].SubjectID)
}

func TestPGRestrictedWriterTrashesReviewedSessionWithoutInsightsDeleteWhenEmpty(t *testing.T) {
	t.Parallel()
	const (
		schema = "agentsview_friction_restricted_writer"
		role   = "agentsview_friction_restricted_role"
	)
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()

	admin, err := Open(ctx, pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.WithoutCancel(ctx), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`)
		_, _ = admin.ExecContext(context.WithoutCancel(ctx), `DROP ROLE IF EXISTS `+role)
		require.NoError(t, admin.Close())
	})
	require.NoError(t, EnsureSchema(ctx, admin, schema))
	adminStore := &Store{pg: admin, ownedDB: admin}

	_, err = admin.ExecContext(ctx, `
		INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, friction_rules_version)
		VALUES ('s-restricted', 'proj', 'm1', 'claude', '2026-09-15T10:00:00Z', '2026-09-15T11:00:00Z', $1)`,
		friction.RulesVersion)
	require.NoError(t, err)

	sig := friction.Signal{
		Kind: friction.KindError, SubjectID: "s-restricted", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "restricted writer error",
		Ordinal: new(1), OccurredAt: time.Date(2026, 9, 15, 10, 30, 0, 0, time.UTC),
	}
	_, err = admin.ExecContext(ctx, `
		INSERT INTO friction_findings (
			session_id, kind, detector, message_ordinal, tool_name, text, title, fingerprint, occurred_at, seq, rules_version
		) VALUES ('s-restricted', $1, $2, 1, $3, $4, $5, $6, $7, 1, $8)`,
		string(sig.Kind), sig.Detector, sig.ToolName, sig.Text, sig.Title(), sig.Fingerprint(), sig.OccurredAt, friction.RulesVersion)
	require.NoError(t, err)

	snap := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Date: "2026-09-15", SessionsScanned: 1, Signals: []friction.Signal{sig},
		Counted: []friction.PatternSubject{{Fingerprint: sig.Fingerprint(), SubjectID: "s-restricted"}},
	}
	snapJSON, err := friction.EncodeStoredSnapshot(snap)
	require.NoError(t, err)
	md := friction.RenderMarkdown(snap.DigestSnapshot)
	require.NoError(t, adminStore.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown: md, MarkdownSHA256: "sha-r", RunID: "run-r",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: "s-restricted", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{{
		Fingerprint: sig.Fingerprint(), Kind: string(sig.Kind), Title: sig.Title(),
		Date: "2026-09-15", Occurrences: 1, SubjectID: "s-restricted", Ordinal: sig.Ordinal,
	}}))

	// Create a restricted role with friction write grants and SELECT on
	// insights, but WITHOUT DELETE on insights.
	_, err = admin.ExecContext(ctx, `
		DO $$ BEGIN
			IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '`+role+`') THEN
				DROP ROLE `+role+`;
			END IF;
			CREATE ROLE `+role+` LOGIN PASSWORD 'pw';
		END $$;
		GRANT USAGE ON SCHEMA `+schema+` TO `+role+`;
		GRANT SELECT, UPDATE ON ALL TABLES IN SCHEMA `+schema+` TO `+role+`;
		GRANT INSERT, DELETE ON `+schema+`.friction_digest_skipped_sessions,
			`+schema+`.friction_patterns,
			`+schema+`.friction_filing_state TO `+role+`;
		REVOKE DELETE ON `+schema+`.insights FROM `+role+`;`)
	require.NoError(t, err)

	parsedURL, err := url.Parse(pgURL)
	require.NoError(t, err)
	parsedURL.User = url.UserPassword(role, "pw")
	restrictedPG, err := Open(ctx, parsedURL.String(), schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, restrictedPG.Close()) })
	restrictedStore := &Store{pg: restrictedPG, ownedDB: restrictedPG}

	// Empty insights table: Trash of reviewed session succeeds without insights DELETE.
	trashed, err := restrictedStore.SoftDeleteSessions(ctx, []string{"s-restricted"})
	require.NoError(t, err)
	assert.Equal(t, 1, trashed)
	d, err := adminStore.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	assert.Zero(t, d.SessionsScanned)

	// Restore session and seed a matching friction_review insight via admin.
	_, err = restrictedStore.RestoreSession(ctx, "s-restricted")
	require.NoError(t, err)
	_, err = admin.ExecContext(ctx, `
		INSERT INTO insights (type, kind, date_from, date_to, project, agent, content, model, prompt, provenance_json)
		VALUES ('llm_canned', 'friction_review', '2026-09-15', '2026-09-15', '', '', 'cached summary', 'm', 'p', '{}')`)
	require.NoError(t, err)

	// Matching insight present without DELETE grant: Trash must fail and roll back.
	_, err = restrictedStore.SoftDeleteSessions(ctx, []string{"s-restricted"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "lacks DELETE privilege on insights")
	var deletedAt sql.NullTime
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT deleted_at FROM sessions WHERE id = 's-restricted'`).Scan(&deletedAt))
	assert.False(t, deletedAt.Valid, "failed Trash must roll back deleted_at")

	// Granting DELETE on insights allows Trash to succeed and purge the summary.
	_, err = admin.ExecContext(ctx, `GRANT DELETE ON `+schema+`.insights TO `+role)
	require.NoError(t, err)
	trashed, err = restrictedStore.SoftDeleteSessions(ctx, []string{"s-restricted"})
	require.NoError(t, err)
	assert.Equal(t, 1, trashed)
	var insightCount int
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT COUNT(*) FROM insights`).Scan(&insightCount))
	assert.Zero(t, insightCount)
}

func TestPGRetireCodexPageThreadScrubsLegacyFrictionState(t *testing.T) {
	t.Parallel()
	const schema = "agentsview_friction_retire_codex"
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()

	pg, err := Open(ctx, pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close()) })
	require.NoError(t, EnsureSchema(ctx, pg, schema))
	store := &Store{pg: pg, ownedDB: pg}

	const legacyID = "codex:11111111-1111-1111-1111-111111111111"
	const pageID = "codex:11111111-1111-1111-1111-111111111111_22222222-2222-2222-2222-222222222222"

	_, err = pg.ExecContext(ctx, `
		INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, friction_rules_version)
		VALUES
			($1, 'proj', 'm1', 'codex', '2026-09-15T10:00:00Z', '2026-09-15T11:00:00Z', $3),
			($2, 'proj', 'm1', 'codex', '2026-09-15T10:00:00Z', '2026-09-15T11:00:00Z', $3)`,
		legacyID, pageID, friction.RulesVersion)
	require.NoError(t, err)

	sig := friction.Signal{
		Kind: friction.KindError, SubjectID: legacyID, SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "legacy codex thread error",
		Ordinal: new(1), OccurredAt: time.Date(2026, 9, 15, 10, 30, 0, 0, time.UTC),
	}
	snap := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Date: "2026-09-15", SessionsScanned: 1, Signals: []friction.Signal{sig},
		Counted: []friction.PatternSubject{{Fingerprint: sig.Fingerprint(), SubjectID: legacyID}},
	}
	snapJSON, err := friction.EncodeStoredSnapshot(snap)
	require.NoError(t, err)
	md := friction.RenderMarkdown(snap.DigestSnapshot)
	require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown: md, MarkdownSHA256: "sha-codex", RunID: "run-codex",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: legacyID, Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{{
		Fingerprint: sig.Fingerprint(), Kind: string(sig.Kind), Title: sig.Title(),
		Date: "2026-09-15", Occurrences: 1, SubjectID: legacyID, Ordinal: sig.Ordinal,
	}}))

	// Retire the legacy thread ID into its canonical page, then permanently delete the canonical page.
	tx, err := pg.BeginTx(ctx, nil)
	require.NoError(t, err)
	require.NoError(t, retireCodexPageThread(ctx, tx, legacyID, pageID, true))
	require.NoError(t, tx.Commit())

	require.NoError(t, store.SoftDeleteSession(ctx, pageID))
	deleted, err := store.DeleteSessionIfTrashed(ctx, pageID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), deleted)

	var remainingSessions int
	require.NoError(t, pg.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).Scan(&remainingSessions))
	assert.Zero(t, remainingSessions)

	d, err := store.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	assert.Zero(t, d.SessionsScanned)
	assert.NotContains(t, string(d.SnapshotJSON), "legacy codex thread error")

	patterns, _, err := store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{})
	require.NoError(t, err)
	assert.Empty(t, patterns, "retiring legacy Codex thread must scrub its friction patterns")
}

func TestPGReconcileCountedCleanupAdvancesRevisionAgainstConcurrentRebuild(t *testing.T) {
	t.Parallel()
	const schema = "agentsview_friction_counted_rev"
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()

	pg, err := Open(ctx, pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close()) })
	require.NoError(t, EnsureSchema(ctx, pg, schema))
	store := &Store{pg: pg, ownedDB: pg}

	makeSig := func(sid, date string) friction.Signal {
		t0, err := time.Parse("2006-01-02", date)
		require.NoError(t, err)
		return friction.Signal{
			Kind: friction.KindError, SubjectID: sid, SubjectKind: friction.SubjectSession,
			Detector: "error", ToolName: "Bash", Text: "pg concurrent counted error",
			Ordinal: new(1), OccurredAt: t0.Add(10 * time.Hour),
		}
	}
	sig1 := makeSig("s-pg-d1", "2026-09-14")
	sig2 := makeSig("s-pg-d2", "2026-09-15")
	sig3 := makeSig("s-pg-d3", "2026-09-16")
	fp := sig1.Fingerprint()

	for _, day := range []struct {
		sid, date string
		sig       friction.Signal
	}{
		{"s-pg-d1", "2026-09-14", sig1},
		{"s-pg-d2", "2026-09-15", sig2},
		{"s-pg-d3", "2026-09-16", sig3},
	} {
		_, err = pg.ExecContext(ctx, `
			INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, friction_count, friction_rules_version)
			VALUES ($1, 'proj', 'm1', 'claude', $2, $3, 1, $4)`,
			day.sid, day.date+"T10:00:00Z", day.date+"T11:00:00Z", friction.RulesVersion)
		require.NoError(t, err)
		_, err = pg.ExecContext(ctx, `
			INSERT INTO friction_findings (session_id, kind, detector, message_ordinal, tool_name, label, text, evidence, title, fingerprint, occurred_at, seq, rules_version)
			VALUES ($1, $2, $3, $4, $5, '', $6, '', $7, $8, $9, 0, $10)`,
			day.sid, string(day.sig.Kind), day.sig.Detector, *day.sig.Ordinal, day.sig.ToolName,
			day.sig.Text, day.sig.Title(), fp, day.sig.OccurredAt.Format(time.RFC3339), friction.RulesVersion)
		require.NoError(t, err)
		snap := friction.StoredSnapshot{
			Timezone: "UTC", RulesVersion: friction.RulesVersion,
			Date: day.date, SessionsScanned: 1, Signals: []friction.Signal{day.sig},
			Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: day.sid}},
		}
		snapJSON, err := friction.EncodeStoredSnapshot(snap)
		require.NoError(t, err)
		md := friction.RenderMarkdown(snap.DigestSnapshot)
		require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
			Date: day.date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			BuiltAt: time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
			SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
			Markdown: md, MarkdownSHA256: "sha-" + day.date, RunID: "run-" + day.date,
		}, []frictiondb.FrictionDigestSubject{
			{SubjectID: day.sid, Date: day.date, SubjectKind: friction.SubjectSession},
		}, []frictiondb.FrictionPatternUpdate{{
			Fingerprint: fp, Kind: "error", Title: day.sig.Title(), Date: day.date,
			SubjectID: day.sid, Ordinal: day.sig.Ordinal, Occurrences: 1,
		}}))
	}

	day1Rev2 := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Date: "2026-09-14", SessionsScanned: 1,
		Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: "s-pg-d1"}},
	}
	day1Rev2JSON, err := friction.EncodeStoredSnapshot(day1Rev2)
	require.NoError(t, err)
	day1Rev2MD := friction.RenderMarkdown(day1Rev2.DigestSnapshot)
	require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 17, 1, 0, 0, 0, time.UTC), Revision: 2, SessionsScanned: 1,
		SnapshotJSON: day1Rev2JSON, SummaryJSON: friction.RenderSummaryJSON(day1Rev2.DigestSnapshot),
		Markdown: day1Rev2MD, MarkdownSHA256: "sha-d1-r2", RunID: "run-d1-r2",
	}, nil, nil))

	_, err = store.SoftDeleteSessions(ctx, []string{"s-pg-d2"})
	require.NoError(t, err)

	d1, err := store.GetFrictionDigest(ctx, "2026-09-14")
	require.NoError(t, err)
	assert.Equal(t, 3, d1.Revision)

	staleSnap := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Date: "2026-09-14", SessionsScanned: 1, Signals: []friction.Signal{sig1},
		Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: "s-pg-d1"}},
	}
	staleJSON, err := friction.EncodeStoredSnapshot(staleSnap)
	require.NoError(t, err)
	staleMD := friction.RenderMarkdown(staleSnap.DigestSnapshot)
	err = store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 17, 2, 0, 0, 0, time.UTC), Revision: 3, SessionsScanned: 1,
		SnapshotJSON: staleJSON, SummaryJSON: friction.RenderSummaryJSON(staleSnap.DigestSnapshot),
		Markdown: staleMD, MarkdownSHA256: "sha-stale", RunID: "run-stale",
	}, nil, nil)
	require.ErrorIs(t, err, frictiondb.ErrFrictionDigestConflict)

	require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 17, 3, 0, 0, 0, time.UTC), Revision: 4, SessionsScanned: 1,
		SnapshotJSON: staleJSON, SummaryJSON: friction.RenderSummaryJSON(staleSnap.DigestSnapshot),
		Markdown: staleMD, MarkdownSHA256: "sha-fresh", RunID: "run-fresh",
	}, nil, []frictiondb.FrictionPatternUpdate{{
		Fingerprint: fp, Kind: "error", Title: sig1.Title(), Date: "2026-09-14",
		SubjectID: "s-pg-d1", Ordinal: sig1.Ordinal, Occurrences: 1,
	}}))

	patterns, _, err := store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{fp}})
	require.NoError(t, err)
	require.Len(t, patterns, 1)
	assert.Equal(t, 2, patterns[0].OccurrenceCount)
	assert.Equal(t, 2, patterns[0].SessionCount)
}

func TestPGReconcileTrashPreservesHistoricalCountOfNowOverBudgetSession(t *testing.T) {
	t.Parallel()
	const schema = "agentsview_friction_overbudget_peer"
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()

	pg, err := Open(ctx, pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close()) })
	require.NoError(t, EnsureSchema(ctx, pg, schema))
	store := &Store{pg: pg, ownedDB: pg}

	_, err = pg.ExecContext(ctx, `
		INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, friction_rules_version)
		VALUES
			('s-pg-over', 'proj', 'm1', 'claude', '2026-09-15T10:00:00Z', '2026-09-15T11:00:00Z', $1),
			('s-pg-peer', 'proj', 'm1', 'claude', '2026-09-15T12:00:00Z', '2026-09-15T13:00:00Z', $1)`,
		friction.RulesVersion)
	require.NoError(t, err)

	snap := friction.StoredSnapshot{
		Timezone: "UTC", RulesVersion: friction.RulesVersion,
		Date: "2026-09-15", SessionsScanned: 2,
	}
	snapJSON, err := friction.EncodeStoredSnapshot(snap)
	require.NoError(t, err)
	md := friction.RenderMarkdown(snap.DigestSnapshot)
	require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 2,
		SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown: md, MarkdownSHA256: "sha-over", RunID: "run-over",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: "s-pg-over", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
		{SubjectID: "s-pg-peer", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, nil))

	_, err = pg.ExecContext(ctx, `UPDATE sessions SET friction_rules_version = $1 WHERE id = 's-pg-over'`, friction.SkippedRulesVersion)
	require.NoError(t, err)

	_, err = store.SoftDeleteSessions(ctx, []string{"s-pg-peer"})
	require.NoError(t, err)

	d, err := store.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	decoded, err := friction.DecodeStoredSnapshot(d.SnapshotJSON)
	require.NoError(t, err)
	assert.Equal(t, 1, d.SessionsScanned)
	assert.Empty(t, decoded.SessionsSkipped)
}

func TestPGMigrateCodexPageReconcilesTrashedPageFriction(t *testing.T) {
	t.Parallel()
	const schema = "agentsview_friction_codex_page_trash"
	const thread = "codex:aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	const page = thread + "_bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	const secretErr = "CODEX-PAGE-TRASHED-SECRET-ERROR"

	ctx := t.Context()
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)

	source := testDB(t)
	sourcePath := source.Path()
	pagePath := filepath.Join(t.TempDir(), "rollout-2026-09-25T12-00-00-"+page[len("codex:"):]+".jsonl")
	sess := db.Session{
		ID: thread, Agent: "codex", Project: "sample", Machine: "machine",
		FilePath: &pagePath, MessageCount: 1, CreatedAt: "2026-09-25T12:00:00Z",
		StartedAt: new("2026-09-25T12:00:00Z"), EndedAt: new("2026-09-25T12:10:00Z"),
	}
	require.NoError(t, source.UpsertSession(ctx, sess))
	msg := db.Message{
		SessionID: thread, Role: "assistant", Content: "legacy answer",
		Timestamp: "2026-09-25T12:00:00Z",
	}
	require.NoError(t, source.InsertMessages(ctx, []db.Message{msg}))
	require.NoError(t, source.SetSessionDataVersion(ctx, thread, 130))

	syncer, err := New(ctx, pgURL, schema, source, "machine", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, syncer.Close()) })
	pushed, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	require.Zero(t, pushed.Errors)
	store := &Store{pg: syncer.pg}
	store.DetectFrictionAvailability(ctx)

	require.NoError(t, source.Close())
	raw, err := sql.Open("sqlite3", sourcePath)
	require.NoError(t, err)
	_, err = raw.ExecContext(ctx, "PRAGMA user_version=130")
	require.NoError(t, err)
	require.NoError(t, raw.Close())

	rebuilt := testDB(t)
	require.NoError(t, rebuilt.CopyArchiveIdentityFrom(ctx, sourcePath))
	require.NoError(t, rebuilt.CopySyncStateFrom(ctx, sourcePath))
	sess.ID = page
	sess.ParentSessionID = new(thread)
	sess.RelationshipType = "continuation"
	require.NoError(t, rebuilt.UpsertSession(ctx, sess))
	msg.SessionID = page
	require.NoError(t, rebuilt.InsertMessages(ctx, []db.Message{msg}))
	require.NoError(t, rebuilt.SetSessionDataVersion(ctx, page, db.CurrentDataVersion()))

	upgraded, err := New(ctx, pgURL, schema, rebuilt, "machine", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, upgraded.Close()) })

	// Publish the canonical page first while live, then build a PG friction
	// digest + pattern for it before it is trashed locally.
	upgraded.archiveID, err = rebuilt.GetArchiveID(ctx)
	require.NoError(t, err)
	marker, err := upgraded.pushMarkerID(ctx)
	require.NoError(t, err)
	pageSession, err := rebuilt.GetArtifactExportSession(ctx, page)
	require.NoError(t, err)
	require.NotNil(t, pageSession)
	tx, err := upgraded.pg.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	require.NoError(t, upgraded.pushSession(ctx, tx, *pageSession, marker, nil))
	_, _, err = upgraded.pushMessages(ctx, tx, page, true, nil, nil)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())

	sig := friction.Signal{
		Kind: friction.KindCorrection, SubjectID: page, SubjectKind: friction.SubjectSession,
		Detector: "correction.coding", Ordinal: new(0), Text: secretErr,
	}
	snap := friction.StoredSnapshot{
		Date: "2026-09-25", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		SessionsScanned: 1, Signals: []friction.Signal{sig},
		Counted: []friction.PatternSubject{{Fingerprint: sig.Fingerprint(), SubjectID: page}},
	}
	snapJSON, err := friction.EncodeStoredSnapshot(snap)
	require.NoError(t, err)
	require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-25", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 26, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(snap.DigestSnapshot), MarkdownSHA256: "sha-codex-page", RunID: "run-codex-page",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: page, Date: "2026-09-25", SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{{
		Fingerprint: sig.Fingerprint(), Kind: "correction", Title: sig.Title(),
		Date: "2026-09-25", SubjectID: page, Ordinal: sig.Ordinal, Occurrences: 1,
	}}))

	// Trash the page locally and push twice so migrateCodexPages publishes the
	// trashed page while retiring the legacy thread.
	require.NoError(t, rebuilt.SoftDeleteSession(ctx, page))
	for range 2 {
		pushed, err = upgraded.Push(ctx, true, nil)
		require.NoError(t, err)
		require.Zero(t, pushed.Errors)
	}

	pageRow, err := store.GetSessionFull(ctx, page)
	require.NoError(t, err)
	require.NotNil(t, pageRow)
	require.NotNil(t, pageRow.DeletedAt, "page must be trashed on PostgreSQL")

	d, err := store.GetFrictionDigest(ctx, "2026-09-25")
	require.NoError(t, err)
	require.NotNil(t, d)
	assert.Zero(t, d.SessionsScanned)
	assert.NotContains(t, string(d.SnapshotJSON), secretErr)
	assert.NotContains(t, string(d.Markdown), secretErr)

	patterns, _, err := store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{})
	require.NoError(t, err)
	assert.Empty(t, patterns, "trashed Codex page published via migrateCodexPages must be scrubbed from friction_patterns")

	ks := katatest.New(t)
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: ks.Endpoint(), Project: katatest.DefaultProjectName})
	filer := &filing.Filer{
		Kata: conn, Store: store, PublicURL: "https://av.example.test/base",
		Now: func() time.Time { return time.Date(2026, 9, 26, 9, 0, 0, 0, time.UTC) },
	}
	rep, err := filer.Reconcile(ctx, filing.Policy{Kinds: friction.FileableKinds, Since: "2026-09-25"})
	require.NoError(t, err)
	assert.Zero(t, rep)
	assert.Empty(t, ks.RequestsMatching(http.MethodPost, "/issues"), "trashed Codex page must never be filed to Kata")
}

func TestPGLegacyDigestWithoutCountedReconcilesPatternCountAndPreventsFiling(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name              string
		schema            string
		membershipDropped bool
	}{
		{name: "membership_present", schema: "agentsview_friction_pg_legacy_present", membershipDropped: false},
		{name: "membership_dropped", schema: "agentsview_friction_pg_legacy_dropped", membershipDropped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			pgURL := testPGURL(t)
			cleanNamedPGSchema(t, pgURL, tc.schema)

			pg, err := Open(ctx, pgURL, tc.schema, true)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, pg.Close()) })
			require.NoError(t, EnsureSchema(ctx, pg, tc.schema))
			store := &Store{pg: pg, ownedDB: pg}
			store.DetectFrictionAvailability(ctx)

			makeSig := func(sid, date string) friction.Signal {
				t0, err := time.Parse("2006-01-02", date)
				require.NoError(t, err)
				return friction.Signal{
					Kind: friction.KindError, SubjectID: sid, SubjectKind: friction.SubjectSession,
					Detector: "error", ToolName: "Bash", Text: "pg legacy counted mismatch error",
					Ordinal: new(1), OccurredAt: t0.Add(10 * time.Hour),
				}
			}
			sig1 := makeSig("s-pg-leg-1", "2026-09-13")
			sig2 := makeSig("s-pg-leg-2", "2026-09-14")
			fp := sig1.Fingerprint()

			for _, item := range []struct {
				sid, date string
				sig       friction.Signal
			}{
				{"s-pg-leg-1", "2026-09-13", sig1},
				{"s-pg-leg-2", "2026-09-14", sig2},
			} {
				_, err = pg.ExecContext(ctx, `
					INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, friction_count, friction_rules_version, friction_hash)
					VALUES ($1, 'proj', 'm1', 'claude', $2, $3, 1, $4, 'h-' || $1)`,
					item.sid, item.date+"T10:00:00Z", item.date+"T11:00:00Z", friction.RulesVersion)
				require.NoError(t, err)
				_, err = pg.ExecContext(ctx, `
					INSERT INTO friction_findings (session_id, kind, detector, message_ordinal, tool_name, label, text, evidence, title, fingerprint, seq, rules_version)
					VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 0, $11)`,
					item.sid, string(item.sig.Kind), item.sig.Detector, item.sig.Ordinal,
					item.sig.ToolName, item.sig.Label, item.sig.Text, item.sig.Evidence,
					item.sig.Title(), fp, friction.RulesVersion)
				require.NoError(t, err)
				snap := friction.StoredSnapshot{
					Date: item.date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
					SessionsScanned: 1, Signals: []friction.Signal{item.sig},
					Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: item.sid}},
				}
				snapJSON, err := friction.EncodeStoredSnapshot(snap)
				require.NoError(t, err)
				require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
					Date: item.date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
					BuiltAt: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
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
			_, err = pg.ExecContext(ctx,
				`UPDATE friction_digests SET snapshot_json = $1, sessions_scanned = 0 WHERE date = '2026-09-13'`,
				legacySnap)
			require.NoError(t, err)

			if tc.membershipDropped {
				_, err = pg.ExecContext(ctx, `UPDATE sessions SET deleted_at = NOW() WHERE id = 's-pg-leg-1'`)
				require.NoError(t, err)
				_, err = pg.ExecContext(ctx, `DELETE FROM friction_digest_sessions WHERE date = '2026-09-13' AND subject_id = 's-pg-leg-1'`)
				require.NoError(t, err)
				require.NoError(t, store.reconcilePGOrphanAndTrashedFrictionSessions(ctx))
			} else {
				_, err = store.SoftDeleteSessions(ctx, []string{"s-pg-leg-1"})
				require.NoError(t, err)
			}

			patterns, _, err := store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{fp}})
			require.NoError(t, err)
			require.Len(t, patterns, 1)
			assert.Equal(t, 1, patterns[0].SessionCount)
			assert.Equal(t, 1, patterns[0].OccurrenceCount)
			assert.Equal(t, "2026-09-14", patterns[0].FirstSeenDate)

			ks := katatest.New(t)
			conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: ks.Endpoint(), Project: katatest.DefaultProjectName})
			filer := &filing.Filer{
				Kata: conn, Store: store, PublicURL: "https://av.example.test/base",
				Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
			}
			rep, err := filer.Reconcile(ctx, filing.Policy{
				Kinds: friction.FileableKinds, Since: "2026-09-13", MinSessions: 2,
			})
			require.NoError(t, err)
			assert.Zero(t, rep, "pattern with only 1 live session must stay below MinSessions=2")
			assert.Empty(t, ks.RequestsMatching(http.MethodPost, "/issues"))
		})
	}
}

func TestPGPushReplacedImportedTranscriptScrubsDigestAndPreventsFiling(t *testing.T) {
	t.Parallel()
	const schema = "agentsview_friction_pg_push_replace"
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()

	local := testDB(t)
	const secretErr = "REPLACED-PG-IMPORT-SECRET-ERROR"
	const appendErr = "APPEND-CONTROL-ORIGINAL-ERROR"

	seedLocal := func(sid, date, content, errText, hash string) friction.Signal {
		t0, err := time.Parse("2006-01-02", date)
		require.NoError(t, err)
		require.NoError(t, local.UpsertSession(ctx, db.Session{
			ID: sid, Project: "proj", Machine: "machine-a", Agent: "chatgpt",
			StartedAt: new(date + "T10:00:00Z"), EndedAt: new(date + "T11:00:00Z"),
			MessageCount: 2,
		}))
		require.NoError(t, local.InsertMessages(ctx, []db.Message{
			{SessionID: sid, Ordinal: 0, Role: "user", Content: content, Timestamp: date + "T10:00:00Z"},
			{SessionID: sid, Ordinal: 1, Role: "assistant", Content: "ok", Timestamp: date + "T10:01:00Z"},
		}))
		sig := friction.Signal{
			Kind: friction.KindError, SubjectID: sid, SubjectKind: friction.SubjectSession,
			Detector: "error", ToolName: "Bash", Text: errText, Evidence: "ev-" + sid,
			Ordinal: new(0), OccurredAt: t0.Add(10 * time.Hour),
		}
		require.NoError(t, coretest.ReplaceSessionFriction(ctx, local.DB, sid, []db.FrictionFinding{{
			SessionID: sid, Kind: string(sig.Kind), Detector: sig.Detector,
			MessageOrdinal: sig.Ordinal, ToolName: sig.ToolName, Text: sig.Text,
			Evidence: sig.Evidence, Title: sig.Title(), Fingerprint: sig.Fingerprint(),
			OccurredAt: new(sig.OccurredAt), Seq: 0, RulesVersion: friction.RulesVersion,
		}}, friction.RulesVersion, hash))
		return sig
	}

	sig1 := seedLocal("chatgpt:replace-pg-1", "2026-09-14", secretErr, secretErr, "h-r1-v1")
	sig2 := seedLocal("chatgpt:replace-pg-2", "2026-09-15", secretErr, secretErr, "h-r2-v1")
	sigAppendOrig := seedLocal("chatgpt:append-pg-1", "2026-09-15", appendErr, appendErr, "h-app-v1")
	fpShared := sig1.Fingerprint()
	fpAppend := sigAppendOrig.Fingerprint()

	syncer, err := New(ctx, pgURL, schema, local, "machine-a", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, syncer.Close()) })
	pushed, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	require.Zero(t, pushed.Errors)

	store := &Store{pg: syncer.pg}
	store.DetectFrictionAvailability(ctx)

	saveDay := func(date string, sigs []friction.Signal, members []string) {
		counted := make([]friction.PatternSubject, 0, len(sigs))
		updates := make([]frictiondb.FrictionPatternUpdate, 0, len(sigs))
		for _, s := range sigs {
			counted = append(counted, friction.PatternSubject{Fingerprint: s.Fingerprint(), SubjectID: s.SubjectID})
			updates = append(updates, frictiondb.FrictionPatternUpdate{
				Fingerprint: s.Fingerprint(), Kind: string(s.Kind), Title: s.Title(),
				Date: date, SubjectID: s.SubjectID, Ordinal: s.Ordinal, Occurrences: 1,
			})
		}
		snap := friction.StoredSnapshot{
			Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			SessionsScanned: len(members), Signals: sigs, Counted: counted,
		}
		snapJSON, err := friction.EncodeStoredSnapshot(snap)
		require.NoError(t, err)
		subs := make([]frictiondb.FrictionDigestSubject, 0, len(members))
		for _, id := range members {
			subs = append(subs, frictiondb.FrictionDigestSubject{
				SubjectID: id, Date: date, SubjectKind: friction.SubjectSession,
			})
		}
		require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
			Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: len(members),
			SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
			Markdown: friction.RenderMarkdown(snap.DigestSnapshot), MarkdownSHA256: "sha-" + date, RunID: "run-" + date,
		}, subs, updates))
	}
	saveDay("2026-09-14", []friction.Signal{sig1}, []string{"chatgpt:replace-pg-1"})
	saveDay("2026-09-15", []friction.Signal{sig2, sigAppendOrig}, []string{"chatgpt:replace-pg-2", "chatgpt:append-pg-1"})

	// Locally replace chatgpt:replace-pg-1 with a clean transcript, permanently
	// delete its trashed copy, and recompute findings as empty.
	copyID, err := local.ReplaceSessionKeepingTrashedCopy(ctx, db.SessionBatchWrite{
		Session: db.Session{
			ID: "chatgpt:replace-pg-1", Project: "proj", Machine: "machine-a", Agent: "chatgpt",
			StartedAt: new("2026-09-14T10:00:00Z"), EndedAt: new("2026-09-14T11:00:00Z"),
			MessageCount: 2,
		},
		Messages: []db.Message{
			{SessionID: "chatgpt:replace-pg-1", Ordinal: 0, Role: "user", Content: "clean prompt", Timestamp: "2026-09-14T10:00:00Z"},
			{SessionID: "chatgpt:replace-pg-1", Ordinal: 1, Role: "assistant", Content: "clean answer", Timestamp: "2026-09-14T10:01:00Z"},
		},
	})
	require.NoError(t, err)
	deleted, err := local.DeleteSessionIfTrashed(ctx, copyID)
	require.NoError(t, err)
	assert.EqualValues(t, 1, deleted)
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, local.DB, "chatgpt:replace-pg-1", nil, friction.RulesVersion, "h-r1-clean"))

	// Control session appends a second finding while preserving its original finding.
	sigAppendNew := friction.Signal{
		Kind: friction.KindError, SubjectID: "chatgpt:append-pg-1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "APPEND-CONTROL-NEW-ERROR", Evidence: "ev-app-2",
		Ordinal: new(1), OccurredAt: time.Date(2026, 9, 15, 10, 30, 0, 0, time.UTC),
	}
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, local.DB, "chatgpt:append-pg-1", []db.FrictionFinding{
		{
			SessionID: "chatgpt:append-pg-1", Kind: string(sigAppendOrig.Kind), Detector: sigAppendOrig.Detector,
			MessageOrdinal: sigAppendOrig.Ordinal, ToolName: sigAppendOrig.ToolName, Text: sigAppendOrig.Text,
			Evidence: sigAppendOrig.Evidence, Title: sigAppendOrig.Title(), Fingerprint: sigAppendOrig.Fingerprint(),
			OccurredAt: new(sigAppendOrig.OccurredAt), Seq: 0, RulesVersion: friction.RulesVersion,
		},
		{
			SessionID: "chatgpt:append-pg-1", Kind: string(sigAppendNew.Kind), Detector: sigAppendNew.Detector,
			MessageOrdinal: sigAppendNew.Ordinal, ToolName: sigAppendNew.ToolName, Text: sigAppendNew.Text,
			Evidence: sigAppendNew.Evidence, Title: sigAppendNew.Title(), Fingerprint: sigAppendNew.Fingerprint(),
			OccurredAt: new(sigAppendNew.OccurredAt), Seq: 1, RulesVersion: friction.RulesVersion,
		},
	}, friction.RulesVersion, "h-app-v2"))

	// Push to PG (incremental push).
	pushed, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, pushed.Errors)

	// Day 1 digest must no longer contain the replaced session's deleted text.
	d1, err := store.GetFrictionDigest(ctx, "2026-09-14")
	require.NoError(t, err)
	require.NotNil(t, d1)
	assert.Zero(t, d1.SessionsScanned)
	assert.NotContains(t, string(d1.SnapshotJSON), secretErr)
	assert.NotContains(t, string(d1.Markdown), secretErr)

	var memberCount int
	require.NoError(t, syncer.pg.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM friction_digest_sessions WHERE subject_id = 'chatgpt:replace-pg-1'`,
	).Scan(&memberCount))
	assert.Zero(t, memberCount)

	// Shared pattern drops to session_count = 1 (only chatgpt:replace-pg-2),
	// while the pure-append control session stays intact on Day 2.
	sharedPatterns, _, err := store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{fpShared}})
	require.NoError(t, err)
	require.Len(t, sharedPatterns, 1)
	assert.Equal(t, 1, sharedPatterns[0].SessionCount)
	assert.Equal(t, "2026-09-15", sharedPatterns[0].FirstSeenDate)

	appendPatterns, _, err := store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{fpAppend}})
	require.NoError(t, err)
	require.Len(t, appendPatterns, 1)
	assert.Equal(t, 1, appendPatterns[0].SessionCount, "pure append preserving prior findings must not scrub saved digest")

	d2, err := store.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	assert.Contains(t, string(d2.SnapshotJSON), appendErr)

	// Kata filing at default MinSessions=2 must file nothing.
	ks := katatest.New(t)
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: ks.Endpoint(), Project: katatest.DefaultProjectName})
	filer := &filing.Filer{
		Kata: conn, Store: store, PublicURL: "https://av.example.test/base",
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}
	rep, err := filer.Reconcile(ctx, filing.Policy{
		Kinds: friction.FileableKinds, Since: "2026-09-14", MinSessions: 2,
	})
	require.NoError(t, err)
	assert.Zero(t, rep)
	assert.Empty(t, ks.RequestsMatching(http.MethodPost, "/issues"))
}

func TestPGStartupDriftRepairPrunesStaleCountedSoReturningFindingRecounts(t *testing.T) {
	t.Parallel()
	const schema = "agentsview_friction_pg_startup_counted"
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()

	pg, err := Open(ctx, pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close()) })
	require.NoError(t, EnsureSchema(ctx, pg, schema))
	store := &Store{pg: pg, ownedDB: pg}
	store.DetectFrictionAvailability(ctx)

	makeSig := func(sid, date string) friction.Signal {
		t0, err := time.Parse("2006-01-02", date)
		require.NoError(t, err)
		return friction.Signal{
			Kind: friction.KindError, SubjectID: sid, SubjectKind: friction.SubjectSession,
			Detector: "error", ToolName: "Bash", Text: "pg startup drift returning error",
			Ordinal: new(1), OccurredAt: t0.Add(10 * time.Hour),
		}
	}
	sig1 := makeSig("s-pg-dr-1", "2026-09-14")
	sig2 := makeSig("s-pg-dr-2", "2026-09-15")
	fp := sig1.Fingerprint()

	for _, item := range []struct {
		sid, date string
		sig       friction.Signal
	}{
		{"s-pg-dr-1", "2026-09-14", sig1},
		{"s-pg-dr-2", "2026-09-15", sig2},
	} {
		_, err = pg.ExecContext(ctx, `
			INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, friction_count, friction_rules_version, friction_hash)
			VALUES ($1, 'proj', 'm1', 'claude', $2, $3, 1, $4, 'h-' || $1)`,
			item.sid, item.date+"T10:00:00Z", item.date+"T11:00:00Z", friction.RulesVersion)
		require.NoError(t, err)
		_, err = pg.ExecContext(ctx, `
			INSERT INTO friction_findings (session_id, kind, detector, message_ordinal, tool_name, label, text, evidence, title, fingerprint, seq, rules_version)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 0, $11)`,
			item.sid, string(item.sig.Kind), item.sig.Detector, item.sig.Ordinal,
			item.sig.ToolName, item.sig.Label, item.sig.Text, item.sig.Evidence,
			item.sig.Title(), fp, friction.RulesVersion)
		require.NoError(t, err)
		snap := friction.StoredSnapshot{
			Date: item.date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			SessionsScanned: 1, Signals: []friction.Signal{item.sig},
			Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: item.sid}},
		}
		snapJSON, err := friction.EncodeStoredSnapshot(snap)
		require.NoError(t, err)
		require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
			Date: item.date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
			SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
			Markdown: friction.RenderMarkdown(snap.DigestSnapshot), MarkdownSHA256: "sha-" + item.date, RunID: "run-" + item.date,
		}, []frictiondb.FrictionDigestSubject{
			{SubjectID: item.sid, Date: item.date, SubjectKind: friction.SubjectSession},
		}, []frictiondb.FrictionPatternUpdate{{
			Fingerprint: fp, Kind: "error", Title: item.sig.Title(),
			Date: item.date, SubjectID: item.sid, Ordinal: item.sig.Ordinal, Occurrences: 1,
		}}))
	}

	day1Rev2 := friction.StoredSnapshot{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		SessionsScanned: 1,
		Counted:         []friction.PatternSubject{{Fingerprint: fp, SubjectID: "s-pg-dr-1"}},
	}
	day1Rev2JSON, err := friction.EncodeStoredSnapshot(day1Rev2)
	require.NoError(t, err)
	require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 1, 0, 0, 0, time.UTC), Revision: 2, SessionsScanned: 1,
		SnapshotJSON: day1Rev2JSON, SummaryJSON: friction.RenderSummaryJSON(day1Rev2.DigestSnapshot),
		Markdown: friction.RenderMarkdown(day1Rev2.DigestSnapshot), MarkdownSHA256: "sha-d1-r2", RunID: "run-d1-r2",
	}, nil, nil))

	require.NoError(t, store.reconcilePGOrphanAndTrashedFrictionSessions(ctx))

	patterns, _, err := store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{fp}})
	require.NoError(t, err)
	require.Len(t, patterns, 1)
	assert.Equal(t, 1, patterns[0].SessionCount)

	d1, err := store.GetFrictionDigest(ctx, "2026-09-14")
	require.NoError(t, err)
	assert.Equal(t, 3, d1.Revision)
	d1Snap, err := friction.DecodeStoredSnapshot(d1.SnapshotJSON)
	require.NoError(t, err)
	assert.Empty(t, d1Snap.Counted)

	returnSnap := friction.StoredSnapshot{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		SessionsScanned: 1, Signals: []friction.Signal{sig1},
		Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: "s-pg-dr-1"}},
	}
	returnJSON, err := friction.EncodeStoredSnapshot(returnSnap)
	require.NoError(t, err)
	err = store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 2, 0, 0, 0, time.UTC), Revision: 3, SessionsScanned: 1,
		SnapshotJSON: returnJSON, SummaryJSON: friction.RenderSummaryJSON(returnSnap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(returnSnap.DigestSnapshot), MarkdownSHA256: "sha-stale", RunID: "run-stale",
	}, nil, nil)
	require.ErrorIs(t, err, frictiondb.ErrFrictionDigestConflict)

	require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 3, 0, 0, 0, time.UTC), Revision: 4, SessionsScanned: 1,
		SnapshotJSON: returnJSON, SummaryJSON: friction.RenderSummaryJSON(returnSnap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(returnSnap.DigestSnapshot), MarkdownSHA256: "sha-return", RunID: "run-return",
	}, nil, []frictiondb.FrictionPatternUpdate{{
		Fingerprint: fp, Kind: "error", Title: sig1.Title(),
		Date: "2026-09-14", SubjectID: "s-pg-dr-1", Ordinal: sig1.Ordinal, Occurrences: 1,
	}}))

	patterns, _, err = store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{fp}})
	require.NoError(t, err)
	require.Len(t, patterns, 1)
	assert.Equal(t, 2, patterns[0].SessionCount)
	assert.Equal(t, 2, patterns[0].OccurrenceCount)
}

func TestPGReadOnlyLegacyDigestWithoutCountedAndDroppedMembershipReturnsLiveCounts(t *testing.T) {
	t.Parallel()
	const schema = "agentsview_friction_pg_ro_legacy"
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()

	pg, err := Open(ctx, pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close()) })
	require.NoError(t, EnsureSchema(ctx, pg, schema))
	rwStore := &Store{pg: pg, ownedDB: pg}
	rwStore.DetectFrictionAvailability(ctx)

	makeSig := func(sid, date string) friction.Signal {
		t0, err := time.Parse("2006-01-02", date)
		require.NoError(t, err)
		return friction.Signal{
			Kind: friction.KindError, SubjectID: sid, SubjectKind: friction.SubjectSession,
			Detector: "error", ToolName: "Bash", Text: "pg readonly legacy dropped error",
			Ordinal: new(1), OccurredAt: t0.Add(10 * time.Hour),
		}
	}
	sig1 := makeSig("s-pg-ro-1", "2026-09-13")
	sig2 := makeSig("s-pg-ro-2", "2026-09-14")
	fp := sig1.Fingerprint()

	for _, item := range []struct {
		sid, date string
		sig       friction.Signal
	}{
		{"s-pg-ro-1", "2026-09-13", sig1},
		{"s-pg-ro-2", "2026-09-14", sig2},
	} {
		_, err = pg.ExecContext(ctx, `
			INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, friction_count, friction_rules_version, friction_hash)
			VALUES ($1, 'proj', 'm1', 'claude', $2, $3, 1, $4, 'h-' || $1)`,
			item.sid, item.date+"T10:00:00Z", item.date+"T11:00:00Z", friction.RulesVersion)
		require.NoError(t, err)
		_, err = pg.ExecContext(ctx, `
			INSERT INTO friction_findings (session_id, kind, detector, message_ordinal, tool_name, label, text, evidence, title, fingerprint, seq, rules_version)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 0, $11)`,
			item.sid, string(item.sig.Kind), item.sig.Detector, item.sig.Ordinal,
			item.sig.ToolName, item.sig.Label, item.sig.Text, item.sig.Evidence,
			item.sig.Title(), fp, friction.RulesVersion)
		require.NoError(t, err)
		snap := friction.StoredSnapshot{
			Date: item.date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			SessionsScanned: 1, Signals: []friction.Signal{item.sig},
			Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: item.sid}},
		}
		snapJSON, err := friction.EncodeStoredSnapshot(snap)
		require.NoError(t, err)
		require.NoError(t, rwStore.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
			Date: item.date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			BuiltAt: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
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
	_, err = pg.ExecContext(ctx,
		`UPDATE friction_digests SET snapshot_json = $1, sessions_scanned = 0 WHERE date = '2026-09-13'`,
		legacySnap)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `UPDATE sessions SET deleted_at = NOW() WHERE id = 's-pg-ro-1'`)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `DELETE FROM friction_digest_sessions WHERE date = '2026-09-13' AND subject_id = 's-pg-ro-1'`)
	require.NoError(t, err)

	// Open a read-only Store (FrictionAvailable() == false) without running startup repair.
	roStore := &Store{pg: pg}

	aboveThreshold, _, err := roStore.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{MinSessions: 2})
	require.NoError(t, err)
	assert.Empty(t, aboveThreshold, "read-only PG legacy pattern with only 1 live session must not satisfy MinSessions=2")

	live, _, err := roStore.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{MinSessions: 1})
	require.NoError(t, err)
	require.Len(t, live, 1)
	assert.Equal(t, 1, live[0].SessionCount)
	assert.Equal(t, 1, live[0].OccurrenceCount)
	assert.Equal(t, "2026-09-14", live[0].FirstSeenDate)
	assert.Equal(t, "2026-09-14", live[0].LastSeenDate)
}

func TestPGUpgradeRepairAndFullPushScrubPreUpgradeReplacedTranscriptAndPreventFiling(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		schema         string
		repairVia      string
		beforeBackfill bool
	}{
		{name: "startup_repair", schema: "agentsview_friction_pg_upg_startup", repairVia: "startup"},
		{name: "startup_before_backfill", schema: "agentsview_friction_pg_upg_startup_prebf", repairVia: "startup", beforeBackfill: true},
		{name: "full_push", schema: "agentsview_friction_pg_upg_fullpush", repairVia: "full_push", beforeBackfill: true},
		{name: "incremental_push_after_preupgrade_before_backfill", schema: "agentsview_friction_pg_upg_incpush", repairVia: "incremental_push", beforeBackfill: true},
		{name: "incremental_push_unrelated_session_before_backfill", schema: "agentsview_friction_pg_upg_unrelated", repairVia: "incremental_unrelated", beforeBackfill: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			pgURL := testPGURL(t)
			cleanNamedPGSchema(t, pgURL, tc.schema)

			local := testDB(t)
			const secretErr = "PRE-UPGRADE-REPLACED-SECRET-ERROR"

			seedLocal := func(sid, date, content, errText, hash string) friction.Signal {
				t0, err := time.Parse("2006-01-02", date)
				require.NoError(t, err)
				require.NoError(t, local.UpsertSession(ctx, db.Session{
					ID: sid, Project: "proj", Machine: "machine-a", Agent: "chatgpt",
					StartedAt: new(date + "T10:00:00Z"), EndedAt: new(date + "T11:00:00Z"),
					MessageCount: 2,
				}))
				require.NoError(t, local.InsertMessages(ctx, []db.Message{
					{SessionID: sid, Ordinal: 0, Role: "user", Content: content, Timestamp: date + "T10:00:00Z"},
					{SessionID: sid, Ordinal: 1, Role: "assistant", Content: "ok", Timestamp: date + "T10:01:00Z"},
				}))
				sig := friction.Signal{
					Kind: friction.KindError, SubjectID: sid, SubjectKind: friction.SubjectSession,
					Detector: "error", ToolName: "Bash", Text: errText, Evidence: "ev-" + sid,
					Ordinal: new(0), OccurredAt: t0.Add(10 * time.Hour),
				}
				require.NoError(t, coretest.ReplaceSessionFriction(ctx, local.DB, sid, []db.FrictionFinding{{
					SessionID: sid, Kind: string(sig.Kind), Detector: sig.Detector,
					MessageOrdinal: sig.Ordinal, ToolName: sig.ToolName, Text: sig.Text,
					Evidence: sig.Evidence, Title: sig.Title(), Fingerprint: sig.Fingerprint(),
					OccurredAt: new(sig.OccurredAt), Seq: 0, RulesVersion: friction.RulesVersion,
				}}, friction.RulesVersion, hash))
				return sig
			}

			sig1 := seedLocal("chatgpt:upg-1", "2026-09-14", secretErr, secretErr, "h-u1-v1")
			sig2 := seedLocal("chatgpt:upg-2", "2026-09-15", secretErr, secretErr, "h-u2-v1")
			fp := sig1.Fingerprint()

			syncer, err := New(ctx, pgURL, tc.schema, local, "machine-a", true, storage.PusherOptions{})
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, syncer.Close()) })
			pushed, err := syncer.Push(ctx, true, nil)
			require.NoError(t, err)
			require.Zero(t, pushed.Errors)

			store := &Store{pg: syncer.pg}
			store.DetectFrictionAvailability(ctx)

			for _, item := range []struct {
				sid, date string
				sig       friction.Signal
			}{
				{"chatgpt:upg-1", "2026-09-14", sig1},
				{"chatgpt:upg-2", "2026-09-15", sig2},
			} {
				snap := friction.StoredSnapshot{
					Date: item.date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
					SessionsScanned: 1, Signals: []friction.Signal{item.sig},
					Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: item.sid}},
				}
				snapJSON, err := friction.EncodeStoredSnapshot(snap)
				require.NoError(t, err)
				require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
					Date: item.date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
					BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
					SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
					Markdown: friction.RenderMarkdown(snap.DigestSnapshot), MarkdownSHA256: "sha-" + item.date, RunID: "run-" + item.date,
				}, []frictiondb.FrictionDigestSubject{
					{SubjectID: item.sid, Date: item.date, SubjectKind: friction.SubjectSession},
				}, []frictiondb.FrictionPatternUpdate{{
					Fingerprint: fp, Kind: "error", Title: item.sig.Title(),
					Date: item.date, SubjectID: item.sid, Ordinal: item.sig.Ordinal, Occurrences: 1,
				}}))
			}

			// Simulate a pre-PR replacement already pushed to PostgreSQL:
			// chatgpt:upg-1 now has clean messages and 0 findings on BOTH local
			// and PG, while Day 1's PG digest still holds secretErr!
			copyID, err := local.ReplaceSessionKeepingTrashedCopy(ctx, db.SessionBatchWrite{
				Session: db.Session{
					ID: "chatgpt:upg-1", Project: "proj", Machine: "machine-a", Agent: "chatgpt",
					StartedAt: new("2026-09-14T10:00:00Z"), EndedAt: new("2026-09-14T11:00:00Z"),
					MessageCount: 2,
				},
				Messages: []db.Message{
					{SessionID: "chatgpt:upg-1", Ordinal: 0, Role: "user", Content: "clean prompt", Timestamp: "2026-09-14T10:00:00Z"},
					{SessionID: "chatgpt:upg-1", Ordinal: 1, Role: "assistant", Content: "clean answer", Timestamp: "2026-09-14T10:01:00Z"},
				},
			})
			require.NoError(t, err)
			_, err = local.DeleteSessionIfTrashed(ctx, copyID)
			require.NoError(t, err)
			require.NoError(t, coretest.ReplaceSessionFriction(ctx, local.DB, "chatgpt:upg-1", nil, friction.RulesVersion, "h-u1-clean"))

			pgRulesVer := friction.RulesVersion
			pgHash := "h-u1-clean"
			if tc.beforeBackfill {
				pgRulesVer = ""
				pgHash = ""
			}
			_, err = syncer.pg.ExecContext(ctx, `DELETE FROM friction_findings WHERE session_id = 'chatgpt:upg-1'`)
			require.NoError(t, err)
			_, err = syncer.pg.ExecContext(ctx, `UPDATE sessions SET friction_count = 0, friction_rules_version = $1, friction_hash = $2 WHERE id = 'chatgpt:upg-1'`, pgRulesVer, pgHash)
			require.NoError(t, err)

			switch tc.repairVia {
			case "startup":
				require.NoError(t, store.reconcilePGOrphanAndTrashedFrictionSessions(ctx))
			case "full_push":
				pushed, err = syncer.Push(ctx, true, nil)
				require.NoError(t, err)
				require.Zero(t, pushed.Errors)
			case "incremental_push":
				pushed, err = syncer.Push(ctx, false, nil)
				require.NoError(t, err)
				require.Zero(t, pushed.Errors)
			case "incremental_unrelated":
				// Push the replacement first as if pre-upgrade PG already held
				// it, then re-seed the stale digest and push only one unrelated
				// session incrementally.
				pushed, err = syncer.Push(ctx, false, nil)
				require.NoError(t, err)
				require.Zero(t, pushed.Errors)
				_, err = syncer.pg.ExecContext(ctx, `DELETE FROM friction_findings WHERE session_id = 'chatgpt:upg-1'`)
				require.NoError(t, err)
				_, err = syncer.pg.ExecContext(ctx, `UPDATE sessions SET friction_count = 0, friction_rules_version = '', friction_hash = '' WHERE id = 'chatgpt:upg-1'`)
				require.NoError(t, err)
				// Restore the pre-upgrade stale digest and pattern count=2.
				prevDigest, err := store.GetFrictionDigest(ctx, "2026-09-14")
				require.NoError(t, err)
				require.NotNil(t, prevDigest)
				snap1 := friction.StoredSnapshot{
					Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
					SessionsScanned: 1, Signals: []friction.Signal{sig1},
					Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: "chatgpt:upg-1"}},
				}
				snap1JSON, err := friction.EncodeStoredSnapshot(snap1)
				require.NoError(t, err)
				require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
					Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
					BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: prevDigest.Revision + 1, SessionsScanned: 1,
					SnapshotJSON: snap1JSON, SummaryJSON: friction.RenderSummaryJSON(snap1.DigestSnapshot),
					Markdown: friction.RenderMarkdown(snap1.DigestSnapshot), MarkdownSHA256: "sha-stale-1", RunID: "run-stale-1",
				}, []frictiondb.FrictionDigestSubject{
					{SubjectID: "chatgpt:upg-1", Date: "2026-09-14", SubjectKind: friction.SubjectSession},
				}, []frictiondb.FrictionPatternUpdate{{
					Fingerprint: fp, Kind: "error", Title: sig1.Title(),
					Date: "2026-09-14", SubjectID: "chatgpt:upg-1", Ordinal: sig1.Ordinal, Occurrences: 1,
				}}))
				require.NoError(t, local.UpsertSession(ctx, db.Session{
					ID: "chatgpt:unrelated-1", Project: "proj", Machine: "machine-a", Agent: "chatgpt",
					StartedAt: new("2026-09-16T10:00:00Z"), EndedAt: new("2026-09-16T11:00:00Z"),
					MessageCount: 2,
				}))
				require.NoError(t, local.InsertMessages(ctx, []db.Message{
					{SessionID: "chatgpt:unrelated-1", Ordinal: 0, Role: "user", Content: "unrelated", Timestamp: "2026-09-16T10:00:00Z"},
					{SessionID: "chatgpt:unrelated-1", Ordinal: 1, Role: "assistant", Content: "ok", Timestamp: "2026-09-16T10:01:00Z"},
				}))
				pushed, err = syncer.Push(ctx, false, nil)
				require.NoError(t, err)
				require.Zero(t, pushed.Errors)
			}

			d1, err := store.GetFrictionDigest(ctx, "2026-09-14")
			require.NoError(t, err)
			assert.Zero(t, d1.SessionsScanned)
			assert.NotContains(t, string(d1.SnapshotJSON), secretErr)
			assert.NotContains(t, string(d1.Markdown), secretErr)

			patterns, _, err := store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{fp}})
			require.NoError(t, err)
			require.Len(t, patterns, 1)
			assert.Equal(t, 1, patterns[0].SessionCount)
			assert.Equal(t, "2026-09-15", patterns[0].FirstSeenDate)

			ks := katatest.New(t)
			conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: ks.Endpoint(), Project: katatest.DefaultProjectName})
			filer := &filing.Filer{
				Kata: conn, Store: store, PublicURL: "https://av.example.test/base",
				Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
			}
			rep, err := filer.Reconcile(ctx, filing.Policy{
				Kinds: friction.FileableKinds, Since: "2026-09-14", MinSessions: 2,
			})
			require.NoError(t, err)
			assert.Zero(t, rep)
			assert.Empty(t, ks.RequestsMatching(http.MethodPost, "/issues"))
		})
	}
}

func TestPGReviewWriterWithoutFindingsSelectCannotFileDeletedText(t *testing.T) {
	t.Parallel()
	const (
		schema   = "agentsview_pg_no_findings_select"
		role     = "av_review_writer_no_findings"
		password = "av-review-writer-no-findings"
	)
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()

	admin, err := Open(ctx, pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, admin.Close()) })
	require.NoError(t, EnsureSchema(ctx, admin, schema))

	const secretErr = "PG-NO-FINDINGS-SELECT-DELETED-SECRET"
	sig1 := friction.Signal{
		Kind: friction.KindError, SubjectID: "s-nof-1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: secretErr, Evidence: "ev-1", Ordinal: new(0),
	}
	sig2 := friction.Signal{
		Kind: friction.KindError, SubjectID: "s-nof-2", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: secretErr, Evidence: "ev-2", Ordinal: new(0),
	}
	fp := sig1.Fingerprint()

	adminStore := &Store{pg: admin}
	for _, item := range []struct {
		sid, date string
		sig       friction.Signal
		hasRow    bool
	}{
		// s-nof-1 simulates a pre-upgrade replaced session: 0 rows in
		// friction_findings, while Day 1's saved digest still holds secretErr.
		{"s-nof-1", "2026-09-14", sig1, false},
		{"s-nof-2", "2026-09-15", sig2, true},
	} {
		_, err = admin.ExecContext(ctx, `
			INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, friction_count, friction_rules_version)
			VALUES ($1, 'proj', 'm1', 'claude', $2, $3, $4, $5)`,
			item.sid, item.date+"T10:00:00Z", item.date+"T11:00:00Z",
			map[bool]int{true: 1, false: 0}[item.hasRow],
			map[bool]string{true: friction.RulesVersion, false: ""}[item.hasRow])
		require.NoError(t, err)
		if item.hasRow {
			_, err = admin.ExecContext(ctx, `
				INSERT INTO friction_findings (session_id, kind, detector, message_ordinal, tool_name, label, text, evidence, title, fingerprint, seq, rules_version)
				VALUES ($1, 'error', 'error', 0, 'Bash', '', $2, $3, $4, $5, 0, $6)`,
				item.sid, item.sig.Text, item.sig.Evidence, item.sig.Title(), fp, friction.RulesVersion)
			require.NoError(t, err)
		}
		snap := friction.StoredSnapshot{
			Date: item.date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			SessionsScanned: 1, Signals: []friction.Signal{item.sig},
			Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: item.sid}},
		}
		snapJSON, err := friction.EncodeStoredSnapshot(snap)
		require.NoError(t, err)
		require.NoError(t, adminStore.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
			Date: item.date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
			SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
			Markdown: friction.RenderMarkdown(snap.DigestSnapshot), MarkdownSHA256: "sha-" + item.date, RunID: "run-" + item.date,
		}, []frictiondb.FrictionDigestSubject{
			{SubjectID: item.sid, Date: item.date, SubjectKind: friction.SubjectSession},
		}, []frictiondb.FrictionPatternUpdate{{
			Fingerprint: fp, Kind: "error", Title: item.sig.Title(),
			Date: item.date, SubjectID: item.sid, Ordinal: item.sig.Ordinal, Occurrences: 1,
		}}))
	}

	// Also seed a cached friction_review insight referencing Day 1's revision
	// and containing the deleted marker so restricted readers must suppress it.
	insightID, err := adminStore.InsertInsight(ctx, annotationdb.Insight{
		Type:            "llm_canned",
		DateFrom:        "2026-09-14",
		DateTo:          "2026-09-14",
		Agent:           "claude",
		Model:           new("m"),
		Content:         "cached summary containing " + secretErr,
		Kind:            "friction_review",
		SchemaVersion:   "1",
		TemplateID:      "tpl",
		TemplateVersion: "1",
		AggregateHash:   "h",
		CacheKey:        "cache-nof-d1",
		CacheStatus:     "hit",
		ProvenanceJSON:  `{"source_versions":{"friction_digest_revision":"1"}}`,
		StructuredJSON:  `{}`,
	})
	require.NoError(t, err)

	// Also seed a sole-session pattern belonging ONLY to stale session
	// s-nof-sole so direct manual filing via Filer.File must fail closed for
	// restricted roles too.
	_, err = admin.ExecContext(ctx, `
		INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, friction_count, friction_rules_version, friction_hash)
		VALUES ('s-nof-sole', 'proj', 'm1', 'claude', '2026-09-13T10:00:00Z', '2026-09-13T11:00:00Z', 0, '', '')`)
	require.NoError(t, err)
	soleSig := friction.Signal{
		Kind: friction.KindError, SubjectID: "s-nof-sole", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "SOLE-DELETED-MARKER", Evidence: "ev-sole", Ordinal: new(1),
	}
	soleFP := soleSig.Fingerprint()
	soleSnap := friction.StoredSnapshot{
		Date: "2026-09-13", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		SessionsScanned: 1, Signals: []friction.Signal{soleSig},
		Counted: []friction.PatternSubject{{Fingerprint: soleFP, SubjectID: "s-nof-sole"}},
	}
	soleSnapJSON, err := friction.EncodeStoredSnapshot(soleSnap)
	require.NoError(t, err)
	require.NoError(t, adminStore.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-13", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: soleSnapJSON, SummaryJSON: friction.RenderSummaryJSON(soleSnap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(soleSnap.DigestSnapshot), MarkdownSHA256: "sha-sole", RunID: "run-sole",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: "s-nof-sole", Date: "2026-09-13", SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{{
		Fingerprint: soleFP, Kind: "error", Title: soleSig.Title(),
		Date: "2026-09-13", SubjectID: "s-nof-sole", Ordinal: soleSig.Ordinal, Occurrences: 1,
	}}))

	_, _ = admin.ExecContext(ctx, "DROP OWNED BY "+role)
	_, _ = admin.ExecContext(ctx, "DROP ROLE IF EXISTS "+role)
	_, err = admin.ExecContext(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD '"+password+"'")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), "DROP OWNED BY "+role)
		_, _ = admin.ExecContext(context.Background(), "DROP ROLE IF EXISTS "+role)
	})
	_, err = admin.ExecContext(ctx, `
		GRANT USAGE ON SCHEMA `+schema+` TO `+role+`;
		GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA `+schema+` TO `+role+`;
		GRANT USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA `+schema+` TO `+role+`;
		REVOKE ALL ON `+schema+`.friction_findings FROM `+role+`;`)
	require.NoError(t, err)

	roleURL, err := url.Parse(pgURL)
	require.NoError(t, err)
	roleURL.User = url.UserPassword(role, password)
	rolePG, err := Open(ctx, roleURL.String(), schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rolePG.Close()) })

	roleStore := &Store{pg: rolePG, ownedDB: rolePG}
	roleStore.DetectFrictionAvailability(ctx)
	assert.False(t, roleStore.FrictionAvailable(), "role lacking friction_findings SELECT must not advertise FrictionAvailable")

	// Even if reconciliation is invoked directly with frictionAvailable forced,
	// it must fail closed with a read-only / insufficient-privilege error.
	roleStore.runtimeState().frictionAvailable.Store(true)
	err = roleStore.reconcilePGOrphanAndTrashedFrictionSessions(ctx)
	require.Error(t, err)
	assert.True(t, IsReadOnlyError(err), "missing friction_findings SELECT must fail closed as insufficient privilege, got %v", err)
	roleStore.runtimeState().frictionAvailable.Store(false)

	// Digests (JSON + Markdown), cached summaries, pattern listing, and filing
	// must all fail closed so deleted text is never exposed or filed.
	d1, err := roleStore.GetFrictionDigest(ctx, "2026-09-14")
	require.NoError(t, err)
	assert.Nil(t, d1, "role lacking friction_findings SELECT must fail closed on GetFrictionDigest")

	roleDigests, err := roleStore.ListFrictionDigests(ctx, "2026-09-13", "2026-09-15")
	require.NoError(t, err)
	assert.Empty(t, roleDigests, "role lacking friction_findings SELECT must fail closed on ListFrictionDigests")

	ins, err := roleStore.GetInsight(ctx, insightID)
	require.NoError(t, err)
	assert.Nil(t, ins, "role lacking friction_findings SELECT must hide cached friction_review insight")
	cached, err := roleStore.GetCachedInsight(ctx, "cache-nof-d1")
	require.NoError(t, err)
	assert.Nil(t, cached)
	listedIns, err := roleStore.ListInsights(ctx, annotationdb.InsightFilter{Type: "llm_canned"})
	require.NoError(t, err)
	assert.Empty(t, listedIns)

	patterns, _, err := roleStore.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{fp}})
	require.NoError(t, err)
	assert.Empty(t, patterns, "role lacking friction_findings SELECT must fail closed on ListFrictionPatterns")

	ks := katatest.New(t)
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: ks.Endpoint(), Project: katatest.DefaultProjectName})
	filer := &filing.Filer{
		Kata: conn, Store: roleStore, PublicURL: "https://av.example.test/base",
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}
	rep, err := filer.Reconcile(ctx, filing.Policy{
		Kinds: friction.FileableKinds, Since: "2026-09-13", MinSessions: 2,
	})
	require.NoError(t, err)
	assert.Zero(t, rep)
	_, err = filer.File(ctx, soleFP)
	require.ErrorIs(t, err, filing.ErrPatternNotFound)
	assert.Empty(t, ks.RequestsMatching(http.MethodPost, "/issues"))

	// Separate role: has SELECT on friction_findings and write grants on review
	// tables, but lacks DELETE on insights. Startup reconciliation downgrades
	// FrictionAvailable, so read-time filtering must strip deleted text from
	// digests, cached summaries, patterns, and both auto and manual filing.
	const (
		roleNoInsDel = "av_review_writer_no_ins_del"
		passNoInsDel = "av-review-writer-no-ins-del"
	)
	_, _ = admin.ExecContext(ctx, "DROP OWNED BY "+roleNoInsDel)
	_, _ = admin.ExecContext(ctx, "DROP ROLE IF EXISTS "+roleNoInsDel)
	_, err = admin.ExecContext(ctx, "CREATE ROLE "+roleNoInsDel+" LOGIN PASSWORD '"+passNoInsDel+"'")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), "DROP OWNED BY "+roleNoInsDel)
		_, _ = admin.ExecContext(context.Background(), "DROP ROLE IF EXISTS "+roleNoInsDel)
	})
	_, err = admin.ExecContext(ctx, `
		GRANT USAGE ON SCHEMA `+schema+` TO `+roleNoInsDel+`;
		GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA `+schema+` TO `+roleNoInsDel+`;
		GRANT USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA `+schema+` TO `+roleNoInsDel+`;
		REVOKE DELETE ON `+schema+`.insights FROM `+roleNoInsDel+`;`)
	require.NoError(t, err)

	role2URL, err := url.Parse(pgURL)
	require.NoError(t, err)
	role2URL.User = url.UserPassword(roleNoInsDel, passNoInsDel)
	role2PG, err := Open(ctx, role2URL.String(), schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, role2PG.Close()) })

	role2Store := &Store{pg: role2PG, ownedDB: role2PG}
	role2Store.DetectFrictionAvailability(ctx)
	require.True(t, role2Store.FrictionAvailable())
	err = role2Store.reconcilePGOrphanAndTrashedFrictionSessions(ctx)
	require.Error(t, err)
	require.True(t, IsReadOnlyError(err))
	role2Store.runtimeState().frictionAvailable.Store(false)

	d1Sanitized, err := role2Store.GetFrictionDigest(ctx, "2026-09-14")
	require.NoError(t, err)
	require.NotNil(t, d1Sanitized)
	assert.Zero(t, d1Sanitized.SessionsScanned)
	assert.NotContains(t, string(d1Sanitized.SnapshotJSON), secretErr)
	assert.NotContains(t, string(d1Sanitized.Markdown), secretErr)

	role2Digests, err := role2Store.ListFrictionDigests(ctx, "2026-09-13", "2026-09-15")
	require.NoError(t, err)
	require.Len(t, role2Digests, 3)
	assert.Equal(t, 1, role2Digests[0].SessionsScanned, "live 2026-09-15 digest must count 1")
	assert.Equal(t, 0, role2Digests[1].SessionsScanned, "read-only ListFrictionDigests must report 0 for stale 2026-09-14")
	assert.Equal(t, 0, role2Digests[2].SessionsScanned, "read-only ListFrictionDigests must report 0 for stale 2026-09-13")

	ins2, err := role2Store.GetInsight(ctx, insightID)
	require.NoError(t, err)
	assert.Nil(t, ins2, "role lacking insights DELETE must hide stale cached summary")

	pats2, _, err := role2Store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{fp}})
	require.NoError(t, err)
	require.Len(t, pats2, 1)
	assert.Equal(t, 1, pats2[0].SessionCount)
	assert.Equal(t, "s-nof-2", pats2[0].LastSubjectID)

	solePats2, _, err := role2Store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{soleFP}})
	require.NoError(t, err)
	assert.Empty(t, solePats2, "sole replaced-session pattern must disappear under read-only filtering")

	ks2 := katatest.New(t)
	conn2 := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: ks2.Endpoint(), Project: katatest.DefaultProjectName})
	filer2 := &filing.Filer{
		Kata: conn2, Store: role2Store, PublicURL: "https://av.example.test/base",
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}
	rep2, err := filer2.Reconcile(ctx, filing.Policy{
		Kinds: friction.FileableKinds, Since: "2026-09-13", MinSessions: 2,
	})
	require.NoError(t, err)
	assert.Zero(t, rep2)
	_, err = filer2.File(ctx, soleFP)
	require.ErrorIs(t, err, filing.ErrPatternNotFound)
	assert.Empty(t, ks2.RequestsMatching(http.MethodPost, "/issues"))
}

func TestPGTrashRestoreMaskedFindingPreservesPausedFingerprint(t *testing.T) {
	t.Parallel()
	const schema = "agentsview_friction_masked_restore"
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()

	pg, err := Open(ctx, pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close()) })
	require.NoError(t, EnsureSchema(ctx, pg, schema))
	store := &Store{pg: pg, ownedDB: pg}
	store.DetectFrictionAvailability(ctx)
	require.True(t, store.FrictionAvailable())

	// Synthetic AWS access key (non-placeholder) triggers masking on digest
	// save while preserving the unmasked fingerprint in StoredFingerprint.
	const errText = "denied for AKIA9X8W7V6U5T4S3R2Q"
	unmaskedSig := friction.Signal{
		Kind: friction.KindError, SubjectID: "s-mask-1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: errText, Evidence: errText, Ordinal: new(1),
	}
	origFP := unmaskedSig.Fingerprint()

	for _, item := range []struct{ sid, date string }{
		{"s-mask-1", "2026-09-14"},
		{"s-mask-2", "2026-09-15"},
	} {
		_, err = pg.ExecContext(ctx, `
			INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, friction_count, friction_rules_version, friction_hash)
			VALUES ($1, 'proj', 'm1', 'claude', $2, $3, 1, $4, 'h')`,
			item.sid, item.date+"T10:00:00Z", item.date+"T11:00:00Z", friction.RulesVersion)
		require.NoError(t, err)
		finding := db.FrictionFinding{
			SessionID: item.sid, Kind: string(friction.KindError), Detector: "error",
			MessageOrdinal: new(1), ToolName: "Bash", Text: errText, Evidence: errText,
			Title: unmaskedSig.Title(), Fingerprint: origFP, Seq: 0, RulesVersion: friction.RulesVersion,
		}
		_, err = pg.ExecContext(ctx, `
			INSERT INTO friction_findings (session_id, kind, detector, message_ordinal, tool_name, label, text, evidence, title, fingerprint, occurred_at, seq, rules_version)
			VALUES ($1, $2, $3, $4, $5, '', $6, $7, $8, $9, $10, 0, $11)`,
			finding.SessionID, finding.Kind, finding.Detector, *finding.MessageOrdinal,
			finding.ToolName, finding.Text, finding.Evidence, finding.Title, finding.Fingerprint,
			item.date+"T10:05:00Z", friction.RulesVersion)
		require.NoError(t, err)
		sig := finding.ToDigestSignal(friction.Dims{Agent: "claude", Machine: "m1"}, friction.SubjectSession)
		require.Equal(t, origFP, sig.Fingerprint())
		require.NotEmpty(t, sig.StoredFingerprint)
		snap := friction.StoredSnapshot{
			Date: item.date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			SessionsScanned: 1, Signals: []friction.Signal{sig},
			Counted: []friction.PatternSubject{{Fingerprint: origFP, SubjectID: item.sid}},
		}
		snapJSON, err := friction.EncodeStoredSnapshot(snap)
		require.NoError(t, err)
		require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
			Date: item.date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
			BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
			SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
			Markdown: friction.RenderMarkdown(snap.DigestSnapshot), MarkdownSHA256: "sha-" + item.date, RunID: "run-" + item.date,
		}, []frictiondb.FrictionDigestSubject{
			{SubjectID: item.sid, Date: item.date, SubjectKind: friction.SubjectSession},
		}, []frictiondb.FrictionPatternUpdate{{
			Fingerprint: origFP, Kind: "error", Title: sig.Title(),
			Date: item.date, SubjectID: item.sid, Ordinal: sig.Ordinal, Occurrences: 1,
		}}))
	}

	require.NoError(t, store.SaveFrictionFilingState(ctx, frictiondb.FrictionFilingState{
		Fingerprint: origFP, State: frictiondb.FrictionFilingPaused,
		UpdatedAt: time.Date(2026, 9, 16, 8, 0, 0, 0, time.UTC),
	}))

	_, err = store.SoftDeleteSessions(ctx, []string{"s-mask-2"})
	require.NoError(t, err)
	restored, err := store.RestoreSession(ctx, "s-mask-2")
	require.NoError(t, err)
	require.Equal(t, int64(1), restored)

	patterns, _, err := store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Kind: string(friction.KindError)})
	require.NoError(t, err)
	require.Len(t, patterns, 1, "restoring a masked finding must preserve its stored fingerprint")
	assert.Equal(t, origFP, patterns[0].Fingerprint)
	assert.Equal(t, 2, patterns[0].SessionCount)
	require.NotNil(t, patterns[0].Filing)
	assert.Equal(t, frictiondb.FrictionFilingPaused, patterns[0].Filing.State)

	ks := katatest.New(t)
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: ks.Endpoint(), Project: katatest.DefaultProjectName})
	filer := &filing.Filer{
		Kata: conn, Store: store, PublicURL: "https://av.example.test/base",
		Now: func() time.Time { return time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC) },
	}
	rep, err := filer.Reconcile(ctx, filing.Policy{
		Kinds: friction.FileableKinds, Since: "2026-09-14", MinSessions: 2,
	})
	require.NoError(t, err)
	assert.Zero(t, rep)
	assert.Empty(t, ks.RequestsMatching(http.MethodPost, "/issues"))
}

func TestPGReconcileConcurrentRebuildPreservesFreshDigest(t *testing.T) {
	t.Parallel()
	const schema = "agentsview_friction_reconcile_race"
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()

	pg, err := Open(ctx, pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close()) })
	require.NoError(t, EnsureSchema(ctx, pg, schema))
	store := &Store{pg: pg, ownedDB: pg}
	store.DetectFrictionAvailability(ctx)
	require.True(t, store.FrictionAvailable())

	oldSig := friction.Signal{
		Kind: friction.KindError, SubjectID: "s-race-1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "old stale error", Ordinal: new(1),
	}
	newSig := friction.Signal{
		Kind: friction.KindError, SubjectID: "s-race-1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "fresh rebuilt error", Ordinal: new(2),
	}
	oldFP := oldSig.Fingerprint()
	newFP := newSig.Fingerprint()

	_, err = pg.ExecContext(ctx, `
		INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, friction_count, friction_rules_version, friction_hash)
		VALUES ('s-race-1', 'proj', 'm1', 'claude', '2026-09-14T10:00:00Z', '2026-09-14T11:00:00Z', 1, $1, 'h-new')`,
		friction.RulesVersion)
	require.NoError(t, err)
	// Current finding is newSig, while rev 1 digest still holds oldSig.
	_, err = pg.ExecContext(ctx, `
		INSERT INTO friction_findings (session_id, kind, detector, message_ordinal, tool_name, label, text, evidence, title, fingerprint, occurred_at, seq, rules_version)
		VALUES ('s-race-1', 'error', 'error', 2, 'Bash', '', 'fresh rebuilt error', '', $1, $2, '2026-09-14T10:05:00Z', 0, $3)`,
		newSig.Title(), newFP, friction.RulesVersion)
	require.NoError(t, err)

	rev1Snap := friction.StoredSnapshot{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		SessionsScanned: 1, Signals: []friction.Signal{oldSig},
		Counted: []friction.PatternSubject{{Fingerprint: oldFP, SubjectID: "s-race-1"}},
	}
	rev1JSON, err := friction.EncodeStoredSnapshot(rev1Snap)
	require.NoError(t, err)
	require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: rev1JSON, SummaryJSON: friction.RenderSummaryJSON(rev1Snap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(rev1Snap.DigestSnapshot), MarkdownSHA256: "sha-r1", RunID: "run-r1",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: "s-race-1", Date: "2026-09-14", SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{{
		Fingerprint: oldFP, Kind: "error", Title: oldSig.Title(),
		Date: "2026-09-14", SubjectID: "s-race-1", Ordinal: oldSig.Ordinal, Occurrences: 1,
	}}))

	// Interleave a complete fresh rebuild at revision 2 between the pre-lock
	// stale scan and the locked reconciliation transaction.
	interleaved := false
	err = reconcilePGFrictionOnDBWithHook(ctx, store.pg, store.beginTx, nil, true, func() {
		interleaved = true
		rev2Snap := friction.StoredSnapshot{
			Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
			SessionsScanned: 1, Signals: []friction.Signal{newSig},
			Counted: []friction.PatternSubject{{Fingerprint: newFP, SubjectID: "s-race-1"}},
		}
		rev2JSON, encErr := friction.EncodeStoredSnapshot(rev2Snap)
		require.NoError(t, encErr)
		require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
			Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
			BuiltAt: time.Date(2026, 9, 15, 1, 0, 0, 0, time.UTC), Revision: 2, SessionsScanned: 1,
			SnapshotJSON: rev2JSON, SummaryJSON: friction.RenderSummaryJSON(rev2Snap.DigestSnapshot),
			Markdown: friction.RenderMarkdown(rev2Snap.DigestSnapshot), MarkdownSHA256: "sha-r2", RunID: "run-r2",
		}, []frictiondb.FrictionDigestSubject{
			{SubjectID: "s-race-1", Date: "2026-09-14", SubjectKind: friction.SubjectSession},
		}, []frictiondb.FrictionPatternUpdate{{
			Fingerprint: newFP, Kind: "error", Title: newSig.Title(),
			Date: "2026-09-14", SubjectID: "s-race-1", Ordinal: newSig.Ordinal, Occurrences: 1,
		}}))
	})
	require.NoError(t, err)
	require.True(t, interleaved)

	// Revalidation under the write lock must preserve rev 2's fresh digest and
	// pattern rather than erasing s-race-1 into an empty rev 3 digest.
	got, err := store.GetFrictionDigest(ctx, "2026-09-14")
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, 2, got.Revision)
	assert.Equal(t, 1, got.SessionsScanned)
	assert.Contains(t, string(got.SnapshotJSON), "fresh rebuilt error")

	freshPats, _, err := store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{newFP}})
	require.NoError(t, err)
	require.Len(t, freshPats, 1)
	assert.Equal(t, 1, freshPats[0].SessionCount)
}

func TestPGPartialRewriteRestoreAndOversizedUnverifiedFailClosed(t *testing.T) {
	restore := db.SetFrictionVerifyMaxRowsForTest(3)
	t.Cleanup(restore)

	const schema = "agentsview_friction_partial_oversized_restore"
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()

	pg, err := Open(ctx, pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close()) })
	require.NoError(t, EnsureSchema(ctx, pg, schema))
	store := &Store{pg: pg, ownedDB: pg}
	store.DetectFrictionAvailability(ctx)
	require.True(t, store.FrictionAvailable())

	// 1. Partial rewrite on read-only PG keeps surviving signal and session count = 1.
	keepSig := friction.Signal{
		Kind: friction.KindError, SubjectID: "pg-part-1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "PG-PARTIAL-KEEP", Ordinal: new(1),
	}
	dropSig := friction.Signal{
		Kind: friction.KindError, SubjectID: "pg-part-1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "PG-PARTIAL-DROP", Ordinal: new(3),
	}
	keepFP, dropFP := keepSig.Fingerprint(), dropSig.Fingerprint()

	_, err = pg.ExecContext(ctx, `
		INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, message_count, friction_count, friction_rules_version, friction_hash)
		VALUES ('pg-part-1', 'proj', 'm1', 'claude', '2026-09-13T10:00:00Z', '2026-09-13T11:00:00Z', 2, 1, $1, 'h')`,
		friction.RulesVersion)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `
		INSERT INTO friction_findings (session_id, kind, detector, message_ordinal, tool_name, label, text, evidence, title, fingerprint, occurred_at, seq, rules_version)
		VALUES ('pg-part-1', 'error', 'error', 1, 'Bash', '', 'PG-PARTIAL-KEEP', '', $1, $2, '2026-09-13T10:01:00Z', 0, $3)`,
		keepSig.Title(), keepFP, friction.RulesVersion)
	require.NoError(t, err)

	partSnap := friction.StoredSnapshot{
		Date: "2026-09-13", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		SessionsScanned: 1, Signals: []friction.Signal{keepSig, dropSig},
		Counted: []friction.PatternSubject{
			{Fingerprint: keepFP, SubjectID: "pg-part-1"},
			{Fingerprint: dropFP, SubjectID: "pg-part-1"},
		},
	}
	partJSON, err := friction.EncodeStoredSnapshot(partSnap)
	require.NoError(t, err)
	require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-13", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: partJSON, SummaryJSON: friction.RenderSummaryJSON(partSnap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(partSnap.DigestSnapshot), MarkdownSHA256: "sha-p1", RunID: "run-p1",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: "pg-part-1", Date: "2026-09-13", SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{
		{Fingerprint: keepFP, Kind: "error", Title: keepSig.Title(), Date: "2026-09-13", SubjectID: "pg-part-1", Ordinal: keepSig.Ordinal, Occurrences: 1},
		{Fingerprint: dropFP, Kind: "error", Title: dropSig.Title(), Date: "2026-09-13", SubjectID: "pg-part-1", Ordinal: dropSig.Ordinal, Occurrences: 1},
	}))

	roStore := &Store{pg: pg}
	require.False(t, roStore.FrictionAvailable())
	roD, err := roStore.GetFrictionDigest(ctx, "2026-09-13")
	require.NoError(t, err)
	assert.Equal(t, 1, roD.SessionsScanned)
	assert.Contains(t, string(roD.SnapshotJSON), "PG-PARTIAL-KEEP")
	assert.NotContains(t, string(roD.SnapshotJSON), "PG-PARTIAL-DROP")

	roList, err := roStore.ListFrictionDigests(ctx, "2026-09-13", "2026-09-13")
	require.NoError(t, err)
	require.Len(t, roList, 1)
	assert.Equal(t, 1, roList[0].SessionsScanned)

	roPats, _, err := roStore.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{keepFP, dropFP}})
	require.NoError(t, err)
	require.Len(t, roPats, 1)
	assert.Equal(t, keepFP, roPats[0].Fingerprint)

	// 2. Oversized unverified session (> 3 messages, empty friction_rules_version)
	// fails closed on startup reconciliation and blocks manual Kata filing.
	bigSig := friction.Signal{
		Kind: friction.KindError, SubjectID: "pg-big-1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "PG-OVERSIZED-SECRET", Ordinal: new(1),
	}
	bigFP := bigSig.Fingerprint()
	_, err = pg.ExecContext(ctx, `
		INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, message_count, friction_count, friction_rules_version, friction_hash)
		VALUES ('pg-big-1', 'proj', 'm1', 'claude', '2026-09-14T10:00:00Z', '2026-09-14T11:00:00Z', 4, 1, '', 'h')`)
	require.NoError(t, err)
	for ord := range 4 {
		_, err = pg.ExecContext(ctx, `
			INSERT INTO messages (session_id, ordinal, role, content, timestamp, content_length)
			VALUES ('pg-big-1', $1, 'user', 'clean', '2026-09-14T10:00:00Z', 5)`, ord)
		require.NoError(t, err)
	}
	_, err = pg.ExecContext(ctx, `
		INSERT INTO friction_findings (session_id, kind, detector, message_ordinal, tool_name, label, text, evidence, title, fingerprint, occurred_at, seq, rules_version)
		VALUES ('pg-big-1', 'error', 'error', 1, 'Bash', '', 'PG-OVERSIZED-SECRET', '', $1, $2, '2026-09-14T10:01:00Z', 0, $3)`,
		bigSig.Title(), bigFP, friction.RulesVersion)
	require.NoError(t, err)

	bigSnap := friction.StoredSnapshot{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		SessionsScanned: 1, Signals: []friction.Signal{bigSig},
		Counted: []friction.PatternSubject{{Fingerprint: bigFP, SubjectID: "pg-big-1"}},
	}
	bigJSON, err := friction.EncodeStoredSnapshot(bigSnap)
	require.NoError(t, err)
	require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-14", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 15, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: bigJSON, SummaryJSON: friction.RenderSummaryJSON(bigSnap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(bigSnap.DigestSnapshot), MarkdownSHA256: "sha-b1", RunID: "run-b1",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: "pg-big-1", Date: "2026-09-14", SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{{
		Fingerprint: bigFP, Kind: "error", Title: bigSig.Title(), Date: "2026-09-14",
		SubjectID: "pg-big-1", Ordinal: bigSig.Ordinal, Occurrences: 1,
	}}))

	// 3. Rewritten trashed session on PG must not resurrect stale findings on Restore.
	trSig := friction.Signal{
		Kind: friction.KindError, SubjectID: "pg-tr-1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "PG-TRASH-REWRITE-SECRET", Ordinal: new(1),
	}
	trFP := trSig.Fingerprint()
	_, err = pg.ExecContext(ctx, `
		INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, deleted_at, message_count, friction_count, friction_rules_version, friction_hash)
		VALUES ('pg-tr-1', 'proj', 'm1', 'claude', '2026-09-15T10:00:00Z', '2026-09-15T11:00:00Z', '2026-09-15T12:00:00Z', 2, 1, '', 'h')`)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `
		INSERT INTO messages (session_id, ordinal, role, content, timestamp, content_length)
		VALUES ('pg-tr-1', 0, 'user', 'hi', '2026-09-15T10:00:00Z', 2),
		       ('pg-tr-1', 1, 'assistant', 'clean', '2026-09-15T10:00:01Z', 5)`)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `
		INSERT INTO friction_findings (session_id, kind, detector, message_ordinal, tool_name, label, text, evidence, title, fingerprint, occurred_at, seq, rules_version)
		VALUES ('pg-tr-1', 'error', 'error', 1, 'Bash', '', 'PG-TRASH-REWRITE-SECRET', '', $1, $2, '2026-09-15T10:01:00Z', 0, $3)`,
		trSig.Title(), trFP, friction.RulesVersion)
	require.NoError(t, err)
	trSnap := friction.StoredSnapshot{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		SessionsScanned: 1, Signals: []friction.Signal{trSig},
		Counted: []friction.PatternSubject{{Fingerprint: trFP, SubjectID: "pg-tr-1"}},
	}
	trJSON, err := friction.EncodeStoredSnapshot(trSnap)
	require.NoError(t, err)
	require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: trJSON, SummaryJSON: friction.RenderSummaryJSON(trSnap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(trSnap.DigestSnapshot), MarkdownSHA256: "sha-t1", RunID: "run-t1",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: "pg-tr-1", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{{
		Fingerprint: trFP, Kind: "error", Title: trSig.Title(), Date: "2026-09-15",
		SubjectID: "pg-tr-1", Ordinal: trSig.Ordinal, Occurrences: 1,
	}}))

	require.NoError(t, store.reconcilePGOrphanAndTrashedFrictionSessions(ctx))

	// Check partial rewrite writable reconciliation preserved keepSig and dropped dropSig.
	rwPart, err := store.GetFrictionDigest(ctx, "2026-09-13")
	require.NoError(t, err)
	assert.Equal(t, 1, rwPart.SessionsScanned)
	assert.Contains(t, string(rwPart.SnapshotJSON), "PG-PARTIAL-KEEP")
	assert.NotContains(t, string(rwPart.SnapshotJSON), "PG-PARTIAL-DROP")

	// Check oversized unverified session scrubbed & manual filing blocked.
	rwBig, err := store.GetFrictionDigest(ctx, "2026-09-14")
	require.NoError(t, err)
	assert.Zero(t, rwBig.SessionsScanned)
	assert.NotContains(t, string(rwBig.SnapshotJSON), "PG-OVERSIZED-SECRET")

	ks := katatest.New(t)
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: ks.Endpoint(), Project: katatest.DefaultProjectName})
	filer := &filing.Filer{
		Kata: conn, Store: store, PublicURL: "https://av.example.test/base",
		Now: func() time.Time { return time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC) },
	}
	_, err = filer.File(ctx, bigFP)
	require.ErrorIs(t, err, filing.ErrPatternNotFound)

	// Restore pg-tr-1: stale findings must not return to digest or patterns.
	_, err = store.RestoreSession(ctx, "pg-tr-1")
	require.NoError(t, err)
	rwTr, err := store.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	assert.NotContains(t, string(rwTr.SnapshotJSON), "PG-TRASH-REWRITE-SECRET")
	_, err = filer.File(ctx, trFP)
	require.ErrorIs(t, err, filing.ErrPatternNotFound)
	assert.Empty(t, ks.RequestsMatching(http.MethodPost, "/issues"))
}

func TestPGReadOnlyDateFilterRestrictedRestoreAndReconcileTrashNoDeadlock(t *testing.T) {
	t.Parallel()
	const (
		schema = "agentsview_friction_rodate_restr_dl"
		role   = "av_restr_restore_role"
		pass   = "av_restr_restore_pw"
	)
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()

	pg, err := Open(ctx, pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pg.Close()) })
	require.NoError(t, EnsureSchema(ctx, pg, schema))
	store := &Store{pg: pg, ownedDB: pg}
	store.DetectFrictionAvailability(ctx)
	require.True(t, store.FrictionAvailable())

	// 1. Read-only PG ListFrictionFindings(Date) must exclude sessions whose
	// signals on that date were replaced with a newer finding.
	oldSig := friction.Signal{
		Kind: friction.KindError, SubjectID: "pg-rodate-1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "PG-RODATE-OLD", Ordinal: new(1),
	}
	newSig := friction.Signal{
		Kind: friction.KindError, SubjectID: "pg-rodate-1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "PG-RODATE-NEW", Ordinal: new(1),
	}
	_, err = pg.ExecContext(ctx, `
		INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, message_count, friction_count, friction_rules_version, friction_hash)
		VALUES ('pg-rodate-1', 'proj', 'm1', 'claude', '2026-09-15T10:00:00Z', '2026-09-15T11:00:00Z', 2, 1, $1, 'h')`,
		friction.RulesVersion)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `
		INSERT INTO friction_findings (session_id, kind, detector, message_ordinal, tool_name, label, text, evidence, title, fingerprint, occurred_at, seq, rules_version)
		VALUES ('pg-rodate-1', 'error', 'error', 1, 'Bash', '', 'PG-RODATE-NEW', '', $1, $2, '2026-09-17T10:00:00Z', 0, $3)`,
		newSig.Title(), newSig.Fingerprint(), friction.RulesVersion)
	require.NoError(t, err)
	oldSnap := friction.StoredSnapshot{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		SessionsScanned: 1, Signals: []friction.Signal{oldSig},
		Counted: []friction.PatternSubject{{Fingerprint: oldSig.Fingerprint(), SubjectID: "pg-rodate-1"}},
	}
	oldJSON, err := friction.EncodeStoredSnapshot(oldSnap)
	require.NoError(t, err)
	require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-15", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 16, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: oldJSON, SummaryJSON: friction.RenderSummaryJSON(oldSnap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(oldSnap.DigestSnapshot), MarkdownSHA256: "sha-rd1", RunID: "run-rd1",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: "pg-rodate-1", Date: "2026-09-15", SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{{
		Fingerprint: oldSig.Fingerprint(), Kind: "error", Title: oldSig.Title(), Date: "2026-09-15",
		SubjectID: "pg-rodate-1", Ordinal: oldSig.Ordinal, Occurrences: 1,
	}}))

	roStore := &Store{pg: pg, ownedDB: pg}
	roStore.runtimeState().frictionAvailable.Store(false)
	roD, err := roStore.GetFrictionDigest(ctx, "2026-09-15")
	require.NoError(t, err)
	assert.Zero(t, roD.SessionsScanned)
	roFindings, _, err := roStore.ListFrictionFindings(ctx, frictiondb.FrictionFindingFilter{Date: "2026-09-15"})
	require.NoError(t, err)
	assert.Empty(t, roFindings)

	// 2. Restricted PG restore of a rewritten, pre-upgrade trashed session
	// (still present in prior.Signals) must fail closed without DELETE on
	// friction_findings or insights instead of keeping stale stored data.
	resSig := friction.Signal{
		Kind: friction.KindError, SubjectID: "pg-restr-1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "PG-RESTR-STALE", Ordinal: new(1),
	}
	resFP := resSig.Fingerprint()
	_, err = pg.ExecContext(ctx, `
		INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, deleted_at, message_count, friction_count, friction_rules_version, friction_hash)
		VALUES ('pg-restr-1', 'proj', 'm1', 'claude', '2026-09-16T10:00:00Z', '2026-09-16T11:00:00Z', '2026-09-16T12:00:00Z', 2, 1, '', 'h')`)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `
		INSERT INTO messages (session_id, ordinal, role, content, timestamp, content_length)
		VALUES ('pg-restr-1', 0, 'user', 'hi', '2026-09-16T10:00:00Z', 2),
		       ('pg-restr-1', 1, 'assistant', 'clean', '2026-09-16T10:00:01Z', 5)`)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `
		INSERT INTO friction_findings (session_id, kind, detector, message_ordinal, tool_name, label, text, evidence, title, fingerprint, occurred_at, seq, rules_version)
		VALUES ('pg-restr-1', 'error', 'error', 1, 'Bash', '', 'PG-RESTR-STALE', '', $1, $2, '2026-09-16T10:01:00Z', 0, $3)`,
		resSig.Title(), resFP, friction.RulesVersion)
	require.NoError(t, err)
	resSnap := friction.StoredSnapshot{
		Date: "2026-09-16", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		SessionsScanned: 1, Signals: []friction.Signal{resSig},
		Counted: []friction.PatternSubject{{Fingerprint: resFP, SubjectID: "pg-restr-1"}},
	}
	resJSON, err := friction.EncodeStoredSnapshot(resSnap)
	require.NoError(t, err)
	require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-16", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 17, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: resJSON, SummaryJSON: friction.RenderSummaryJSON(resSnap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(resSnap.DigestSnapshot), MarkdownSHA256: "sha-rs1", RunID: "run-rs1",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: "pg-restr-1", Date: "2026-09-16", SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{{
		Fingerprint: resFP, Kind: "error", Title: resSig.Title(), Date: "2026-09-16",
		SubjectID: "pg-restr-1", Ordinal: resSig.Ordinal, Occurrences: 1,
	}}))
	_, err = store.InsertInsight(ctx, annotationdb.Insight{
		Type: "llm_canned", Kind: "friction_review", DateFrom: "2026-09-16", DateTo: "2026-09-16",
		Content: "stale summary PG-RESTR-STALE", ProvenanceJSON: `{"source_versions":{"friction_digest_revision":"1"}}`,
	})
	require.NoError(t, err)

	_, _ = pg.ExecContext(ctx, "DROP OWNED BY "+role)
	_, _ = pg.ExecContext(ctx, "DROP ROLE IF EXISTS "+role)
	_, err = pg.ExecContext(ctx, "CREATE ROLE "+role+" LOGIN PASSWORD '"+pass+"'")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = pg.ExecContext(context.WithoutCancel(ctx), "DROP OWNED BY "+role)
		_, _ = pg.ExecContext(context.WithoutCancel(ctx), "DROP ROLE IF EXISTS "+role)
	})
	_, err = pg.ExecContext(ctx, `
		GRANT USAGE ON SCHEMA `+schema+` TO `+role+`;
		GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA `+schema+` TO `+role+`;
		GRANT USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA `+schema+` TO `+role+`;
		REVOKE DELETE ON `+schema+`.friction_findings, `+schema+`.insights FROM `+role+`;`)
	require.NoError(t, err)

	roleURL, err := url.Parse(pgURL)
	require.NoError(t, err)
	roleURL.User = url.UserPassword(role, pass)
	restrPG, err := Open(ctx, roleURL.String(), schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, restrPG.Close()) })
	restrStore := &Store{pg: restrPG, ownedDB: restrPG}

	// Without DELETE on friction_findings, RestoreSession must fail closed.
	_, err = restrStore.RestoreSession(ctx, "pg-restr-1")
	require.Error(t, err)

	// Grant DELETE on friction_findings but keep insights DELETE revoked:
	// RestoreSession must still fail closed because cached insight exists.
	_, err = pg.ExecContext(ctx, `GRANT DELETE ON `+schema+`.friction_findings TO `+role)
	require.NoError(t, err)
	_, err = restrStore.RestoreSession(ctx, "pg-restr-1")
	require.Error(t, err)

	// With full privileges, RestoreSession succeeds and scrubs all stale data.
	_, err = store.RestoreSession(ctx, "pg-restr-1")
	require.NoError(t, err)
	cleanD, err := store.GetFrictionDigest(ctx, "2026-09-16")
	require.NoError(t, err)
	assert.NotContains(t, string(cleanD.SnapshotJSON), "PG-RESTR-STALE")
	cleanPats, _, err := store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{resFP}})
	require.NoError(t, err)
	assert.Empty(t, cleanPats)
	var remainingFindings, remainingInsights int
	require.NoError(t, pg.QueryRowContext(ctx, `SELECT count(*) FROM friction_findings WHERE session_id = 'pg-restr-1'`).Scan(&remainingFindings))
	require.NoError(t, pg.QueryRowContext(ctx, `SELECT count(*) FROM insights WHERE date_from = '2026-09-16' AND kind = 'friction_review'`).Scan(&remainingInsights))
	assert.Zero(t, remainingFindings)
	assert.Zero(t, remainingInsights)

	// 3. Concurrent ReconcileFriction (with stale unverified findings) and
	// SoftDeleteSessions on the same session must not deadlock (SQLSTATE 40P01).
	dlSig := friction.Signal{
		Kind: friction.KindError, SubjectID: "pg-dl-1", SubjectKind: friction.SubjectSession,
		Detector: "error", ToolName: "Bash", Text: "PG-DL-STALE", Ordinal: new(1),
	}
	_, err = pg.ExecContext(ctx, `
		INSERT INTO sessions (id, project, machine, agent, started_at, ended_at, message_count, friction_count, friction_rules_version, friction_hash)
		VALUES ('pg-dl-1', 'proj', 'm1', 'claude', '2026-09-17T10:00:00Z', '2026-09-17T11:00:00Z', 2, 1, '', 'h')`)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `
		INSERT INTO messages (session_id, ordinal, role, content, timestamp, content_length)
		VALUES ('pg-dl-1', 0, 'user', 'hi', '2026-09-17T10:00:00Z', 2),
		       ('pg-dl-1', 1, 'assistant', 'clean', '2026-09-17T10:00:01Z', 5)`)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `
		INSERT INTO friction_findings (session_id, kind, detector, message_ordinal, tool_name, label, text, evidence, title, fingerprint, occurred_at, seq, rules_version)
		VALUES ('pg-dl-1', 'error', 'error', 1, 'Bash', '', 'PG-DL-STALE', '', $1, $2, '2026-09-17T10:01:00Z', 0, $3)`,
		dlSig.Title(), dlSig.Fingerprint(), friction.RulesVersion)
	require.NoError(t, err)
	dlSnap := friction.StoredSnapshot{
		Date: "2026-09-17", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		SessionsScanned: 1, Signals: []friction.Signal{dlSig},
		Counted: []friction.PatternSubject{{Fingerprint: dlSig.Fingerprint(), SubjectID: "pg-dl-1"}},
	}
	dlJSON, err := friction.EncodeStoredSnapshot(dlSnap)
	require.NoError(t, err)
	require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: "2026-09-17", Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 18, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: dlJSON, SummaryJSON: friction.RenderSummaryJSON(dlSnap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(dlSnap.DigestSnapshot), MarkdownSHA256: "sha-dl1", RunID: "run-dl1",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: "pg-dl-1", Date: "2026-09-17", SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{{
		Fingerprint: dlSig.Fingerprint(), Kind: "error", Title: dlSig.Title(), Date: "2026-09-17",
		SubjectID: "pg-dl-1", Ordinal: dlSig.Ordinal, Occurrences: 1,
	}}))

	start := make(chan struct{})
	errCh := make(chan error, 2)
	go func() {
		<-start
		errCh <- store.ReconcileFriction(ctx)
	}()
	go func() {
		<-start
		_, err := store.SoftDeleteSessions(ctx, []string{"pg-dl-1"})
		errCh <- err
	}()
	close(start)
	require.NoError(t, <-errCh)
	require.NoError(t, <-errCh)
}

func TestPGPushUnbackfilledResyncPreservesHistoricalPatternAndScrubsActualRemoval(t *testing.T) {
	t.Parallel()
	const schema = "agentsview_friction_push_unbackfilled_resync"
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()

	local := dbtest.OpenTestDB(t)
	const sid = "claude:pg-resync-1"
	const date = "2026-09-01"
	const errText = "bash: PG-HIST-KEEP-ERR: command not found"
	t0 := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)

	require.NoError(t, local.UpsertSession(ctx, db.Session{
		ID: sid, Project: "proj", Machine: "machine-a", Agent: "claude",
		FirstMessage: new("run tests"), StartedAt: new(t0.Format(time.RFC3339)),
		EndedAt: new(t0.Add(time.Minute).Format(time.RFC3339)), MessageCount: 3,
		UserMessageCount: 1,
	}))
	origMsgs := []db.Message{
		{SessionID: sid, Ordinal: 0, Role: "user", Content: "run tests", Timestamp: t0.Format(time.RFC3339)},
		{
			SessionID: sid, Ordinal: 1, Role: "assistant", Content: "running",
			Timestamp: t0.Add(time.Second).Format(time.RFC3339),
			ToolCalls: []db.ToolCall{{
				SessionID: sid, ToolUseID: "toolu_1", ToolName: "Bash", Category: "Bash",
				InputJSON: `{"command":"go test ./..."}`, ResultContent: errText,
				ResultContentLength: len(errText),
			}},
		},
		{SessionID: sid, Ordinal: 2, Role: "assistant", Content: "done", Timestamp: t0.Add(2 * time.Second).Format(time.RFC3339)},
	}
	require.NoError(t, local.InsertMessages(ctx, origMsgs))

	sessRow, err := local.GetSession(ctx, sid)
	require.NoError(t, err)
	require.NotNil(t, sessRow)
	storedMsgs, err := local.GetAllMessages(ctx, sid)
	require.NoError(t, err)
	sigs := db.DeriveDigestSignalsFromMessages(*sessRow, storedMsgs, config.ArchiveContentFull, friction.Dims{Agent: "claude", Machine: "machine-a"})
	require.Len(t, sigs, 1)
	sig := sigs[0]
	fp := sig.Fingerprint()
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, local.DB, sid, []db.FrictionFinding{{
		SessionID: sid, Kind: string(sig.Kind), Detector: sig.Detector,
		MessageOrdinal: sig.Ordinal, CallIndex: sig.CallIndex, ToolName: sig.ToolName,
		Label: sig.Label, Text: sig.Text, Evidence: sig.Evidence,
		Title: sig.Title(), Fingerprint: fp, OccurredAt: new(t0.Add(time.Second)),
		Seq: 0, RulesVersion: friction.RulesVersion,
	}}, friction.RulesVersion, "h-v1"))

	syncer, err := New(ctx, pgURL, schema, local, "machine-a", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, syncer.Close()) })
	pushed, err := syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	require.Zero(t, pushed.Errors)

	store := &Store{pg: syncer.pg}
	store.DetectFrictionAvailability(ctx)
	snap := friction.StoredSnapshot{
		Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
		SessionsScanned: 1, Signals: []friction.Signal{sig},
		Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: sid}},
	}
	snapJSON, err := friction.EncodeStoredSnapshot(snap)
	require.NoError(t, err)
	require.NoError(t, store.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(snap.DigestSnapshot), MarkdownSHA256: "sha-r1", RunID: "run-r1",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: sid, Date: date, SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{{
		Fingerprint: fp, Kind: "error", Title: sig.Title(), Date: date,
		SubjectID: sid, Ordinal: sig.Ordinal, Occurrences: 1,
	}}))

	// Simulate full resync on source SQLite before backfill (or source review disabled):
	// friction_findings is empty and friction_rules_version='' while messages
	// still contain the exact same failing Bash call.
	_, err = local.Writer().ExecContext(ctx, `DELETE FROM friction_findings WHERE session_id = ?`, sid)
	require.NoError(t, err)
	_, err = local.Writer().ExecContext(ctx, `
		UPDATE sessions
		SET friction_count = 0, friction_rules_version = '', friction_hash = '',
		    transcript_revision = CAST(transcript_revision AS INTEGER) + 1,
		    local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE id = ?`, sid)
	require.NoError(t, err)

	pushed, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, pushed.Errors)
	pushed, err = syncer.Push(ctx, true, nil)
	require.NoError(t, err)
	require.Zero(t, pushed.Errors)

	d, err := store.GetFrictionDigest(ctx, date)
	require.NoError(t, err)
	assert.Equal(t, 1, d.SessionsScanned)
	assert.Contains(t, string(d.SnapshotJSON), "PG-HIST-KEEP-ERR")

	pats, _, err := store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{fp}})
	require.NoError(t, err)
	require.Len(t, pats, 1)
	assert.Equal(t, 1, pats[0].SessionCount, "unbackfilled resync with unchanged error must keep historical PG pattern")

	// Now actually replace the error with clean OK before backfill and push:
	// PG must immediately scrub the removed error.
	cleanMsgs := []db.Message{
		{SessionID: sid, Ordinal: 0, Role: "user", Content: "run tests", Timestamp: t0.Format(time.RFC3339)},
		{
			SessionID: sid, Ordinal: 1, Role: "assistant", Content: "running",
			Timestamp: t0.Add(time.Second).Format(time.RFC3339),
			ToolCalls: []db.ToolCall{{
				SessionID: sid, ToolUseID: "toolu_1", ToolName: "Bash", Category: "Bash",
				InputJSON: `{"command":"go test ./..."}`, ResultContent: "OK",
				ResultContentLength: 2,
			}},
		},
		{SessionID: sid, Ordinal: 2, Role: "assistant", Content: "done", Timestamp: t0.Add(2 * time.Second).Format(time.RFC3339)},
	}
	require.NoError(t, local.ReplaceSessionMessages(ctx, sid, cleanMsgs))
	pushed, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, pushed.Errors)

	dAfter, err := store.GetFrictionDigest(ctx, date)
	require.NoError(t, err)
	assert.NotContains(t, string(dAfter.SnapshotJSON), "PG-HIST-KEEP-ERR")
	patsAfter, _, err := store.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{fp}})
	require.NoError(t, err)
	assert.Empty(t, patsAfter, "actual pre-backfill replacement must still scrub PG historical pattern")
}

func TestPGWritableHubSanitizesAfterRestrictedPushReplacement(t *testing.T) {
	t.Parallel()
	const schema = "agentsview_pg_restricted_push_hub_test"
	pgURL := testPGSchemaURL(t, schema)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()

	local := dbtest.OpenTestDB(t)
	const sid = "claude:pg-rp-1"
	const date = "2026-09-01"
	const errText = "bash: PG-RESTRICTED-PUSH-ERR: command not found"
	t0 := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)

	require.NoError(t, local.UpsertSession(ctx, db.Session{
		ID: sid, Project: "proj", Machine: "machine-a", Agent: "claude",
		FirstMessage: new("run tests"), StartedAt: new(t0.Format(time.RFC3339)),
		EndedAt: new(t0.Add(time.Minute).Format(time.RFC3339)), MessageCount: 3,
		UserMessageCount: 1,
	}))
	origMsgs := []db.Message{
		{SessionID: sid, Ordinal: 0, Role: "user", Content: "run tests", Timestamp: t0.Format(time.RFC3339)},
		{
			SessionID: sid, Ordinal: 1, Role: "assistant", Content: "running",
			Timestamp: t0.Add(time.Second).Format(time.RFC3339),
			ToolCalls: []db.ToolCall{{
				SessionID: sid, ToolUseID: "toolu_1", ToolName: "Bash", Category: "Bash",
				InputJSON: `{"command":"go test ./..."}`, ResultContent: errText,
				ResultContentLength: len(errText),
			}},
		},
		{SessionID: sid, Ordinal: 2, Role: "assistant", Content: "done", Timestamp: t0.Add(2 * time.Second).Format(time.RFC3339)},
	}
	require.NoError(t, local.InsertMessages(ctx, origMsgs))

	sessRow, err := local.GetSession(ctx, sid)
	require.NoError(t, err)
	require.NotNil(t, sessRow)
	storedMsgs, err := local.GetAllMessages(ctx, sid)
	require.NoError(t, err)
	sigs := db.DeriveDigestSignalsFromMessages(*sessRow, storedMsgs, config.ArchiveContentFull, friction.Dims{Agent: "claude", Machine: "machine-a"})
	require.Len(t, sigs, 1)
	sig := sigs[0]
	fp := sig.Fingerprint()
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, local.DB, sid, []db.FrictionFinding{{
		SessionID: sid, Kind: string(sig.Kind), Detector: sig.Detector,
		MessageOrdinal: sig.Ordinal, CallIndex: sig.CallIndex, ToolName: sig.ToolName,
		Label: sig.Label, Text: sig.Text, Evidence: sig.Evidence,
		Title: sig.Title(), Fingerprint: fp, OccurredAt: new(t0.Add(time.Second)),
		Seq: 0, RulesVersion: friction.RulesVersion,
	}}, friction.RulesVersion, "h-rp-v1"))

	adminSyncer, err := New(ctx, pgURL, schema, local, "machine-a", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, adminSyncer.Close()) })
	pushed, err := adminSyncer.Push(ctx, true, nil)
	require.NoError(t, err)
	require.Zero(t, pushed.Errors)

	// Open a writable hub Store BEFORE the restricted push happens.
	hubStore, err := NewStore(ctx, pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, hubStore.Close()) })
	hubStore.DetectFrictionAvailability(ctx)
	require.True(t, hubStore.FrictionAvailable())

	snap := friction.StoredSnapshot{
		Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
		SessionsScanned: 1, Signals: []friction.Signal{sig},
		Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: sid}},
	}
	snapJSON, err := friction.EncodeStoredSnapshot(snap)
	require.NoError(t, err)
	require.NoError(t, hubStore.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(snap.DigestSnapshot), MarkdownSHA256: "sha-rp-1", RunID: "run-rp-1",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: sid, Date: date, SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{{
		Fingerprint: fp, Kind: "error", Title: sig.Title(), Date: date,
		SubjectID: sid, Ordinal: sig.Ordinal, Occurrences: 1,
	}}))
	var insightID int64
	require.NoError(t, adminSyncer.pg.QueryRowContext(ctx, `
		INSERT INTO insights (type, date_from, date_to, project, agent, model, prompt, content,
			kind, schema_version, template_id, template_version, aggregate_hash, cache_key,
			cache_status, provenance_json, structured_json)
		VALUES ('llm_canned', $1, $1, '', '', 'test', 'p', 'Cached review mentioning PG-RESTRICTED-PUSH-ERR',
			'friction_review', '1', 't', '1', 'h', 'rp-cache-key', 'hit',
			'{"source_versions":{"friction_digest_revision":"1"}}', '{}')
		RETURNING id`, date).Scan(&insightID))

	// Create an ingest-only push role that lacks SELECT/write on friction review tables.
	const (
		roleName = "av_restricted_pusher_5506"
		rolePass = "av-restricted-pusher-5506"
	)
	_, _ = adminSyncer.pg.ExecContext(ctx, "DROP OWNED BY "+roleName)
	_, _ = adminSyncer.pg.ExecContext(ctx, "DROP ROLE IF EXISTS "+roleName)
	_, err = adminSyncer.pg.ExecContext(ctx, "CREATE ROLE "+roleName+" LOGIN PASSWORD '"+rolePass+"'")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = adminSyncer.pg.ExecContext(context.Background(), "DROP OWNED BY "+roleName)
		_, _ = adminSyncer.pg.ExecContext(context.Background(), "DROP ROLE IF EXISTS "+roleName)
	})
	_, err = adminSyncer.pg.ExecContext(ctx, `
		GRANT USAGE ON SCHEMA `+schema+` TO `+roleName+`;
		GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA `+schema+` TO `+roleName+`;
		GRANT USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA `+schema+` TO `+roleName+`;
		REVOKE ALL ON `+schema+`.friction_digests, `+schema+`.friction_digest_sessions,
			`+schema+`.friction_digest_skipped_sessions, `+schema+`.friction_patterns,
			`+schema+`.friction_issue_links, `+schema+`.friction_filing_state,
			`+schema+`.insights FROM `+roleName+`;`)
	require.NoError(t, err)

	roleURL, err := url.Parse(pgURL)
	require.NoError(t, err)
	roleURL.User = url.UserPassword(roleName, rolePass)
	rolePG, err := Open(ctx, roleURL.String(), schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rolePG.Close()) })
	restrictedSyncer := &Sync{pg: rolePG, local: local, machine: "machine-a", schema: schema, schemaDone: true}

	// Transition the session to unbackfilled (empty friction_findings and
	// friction_rules_version = '') with the error still present, matching a
	// pre-backfill resync before the restricted push role replaces it with OK.
	_, err = local.Writer().ExecContext(ctx, `DELETE FROM friction_findings WHERE session_id = ?`, sid)
	require.NoError(t, err)
	_, err = local.Writer().ExecContext(ctx, `
		UPDATE sessions
		SET friction_count = 0, friction_rules_version = '', friction_hash = '',
		    transcript_revision = CAST(transcript_revision AS INTEGER) + 1,
		    local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE id = ?`, sid)
	require.NoError(t, err)
	pushed, err = adminSyncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, pushed.Errors)

	// Replace the failing tool result with OK before backfill and push with the restricted role.
	cleanMsgs := []db.Message{
		{SessionID: sid, Ordinal: 0, Role: "user", Content: "run tests", Timestamp: t0.Format(time.RFC3339)},
		{
			SessionID: sid, Ordinal: 1, Role: "assistant", Content: "running",
			Timestamp: t0.Add(time.Second).Format(time.RFC3339),
			ToolCalls: []db.ToolCall{{
				SessionID: sid, ToolUseID: "toolu_1", ToolName: "Bash", Category: "Bash",
				InputJSON: `{"command":"go test ./..."}`, ResultContent: "OK",
				ResultContentLength: 2,
			}},
		},
		{SessionID: sid, Ordinal: 2, Role: "assistant", Content: "done", Timestamp: t0.Add(2 * time.Second).Format(time.RFC3339)},
	}
	require.NoError(t, local.ReplaceSessionMessages(ctx, sid, cleanMsgs))
	pushed, err = restrictedSyncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, pushed.Errors)
	assert.Equal(t, 1, pushed.SessionsPushed)

	// The already-open writable hub Store must sanitize digests, digest lists,
	// patterns, cached review insights, and Kata filing even without restart.
	gotDigest, err := hubStore.GetFrictionDigest(ctx, date)
	require.NoError(t, err)
	require.NotNil(t, gotDigest)
	assert.Zero(t, gotDigest.SessionsScanned)
	assert.NotContains(t, string(gotDigest.SnapshotJSON), "PG-RESTRICTED-PUSH-ERR")
	assert.NotContains(t, string(gotDigest.Markdown), "PG-RESTRICTED-PUSH-ERR")

	gotDigests, err := hubStore.ListFrictionDigests(ctx, date, date)
	require.NoError(t, err)
	require.Len(t, gotDigests, 1)
	assert.Zero(t, gotDigests[0].SessionsScanned)

	gotPats, _, err := hubStore.ListFrictionPatterns(ctx, frictiondb.FrictionPatternFilter{Fingerprints: []string{fp}})
	require.NoError(t, err)
	assert.Empty(t, gotPats)

	gotIns, err := hubStore.GetInsight(ctx, insightID)
	require.NoError(t, err)
	assert.Nil(t, gotIns, "writable hub must hide stale cached friction_review insight after restricted push")

	ks := katatest.New(t)
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: ks.Endpoint(), Project: katatest.DefaultProjectName})
	filer := &filing.Filer{Kata: conn, Store: hubStore, Now: func() time.Time { return time.Date(2026, 9, 2, 9, 0, 0, 0, time.UTC) }}
	_, err = filer.File(ctx, fp)
	require.ErrorIs(t, err, filing.ErrPatternNotFound)
	assert.Empty(t, ks.RequestsMatching(http.MethodPost, "/issues"))
}

type hookKataClient struct {
	filing.Kata
	onFind func(ctx context.Context) error
}

func (h *hookKataClient) FindByMetadata(ctx context.Context, key, value string) ([]kata.Issue, error) {
	if h.onFind != nil {
		if err := h.onFind(ctx); err != nil {
			return nil, err
		}
	}
	return h.Kata.FindByMetadata(ctx, key, value)
}

func TestPGAutoFileReloadsSanitizedDigestAfterRestrictedPush(t *testing.T) {
	t.Parallel()
	const schema = "agentsview_pg_autofile_restricted_reload"
	pgURL := testPGURL(t)
	cleanNamedPGSchema(t, pgURL, schema)
	ctx := t.Context()

	local := testDB(t)
	const (
		sid          = "s-af-1"
		date         = "2026-09-01"
		sharedPrefix = "bash: shared-prefix-for-autofile-reconcile-cache-invalidation-beyond-title-limit: command not found "
		liveErr      = sharedPrefix + "LIVE"
		obsoleteErr  = sharedPrefix + "OBSOLETE"
	)
	t0 := time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC)
	require.NoError(t, local.UpsertSession(ctx, db.Session{
		ID: sid, Project: "proj", Machine: "machine-a", Agent: "claude",
		FirstMessage: new("run commands"), StartedAt: new(t0.Format(time.RFC3339)),
		EndedAt: new(t0.Add(time.Minute).Format(time.RFC3339)), MessageCount: 3,
		UserMessageCount: 1,
	}))
	origMsgs := []db.Message{
		{SessionID: sid, Ordinal: 0, Role: "user", Content: "run commands", Timestamp: t0.Format(time.RFC3339)},
		{
			SessionID: sid, Ordinal: 1, Role: "assistant", Content: "running", HasToolUse: true,
			Timestamp: t0.Add(time.Second).Format(time.RFC3339),
			ToolCalls: []db.ToolCall{
				{
					SessionID: sid, ToolUseID: "toolu_1", ToolName: "Bash", Category: "Bash",
					InputJSON: `{"command":"foo"}`, ResultContent: liveErr, ResultContentLength: len(liveErr),
				},
				{
					SessionID: sid, ToolUseID: "toolu_2", ToolName: "Bash", Category: "Bash",
					InputJSON: `{"command":"foo"}`, ResultContent: obsoleteErr, ResultContentLength: len(obsoleteErr),
				},
			},
		},
		{SessionID: sid, Ordinal: 2, Role: "assistant", Content: "done", Timestamp: t0.Add(2 * time.Second).Format(time.RFC3339)},
	}
	require.NoError(t, local.InsertMessages(ctx, origMsgs))

	sessRow, err := local.GetSession(ctx, sid)
	require.NoError(t, err)
	storedMsgs, err := local.GetAllMessages(ctx, sid)
	require.NoError(t, err)
	sigs := db.DeriveDigestSignalsFromMessages(*sessRow, storedMsgs, config.ArchiveContentFull, friction.Dims{Agent: "claude", Machine: "machine-a"})
	require.Len(t, sigs, 2)
	fp := sigs[0].Fingerprint()
	require.Equal(t, fp, sigs[1].Fingerprint(), "both errors must share a fingerprint")

	var rows []db.FrictionFinding
	for i, sig := range sigs {
		rows = append(rows, db.FrictionFinding{
			SessionID: sid, Kind: string(sig.Kind), Detector: sig.Detector,
			MessageOrdinal: sig.Ordinal, CallIndex: sig.CallIndex, ToolName: sig.ToolName,
			Label: sig.Label, Text: sig.Text, Evidence: sig.Evidence,
			Title: sig.Title(), Fingerprint: fp, OccurredAt: new(t0.Add(time.Duration(i+1) * time.Second)),
			Seq: i, RulesVersion: friction.RulesVersion,
		})
	}
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, local.DB, sid, rows, friction.RulesVersion, "h-af-v1"))

	adminSyncer, err := New(ctx, pgURL, schema, local, "machine-a", true, storage.PusherOptions{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, adminSyncer.Close()) })
	pushed, err := adminSyncer.Push(ctx, true, nil)
	require.NoError(t, err)
	require.Zero(t, pushed.Errors)

	hubStore, err := NewStore(ctx, pgURL, schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, hubStore.Close()) })
	hubStore.DetectFrictionAvailability(ctx)
	require.True(t, hubStore.FrictionAvailable())

	snap := friction.StoredSnapshot{
		Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
		SessionsScanned: 1, Signals: sigs,
		Counted: []friction.PatternSubject{{Fingerprint: fp, SubjectID: sid}},
	}
	snapJSON, err := friction.EncodeStoredSnapshot(snap)
	require.NoError(t, err)
	require.NoError(t, hubStore.SaveFrictionDigest(ctx, frictiondb.FrictionDigest{
		Date: date, Timezone: "UTC", RulesVersion: friction.RulesVersion,
		BuiltAt: time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC), Revision: 1, SessionsScanned: 1,
		SnapshotJSON: snapJSON, SummaryJSON: friction.RenderSummaryJSON(snap.DigestSnapshot),
		Markdown: friction.RenderMarkdown(snap.DigestSnapshot), MarkdownSHA256: "sha-af-1", RunID: "run-af-1",
	}, []frictiondb.FrictionDigestSubject{
		{SubjectID: sid, Date: date, SubjectKind: friction.SubjectSession},
	}, []frictiondb.FrictionPatternUpdate{{
		Fingerprint: fp, Kind: "error", Title: sigs[1].Title(), Date: date,
		SubjectID: sid, Ordinal: sigs[1].Ordinal, Occurrences: 2,
	}}))

	const (
		roleName = "av_restricted_af_5506"
		rolePass = "av-restricted-af-5506"
	)
	_, _ = adminSyncer.pg.ExecContext(ctx, "DROP OWNED BY "+roleName)
	_, _ = adminSyncer.pg.ExecContext(ctx, "DROP ROLE IF EXISTS "+roleName)
	_, err = adminSyncer.pg.ExecContext(ctx, "CREATE ROLE "+roleName+" LOGIN PASSWORD '"+rolePass+"'")
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = adminSyncer.pg.ExecContext(context.Background(), "DROP OWNED BY "+roleName)
		_, _ = adminSyncer.pg.ExecContext(context.Background(), "DROP ROLE IF EXISTS "+roleName)
	})
	_, err = adminSyncer.pg.ExecContext(ctx, `
		GRANT USAGE ON SCHEMA `+schema+` TO `+roleName+`;
		GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA `+schema+` TO `+roleName+`;
		GRANT USAGE, SELECT, UPDATE ON ALL SEQUENCES IN SCHEMA `+schema+` TO `+roleName+`;
		REVOKE ALL ON `+schema+`.friction_digests, `+schema+`.friction_digest_sessions,
			`+schema+`.friction_digest_skipped_sessions, `+schema+`.friction_patterns,
			`+schema+`.friction_issue_links, `+schema+`.friction_filing_state,
			`+schema+`.insights FROM `+roleName+`;`)
	require.NoError(t, err)

	roleURL, err := url.Parse(pgURL)
	require.NoError(t, err)
	roleURL.User = url.UserPassword(roleName, rolePass)
	rolePG, err := Open(ctx, roleURL.String(), schema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, rolePG.Close()) })
	restrictedSyncer := &Sync{pg: rolePG, local: local, machine: "machine-a", schema: schema, schemaDone: true}

	// Put session into unbackfilled state before Reconcile starts.
	_, err = local.Writer().ExecContext(ctx, `DELETE FROM friction_findings WHERE session_id = ?`, sid)
	require.NoError(t, err)
	_, err = local.Writer().ExecContext(ctx, `
		UPDATE sessions
		SET friction_count = 0, friction_rules_version = '', friction_hash = '',
		    transcript_revision = CAST(transcript_revision AS INTEGER) + 1,
		    local_modified_at = strftime('%Y-%m-%dT%H:%M:%fZ','now')
		WHERE id = ?`, sid)
	require.NoError(t, err)
	pushed, err = adminSyncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, pushed.Errors)

	ks := katatest.New(t)
	conn := kata.NewConn(kata.Config{Enabled: true, Hub: true, Endpoint: ks.Endpoint(), Project: katatest.DefaultProjectName})
	replacedDuringFind := false
	filer := &filing.Filer{
		Kata: &hookKataClient{
			Kata: conn,
			onFind: func(ctx context.Context) error {
				if replacedDuringFind {
					return nil
				}
				replacedDuringFind = true
				updatedMsgs := []db.Message{
					{SessionID: sid, Ordinal: 0, Role: "user", Content: "run commands", Timestamp: t0.Format(time.RFC3339)},
					{
						SessionID: sid, Ordinal: 1, Role: "assistant", Content: "running", HasToolUse: true,
						Timestamp: t0.Add(time.Second).Format(time.RFC3339),
						ToolCalls: []db.ToolCall{
							{
								SessionID: sid, ToolUseID: "toolu_1", ToolName: "Bash", Category: "Bash",
								InputJSON: `{"command":"foo"}`, ResultContent: liveErr, ResultContentLength: len(liveErr),
							},
							{
								SessionID: sid, ToolUseID: "toolu_2", ToolName: "Bash", Category: "Bash",
								InputJSON: `{"command":"foo"}`, ResultContent: "OK", ResultContentLength: 2,
							},
						},
					},
					{SessionID: sid, Ordinal: 2, Role: "assistant", Content: "done", Timestamp: t0.Add(2 * time.Second).Format(time.RFC3339)},
				}
				if err := local.ReplaceSessionMessages(ctx, sid, updatedMsgs); err != nil {
					return err
				}
				res, err := restrictedSyncer.Push(ctx, false, nil)
				if err != nil {
					return err
				}
				if res.Errors != 0 {
					return fmt.Errorf("restricted push had %d errors", res.Errors)
				}
				return nil
			},
		},
		Store:     hubStore,
		PublicURL: "https://av.example.test/base",
		Now:       func() time.Time { return time.Date(2026, 9, 2, 9, 0, 0, 0, time.UTC) },
	}

	rep, err := filer.Reconcile(ctx, filing.Policy{
		Kinds: friction.FileableKinds, Since: date, MinSessions: 1,
	})
	require.NoError(t, err)
	assert.True(t, replacedDuringFind)
	assert.Equal(t, 1, rep.Created)

	reqs := ks.RequestsMatching(http.MethodPost, "/issues")
	require.Len(t, reqs, 1)
	assert.Contains(t, string(reqs[0].Body), "LIVE")
	assert.NotContains(t, string(reqs[0].Body), "OBSOLETE", "Filer.Reconcile must not reuse stale cached digest signals after read-time sanitization")
}
