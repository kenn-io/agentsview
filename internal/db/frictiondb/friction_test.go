package frictiondb

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/db/rebuilddb"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/friction"
)

func TestFrictionSessionColumnsMigrateOnOldArchive(t *testing.T) {
	t.Parallel()
	path := coretest.CreateClosedTestDB(t, coretest.TempDBPath(t, "sessions.db"), nil)
	coretest.ExecRawSQLite(t, path, "DROP INDEX idx_sessions_friction_rules_version")
	for _, c := range []string{
		"friction_count", "friction_rules_version", "friction_hash",
	} {
		coretest.ExecRawSQLite(t, path, "ALTER TABLE sessions DROP COLUMN "+c)
	}
	coretest.ExecRawSQLite(t, path, "DROP TABLE friction_findings")

	d, err := db.Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	coretest.InsertSession(t, d, "s1", "proj")

	s, err := d.GetSessionFull(t.Context(), "s1")
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Zero(t, s.FrictionCount)
	assert.Empty(t, s.FrictionRulesVersion)
	assert.Empty(t, s.FrictionHash)
	plan := strings.Join(coretest.ExplainQueryPlan(t, d, countStaleFrictionSessionsSQL, friction.RulesVersion, friction.SkippedRulesVersion), "\n")
	assert.NotContains(t, plan, "SCAN sessions", "upgraded archives must also seek stale versions")
	assert.Contains(t, plan, "SEARCH sessions")
	for _, table := range []string{"friction_findings"} {
		var present bool
		require.NoError(t, d.Reader().QueryRow(t.Context(),
			`SELECT EXISTS(SELECT 1 FROM sqlite_master
			 WHERE type = 'table' AND name = ?)`, table,
		).Scan(&present))
		assert.True(t, present, "%s table missing after writable open", table)
	}
}

func TestReplaceSessionFrictionRoundTrip(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s1", "proj")
	findings := coretest.FrictionFixture("s1")
	hash := db.FrictionHash(findings, friction.RulesVersion)

	require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, "s1", findings,
		friction.RulesVersion, hash))

	got, err := d.SessionFrictionFindings(ctx, "s1")
	require.NoError(t, err)
	for i := range findings {
		findings[i].RulesVersion = friction.RulesVersion
	}
	assert.Equal(t, findings, got)

	s, err := d.GetSessionFull(ctx, "s1")
	require.NoError(t, err)
	assert.Equal(t, 3, s.FrictionCount)
	assert.Equal(t, friction.RulesVersion, s.FrictionRulesVersion)
	assert.Equal(t, hash, s.FrictionHash)

	// Replace with nothing: rows go away, version stays current.
	emptyHash := db.FrictionHash(nil, friction.RulesVersion)
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, "s1", nil,
		friction.RulesVersion, emptyHash))
	got, err = d.SessionFrictionFindings(ctx, "s1")
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestReplaceSessionFrictionAtRevisionUnchangedPreservesModification(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s1", "proj")
	findings := coretest.FrictionFixture("s1")
	u := db.SessionFrictionUpdate{
		Findings: findings, RulesVersion: friction.RulesVersion,
		Hash: db.FrictionHash(findings, friction.RulesVersion),
	}
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, "s1", findings,
		u.RulesVersion, u.Hash))
	expected, err := d.GetSessionFull(ctx, "s1")
	require.NoError(t, err)
	require.NotNil(t, expected)
	const before = "2020-01-01T00:00:00.000Z"
	_, err = d.Writer().Exec(ctx,
		`UPDATE sessions SET local_modified_at = ? WHERE id = 's1'`, before)
	require.NoError(t, err)
	_, err = d.Writer().Exec(ctx,
		`UPDATE friction_findings SET created_at = ? WHERE session_id = 's1'`, before)
	require.NoError(t, err)

	applied, err := d.ReplaceSessionFrictionAtRevision(ctx, *expected, u)
	require.NoError(t, err)
	require.True(t, applied)
	var modifiedAt, createdAt string
	require.NoError(t, d.Reader().QueryRow(ctx,
		`SELECT local_modified_at FROM sessions WHERE id = 's1'`).Scan(&modifiedAt))
	assert.Equal(t, before, modifiedAt, "unchanged friction must not queue another mirror push")
	require.NoError(t, d.Reader().QueryRow(ctx,
		`SELECT created_at FROM friction_findings WHERE session_id = 's1' AND seq = 0`).Scan(&createdAt))
	assert.Equal(t, before, createdAt, "unchanged findings must keep their stored rows")

	u.Findings[0].Text = "use the second config file"
	u.Hash = db.FrictionHash(u.Findings, u.RulesVersion)
	applied, err = d.ReplaceSessionFrictionAtRevision(ctx, *expected, u)
	require.NoError(t, err)
	require.True(t, applied)
	require.NoError(t, d.Reader().QueryRow(ctx,
		`SELECT local_modified_at FROM sessions WHERE id = 's1'`).Scan(&modifiedAt))
	assert.Greater(t, modifiedAt, before, "changed friction must be selected for a mirror push")
	stored, err := d.SessionFrictionFindings(ctx, "s1")
	require.NoError(t, err)
	require.Len(t, stored, 3)
	assert.Equal(t, "use the second config file", stored[0].Text)
}

func TestReplaceSessionFrictionLargeSet(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s1", "proj")
	seed := coretest.FrictionFixture("s1")
	findings := make([]db.FrictionFinding, 151)
	for i := range findings {
		findings[i] = seed[i%len(seed)]
		findings[i].Seq = i
		findings[i].RulesVersion = "rules-a"
	}
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, "s1", findings,
		"rules-a", db.FrictionHash(findings, "rules-a")))
	got, err := d.SessionFrictionFindings(ctx, "s1")
	require.NoError(t, err)
	assert.Equal(t, findings, got)
}

func TestUpdateSessionSignalsPersistsFriction(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s1", "proj")
	findings := coretest.FrictionFixture("s1")
	hash := db.FrictionHash(findings, friction.RulesVersion)

	// Friction nil leaves stored friction alone.
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, "s1", findings,
		friction.RulesVersion, hash))
	require.NoError(t, d.UpdateSessionSignals(ctx, "s1", db.SessionSignalUpdate{}))
	got, err := d.SessionFrictionFindings(ctx, "s1")
	require.NoError(t, err)
	assert.Len(t, got, 3)

	// Friction set replaces it in the signal transaction.
	require.NoError(t, d.UpdateSessionSignals(ctx, "s1", db.SessionSignalUpdate{
		Friction: &db.SessionFrictionUpdate{
			Findings: findings[:1], RulesVersion: friction.RulesVersion,
			Hash: db.FrictionHash(findings[:1], friction.RulesVersion),
		},
	}))
	got, err = d.SessionFrictionFindings(ctx, "s1")
	require.NoError(t, err)
	assert.Len(t, got, 1)
}

func TestReplaceSessionFrictionUsageOnlySettlesEmpty(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s1", "proj")
	d.SetArchiveContent(config.ArchiveContentUsage)
	findings := coretest.FrictionFixture("s1")

	require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, "s1", findings,
		friction.RulesVersion, "ignored"))

	got, err := d.SessionFrictionFindings(ctx, "s1")
	require.NoError(t, err)
	assert.Empty(t, got, "usage-only archives store no transcript-derived text")
	s, err := d.GetSessionFull(ctx, "s1")
	require.NoError(t, err)
	assert.Zero(t, s.FrictionCount)
	assert.Equal(t, friction.RulesVersion, s.FrictionRulesVersion)
	assert.Equal(t, db.FrictionHash(nil, friction.RulesVersion), s.FrictionHash)
}

func TestReplaceSessionFrictionAtRevision(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "s1", "proj")
	require.NoError(t, d.ReplaceSessionMessages(ctx, "s1", []db.Message{
		{SessionID: "s1", Ordinal: 0, Role: "user", Content: "hello"},
	}))
	s, err := d.GetSessionFull(ctx, "s1")
	require.NoError(t, err)
	require.NotNil(t, s.TranscriptRevision)
	findings := coretest.FrictionFixture("s1")
	u := db.SessionFrictionUpdate{
		Findings: findings, RulesVersion: friction.RulesVersion,
		Hash: db.FrictionHash(findings, friction.RulesVersion),
	}

	stale := *s
	stale.TranscriptRevision = new("stale-rev")
	applied, err := d.ReplaceSessionFrictionAtRevision(ctx, stale, u)
	require.NoError(t, err)
	assert.False(t, applied, "a changed transcript must reject the snapshot")
	got, err := d.SessionFrictionFindings(ctx, "s1")
	require.NoError(t, err)
	assert.Empty(t, got)

	_, err = d.Writer().ExecContext(ctx, `
		UPDATE sessions
		SET parent_session_id = 'parent', relationship_type = 'subagent'
		WHERE id = 's1'`)
	require.NoError(t, err)
	applied, err = d.ReplaceSessionFrictionAtRevision(ctx, *s, u)
	require.NoError(t, err)
	assert.False(t, applied, "a hierarchy change must reject a snapshot computed before relinking")
	got, err = d.SessionFrictionFindings(ctx, "s1")
	require.NoError(t, err)
	assert.Empty(t, got)

	s, err = d.GetSessionFull(ctx, "s1")
	require.NoError(t, err)
	applied, err = d.ReplaceSessionFrictionAtRevision(ctx, *s, u)
	require.NoError(t, err)
	assert.True(t, applied)
	got, err = d.SessionFrictionFindings(ctx, "s1")
	require.NoError(t, err)
	assert.Len(t, got, 3)
}

func TestReplaceSessionFrictionAtRevisionRejectsDerivedInputChanges(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
	}{
		{
			name:  "agent",
			query: `UPDATE sessions SET agent = 'codex' WHERE id = ?`,
		},
		{
			name:  "context pressure",
			query: `UPDATE sessions SET context_pressure_max = 0.75 WHERE id = ?`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			id := "friction-input-race"
			coretest.InsertSession(t, d.DB, id, "proj")
			require.NoError(t, d.ReplaceSessionMessages(ctx, id, []db.Message{
				{SessionID: id, Ordinal: 0, Role: "user", Content: "hello"},
			}))
			expected, err := d.GetSessionFull(ctx, id)
			require.NoError(t, err)
			require.NotNil(t, expected)

			baseline := coretest.FrictionFixture(id)
			require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, id, baseline,
				"friction-v1", db.FrictionHash(baseline, "friction-v1"),
			))
			_, err = d.Writer().ExecContext(ctx, tc.query, id)
			require.NoError(t, err)

			stale := []db.FrictionFinding{{
				SessionID: id, Kind: "correction", Detector: "correction.coding",
				Text: "stale finding", Title: "stale finding",
				Fingerprint: "stale-finding",
			}}
			update := db.SessionFrictionUpdate{
				Findings: stale, RulesVersion: "friction-v1",
				Hash: db.FrictionHash(stale, "friction-v1"),
			}
			applied, err := d.ReplaceSessionFrictionAtRevision(ctx, *expected, update)
			require.NoError(t, err)
			require.False(t, applied,
				"changes to friction inputs must reject the old findings snapshot")

			got, err := d.SessionFrictionFindings(ctx, id)
			require.NoError(t, err)
			require.Len(t, got, len(baseline))
			require.Equal(t, baseline[0].Fingerprint, got[0].Fingerprint)
			current, err := d.GetSessionFull(ctx, id)
			require.NoError(t, err)
			require.Empty(t, current.FrictionRulesVersion,
				"a rejected snapshot must remain eligible for a later backfill")
		})
	}
}

func TestUpsertSessionFrictionFreshness(t *testing.T) {
	tests := []struct {
		name      string
		update    func(*db.Session)
		wantStale bool
	}{
		{name: "agent", update: func(s *db.Session) { s.Agent = "codex" }, wantStale: true},
		{name: "machine", update: func(s *db.Session) { s.Machine = "remote" }},
		{name: "project", update: func(s *db.Session) { s.Project = "other-project" }},
		{name: "cwd", update: func(s *db.Session) { s.Cwd = "/other/workspace" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			session := db.Session{
				ID: "session", Project: "project", Machine: "local",
				Agent: "claude", Cwd: "/workspace",
			}
			require.NoError(t, d.UpsertSession(ctx, session))
			require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, session.ID,
				nil, friction.RulesVersion,
				db.FrictionHash(nil, friction.RulesVersion)))
			stored, err := d.GetSessionFull(ctx, session.ID)
			require.NoError(t, err)
			require.Equal(t, friction.RulesVersion, stored.FrictionRulesVersion,
				"setup must represent current findings")

			tt.update(&session)
			require.NoError(t, d.UpsertSession(ctx, session))

			stale, err := d.StaleFrictionSessions(ctx, 10)
			require.NoError(t, err)
			if tt.wantStale {
				assert.Equal(t, []string{"session"}, stale,
					"changing the detector must queue recomputation")
			} else {
				assert.Empty(t, stale, "display metadata does not affect friction findings")
				coretest.AssertFrictionRulesVersion(t, d.DB, session.ID, friction.RulesVersion)
			}
			applied, err := d.ReplaceSessionFrictionAtRevision(ctx, *stored, db.SessionFrictionUpdate{
				RulesVersion: friction.RulesVersion,
				Hash:         db.FrictionHash(nil, friction.RulesVersion),
			})
			require.NoError(t, err)
			assert.Equal(t, !tt.wantStale, applied,
				"snapshot publication must guard the inputs used by friction detectors")
		})
	}
}

func TestStaleFrictionSessions(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"a", "b", "c", "c-skipped", "empty"} {
		coretest.InsertSession(t, d.DB, id, "proj")
	}
	_, err := d.Writer().Exec(ctx, `UPDATE sessions SET message_count = 0 WHERE id = 'empty'`)
	require.NoError(t, err)
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, "b", nil,
		friction.RulesVersion, db.FrictionHash(nil, friction.RulesVersion)))
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, "c", nil,
		"friction-v1", db.FrictionHash(nil, "friction-v1")))
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, "c-skipped", nil,
		"friction-v1:skipped", db.FrictionHash(nil, "friction-v1:skipped")))
	// Text order puts friction-v9 above friction-v10; older rules are still stale.
	for _, older := range []string{"friction-v9", "friction-v9:skipped"} {
		coretest.InsertSession(t, d.DB, older, "proj")
		require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, older, nil,
			older, db.FrictionHash(nil, older)))
	}
	coretest.InsertSession(t, d.DB, "skipped", "proj")
	skipped := SkippedFriction()
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, "skipped", nil,
		skipped.RulesVersion, skipped.Hash))

	current, err := strconv.Atoi(strings.TrimPrefix(friction.RulesVersion, "friction-v"))
	require.NoError(t, err)
	next := "friction-v" + strconv.Itoa(current+1)
	for _, newer := range []string{next, next + ":skipped"} {
		coretest.InsertSession(t, d.DB, newer, "proj")
		require.NoError(t, coretest.ReplaceSessionFriction(ctx, d.DB, newer, nil,
			newer, db.FrictionHash(nil, newer)))
	}

	ids, err := d.StaleFrictionSessions(ctx, 10)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"a", "c", "c-skipped", "empty", "friction-v9", "friction-v9:skipped"}, ids,
		"stale means older rules; skipped and newer are current; empty sessions still settle once")
	count, err := d.CountStaleFrictionSessions(ctx)
	require.NoError(t, err)
	assert.Equal(t, 6, count, "progress includes every stale session across all pages")

	ids, err = d.StaleFrictionSessions(ctx, 1)
	require.NoError(t, err)
	assert.Len(t, ids, 1)
}

func TestFrictionBackfillStateRoundTrip(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	state, err := d.FrictionBackfillState(ctx)
	require.NoError(t, err)
	assert.Empty(t, state)
	require.NoError(t, d.MarkFrictionBackfill(ctx, "running", 10, 4, ""))
	require.NoError(t, d.MarkFrictionBackfill(ctx, "completed", 10, 10, ""))
	state, err = d.FrictionBackfillState(ctx)
	require.NoError(t, err)
	assert.Equal(t, "completed", state)
	var total, done int
	require.NoError(t, d.Reader().QueryRow(ctx,
		`SELECT total_items, completed_items FROM background_migrations WHERE name = ?`,
		FrictionBackfillName).Scan(&total, &done))
	assert.Equal(t, 10, total)
	assert.Equal(t, 10, done)
}

func TestCountStaleFrictionSessionsSeeksPastCurrentArchive(t *testing.T) {
	for _, size := range []int{1, 200} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			_, err := d.Writer().Exec(ctx, `
				WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < ?)
				INSERT INTO sessions(id, project, friction_rules_version)
				SELECT printf('session-%06d', x), 'project-a', ? FROM n`, size, friction.RulesVersion)
			require.NoError(t, err)
			if size > 1 {
				_, err = d.Writer().Exec(ctx, "ANALYZE")
				require.NoError(t, err)
			}
			count, err := d.CountStaleFrictionSessions(ctx)
			require.NoError(t, err)
			assert.Zero(t, count)
			plan := strings.Join(coretest.ExplainQueryPlan(t, d.DB, countStaleFrictionSessionsSQL, friction.RulesVersion, friction.SkippedRulesVersion), "\n")
			assert.NotContains(t, plan, "SCAN sessions", "completed archives must not scan current sessions")
			assert.Contains(t, plan, "SEARCH sessions")
			plan = strings.Join(coretest.ExplainQueryPlan(t, d.DB, staleFrictionSessionsSQL, friction.RulesVersion, friction.SkippedRulesVersion, 20), "\n")
			assert.NotContains(t, plan, "SCAN sessions", "backfill pages must not walk current sessions")
			assert.Contains(t, plan, "idx_sessions_friction_rules_version",
				"backfill pages seek the version index rather than walking ids")

			_, err = d.Writer().Exec(ctx, `INSERT INTO sessions(id, project, friction_rules_version)
				VALUES ('empty-version', 'project-a', ''), ('old-version', 'project-a', 'friction-v0')`)
			require.NoError(t, err)
			count, err = d.CountStaleFrictionSessions(ctx)
			require.NoError(t, err)
			assert.Equal(t, 2, count, "empty and older versions need recomputation")
		})
	}
}

func TestOrphanCopyPreservesFriction(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ctx := t.Context()
	srcPath := filepath.Join(dir, "old.db")
	src, err := db.Open(ctx, srcPath)
	require.NoError(t, err)
	coretest.InsertSession(t, src, "s1", "proj")
	coretest.InsertMessages(t, src, coretest.UserMsg("s1", 0, "hello"), coretest.AsstMsg("s1", 1, "reply"))
	findings := coretest.FrictionFixture("s1")
	hash := db.FrictionHash(findings, friction.RulesVersion)
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, src, "s1", findings,
		friction.RulesVersion, hash))
	_, err = src.Writer().Exec(ctx,
		"UPDATE friction_findings SET created_at = '2020-01-01T00:00:00.000Z'")
	require.NoError(t, err)
	require.NoError(t, src.Close())

	dstCore, err := db.Open(ctx, filepath.Join(dir, "new.db"))
	dst := New(dstCore)
	require.NoError(t, err)
	defer dst.Close()
	count, err := rebuilddb.New(dst.DB).CopyOrphanedDataFrom(t.Context(), srcPath)
	require.NoError(t, err)
	require.Equal(t, 1, count)

	got, err := dst.SessionFrictionFindings(ctx, "s1")
	require.NoError(t, err)
	require.Len(t, got, 3)
	s, err := dst.GetSessionFull(ctx, "s1")
	require.NoError(t, err)
	assert.Equal(t, 3, s.FrictionCount)
	assert.Equal(t, friction.RulesVersion, s.FrictionRulesVersion)
	assert.Equal(t, hash, s.FrictionHash)
	var createdAt string
	require.NoError(t, dst.Reader().QueryRow(ctx,
		"SELECT created_at FROM friction_findings LIMIT 1").Scan(&createdAt))
	assert.Equal(t, "2020-01-01T00:00:00.000Z", createdAt)
}

// A Codex page restored under a new ID must not keep findings whose titles
// name the old ID, nor a current marker that would hide it from backfill.
func TestOrphanCopyOfRemappedCodexPageLeavesFrictionStale(t *testing.T) {
	t.Parallel()
	const thread = "codex:11111111-1111-4111-8111-111111111111"
	const page = thread + "_22222222-2222-4222-8222-222222222222"
	ctx := t.Context()
	src := testDB(t)
	coretest.InsertSession(t, src.DB, thread, "project", func(s *db.Session) {
		s.Agent = "codex"
		s.FilePath = new(filepath.Join(t.TempDir(), "rollout-2026-09-01T10-00-00-"+page[len("codex:"):]+".jsonl"))
	})
	coretest.InsertMessages(t, src.DB, coretest.UserMsg(thread, 0, "hello"), coretest.AsstMsg(thread, 1, "reply"))
	findings := coretest.FrictionFixture(thread)
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, src.DB, thread, findings,
		friction.RulesVersion, db.FrictionHash(findings, friction.RulesVersion)))
	_, err := src.Writer().Exec(ctx, "PRAGMA user_version=130")
	require.NoError(t, err)

	dst := testDB(t)
	ids, err := rebuilddb.New(dst.DB).CopyOrphanedDataFromExcluding(t.Context(), src.Path(), nil)
	require.NoError(t, err)
	require.Equal(t, []string{page}, ids)

	got, err := dst.SessionFrictionFindings(ctx, page)
	require.NoError(t, err)
	assert.Empty(t, got)
	s, err := dst.GetSessionFull(ctx, page)
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Zero(t, s.FrictionCount)
	assert.Empty(t, s.FrictionHash)
	stale, err := dst.StaleFrictionSessions(ctx, 10)
	require.NoError(t, err)
	assert.Equal(t, []string{page}, stale)
}

func TestTrashedCopyPreservesFriction(t *testing.T) {
	t.Parallel()
	src := testDB(t)
	coretest.InsertSession(t, src.DB, "s1", "proj")
	findings := coretest.FrictionFixture("s1")
	hash := db.FrictionHash(findings, friction.RulesVersion)
	require.NoError(t, coretest.ReplaceSessionFriction(t.Context(), src.DB, "s1", findings,
		friction.RulesVersion, hash))
	require.NoError(t, src.SoftDeleteSession(t.Context(), "s1"))

	dst := testDB(t)
	ids, err := rebuilddb.New(dst.DB).CopyTrashedDataFrom(t.Context(), src.Path())
	require.NoError(t, err)
	assert.Equal(t, []string{"s1"}, ids)
	got, err := dst.SessionFrictionFindings(t.Context(), "s1")
	require.NoError(t, err)
	require.Len(t, got, len(findings))
	s, err := dst.GetSessionFull(t.Context(), "s1")
	require.NoError(t, err)
	assert.Equal(t, len(findings), s.FrictionCount)
	assert.Equal(t, hash, s.FrictionHash)
}

// A legacy revert page whose source ID was retired moves to its canonical page
// ID through a separate link step. It must start stale like any other session
// restored under a new ID.
func TestOrphanCopyOfRetiredCodexSourceLeavesFrictionStale(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "old.db")
	src := coretest.OpenUnmanaged(t, srcPath, "src")
	sourceID := "codex:" + coretest.LegacyRoll1
	coretest.InsertSession(t, src, sourceID, "project", func(s *db.Session) {
		s.Agent = "codex"
		s.FilePath = coretest.LegacyPageFile(coretest.LegacyRoll1)
	})
	findings := coretest.FrictionFixture(sourceID)
	require.NoError(t, coretest.ReplaceSessionFriction(ctx, src, sourceID, findings,
		friction.RulesVersion, db.FrictionHash(findings, friction.RulesVersion)))
	_, err := src.Writer().Exec(ctx, `PRAGMA user_version = 133`)
	require.NoError(t, err)
	require.NoError(t, src.Close())

	dst := New(coretest.OpenUnmanaged(t, filepath.Join(dir, "new.db"), "dst"))
	t.Cleanup(func() { dst.Close() })
	coretest.InsertSession(t, dst.DB, "codex:"+coretest.LegacyThread, "project", func(s *db.Session) { s.Agent = "codex" })
	_, err = rebuilddb.New(dst.DB).CopyOrphanedDataFromExcluding(t.Context(), srcPath, nil)
	require.NoError(t, err)

	page := "codex:" + coretest.LegacyThread + "_" + coretest.LegacyRoll1
	s, err := dst.GetSessionFull(ctx, page)
	require.NoError(t, err)
	require.NotNil(t, s)
	assert.Zero(t, s.FrictionCount)
	assert.Empty(t, s.FrictionHash)
	assert.Empty(t, s.FrictionRulesVersion)
	got, err := dst.SessionFrictionFindings(ctx, page)
	require.NoError(t, err)
	assert.Empty(t, got)
}
