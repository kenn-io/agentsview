package listingdb

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSessionPRLinksRoundTripAndFilter(t *testing.T) {
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "with-prs", "proj", func(s *db.Session) {
		s.PRLinks = []db.PRLink{
			{
				URL: "https://github.com/Owner/Repo/pull/12", Host: "github.com",
				Repository: "Owner/Repo", Number: 12,
			},
			{
				URL: "https://github.com/owner/other/pull/3", Host: "github.com",
				Repository: "owner/other", Number: 3,
			},
		}
	})
	coretest.InsertSession(t, d.DB, "without-prs", "proj")
	coretest.InsertSession(t, d.DB, "other-host", "proj", func(s *db.Session) {
		s.PRLinks = []db.PRLink{{URL: "https://gitlab.com/owner/repo/-/merge_requests/12", Host: "gitlab.com", Repository: "owner/repo", Number: 12}}
	})
	coretest.InsertSession(t, d.DB, "special", "proj", func(s *db.Session) {
		s.PRLinks = []db.PRLink{{Host: "github.com", Repository: `owner/a%_\b`, Number: 120}}
	})
	coretest.InsertSession(t, d.DB, "wildcards", "proj", func(s *db.Session) {
		s.PRLinks = []db.PRLink{{Host: "github.com", Repository: "owner/a%_b", Number: 120}}
	})

	got, err := d.GetSession(t.Context(), "with-prs")
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Len(t, got.PRLinks, 2)
	assert.Equal(t, "Owner/Repo", got.PRLinks[0].Repository)

	full, err := d.GetSessionFull(t.Context(), "with-prs")
	require.NoError(t, err)
	require.NotNil(t, full)
	assert.Equal(t, got.PRLinks, full.PRLinks)

	tests := []struct {
		filter string
		want   []string
	}{
		{filter: "owner/repo", want: []string{"other-host", "with-prs"}},
		{filter: "owner/repo#12", want: []string{"other-host", "with-prs"}},
		{filter: "#12", want: []string{"other-host", "with-prs"}},
		{filter: "#3", want: []string{"with-prs"}},
		{filter: "GITHUB.COM::OWNER/REPO#12", want: []string{"with-prs"}},
		{filter: "github.com::owner/repo", want: []string{"with-prs"}},
		{filter: "gitlab.com::owner/repo#12", want: []string{"other-host"}},
		{filter: "forge.example::owner/repo#12", want: []string{}},
		{filter: "github.com::owner/repo#3", want: []string{}},
		{filter: "owner/repo#13", want: []string{}},
		{filter: "owner/repo#120", want: []string{}},
		{filter: `owner/a%_\b#120`, want: []string{"special"}},
		{filter: "owner/a%_b#120", want: []string{"wildcards"}},
		{filter: "owner/axxqb#120", want: []string{}},

		{filter: "owner/missing", want: []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.filter, func(t *testing.T) {
			pr, err := db.ParsePRFilter(tt.filter)
			require.NoError(t, err)
			assert.ElementsMatch(t, tt.want, listSortedIDs(t, d, db.SessionFilter{PR: pr}))
		})
	}

	// A later parse without links clears them: the column is parser-owned.
	coretest.InsertSession(t, d.DB, "with-prs", "proj")
	got, err = d.GetSession(t.Context(), "with-prs")
	require.NoError(t, err)
	assert.Empty(t, got.PRLinks)
	pr, err := db.ParsePRFilter("owner/repo#12")
	require.NoError(t, err)
	assert.Equal(t, []string{"other-host"}, listSortedIDs(t, d, db.SessionFilter{PR: pr}))
}

func TestSessionPRLinksFilterPreservesNumberTypes(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "text-number", "proj")
	coretest.InsertSession(t, d.DB, "real-number", "proj")
	_, err := d.Writer().ExecContext(t.Context(), `UPDATE sessions SET pr_links = '[{"repository":"owner/repo","number":"12"}]' WHERE id = 'text-number'`)
	require.NoError(t, err)
	_, err = d.Writer().ExecContext(t.Context(), `UPDATE sessions SET pr_links = '[{"repository":"owner/repo","number":12.0}]' WHERE id = 'real-number'`)
	require.NoError(t, err)
	pr, err := db.ParsePRFilter("owner/repo#12")
	require.NoError(t, err)
	assert.Equal(t, []string{"real-number"}, listSortedIDs(t, d, db.SessionFilter{PR: pr}))
}

func TestSessionLabelsLifecycle(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	// Labels may be recorded before sync imports the session.
	pending, err := d.SetSessionLabels(ctx, "worker", []string{
		" role=reviewer ", "ticket=example", "role=reviewer",
	})
	require.NoError(t, err)
	assert.False(t, pending.SessionFound)
	assert.Equal(t, []string{"role=reviewer", "ticket=example"}, pending.Labels)

	coretest.InsertSession(t, d.DB, "worker", "proj")
	coretest.InsertSession(t, d.DB, "other", "proj")
	got, err := d.GetSession(ctx, "worker")
	require.NoError(t, err)
	assert.Equal(t, []string{"role=reviewer", "ticket=example"}, got.Labels)

	updated, err := d.UpdateSessionLabels(ctx, "worker",
		[]string{"nightly"}, []string{"role=reviewer", "absent"})
	require.NoError(t, err)
	assert.True(t, updated.SessionFound)
	assert.Equal(t, []string{"nightly", "ticket=example"}, updated.Labels)

	// Parser writes never touch labels.
	coretest.InsertSession(t, d.DB, "worker", "proj")
	stored, err := db.QuerySessionLabels(ctx, d.Reader(), "worker")
	require.NoError(t, err)
	assert.Equal(t, []string{"nightly", "ticket=example"}, stored)

	assert.Equal(t, []string{"worker"},
		listSortedIDs(t, d, db.SessionFilter{Labels: []string{"nightly", "ticket=example"}}))
	assert.Equal(t, []string{},
		listSortedIDs(t, d, db.SessionFilter{Labels: []string{"nightly", "role=reviewer"}}))

	cleared, err := d.SetSessionLabels(ctx, "worker", nil)
	require.NoError(t, err)
	assert.Equal(t, []string{}, cleared.Labels)
	got, err = d.GetSession(ctx, "worker")
	require.NoError(t, err)
	assert.Empty(t, got.Labels)
}

func TestScopedSpawnLinkRecomputesMovedChildLauncherCycle(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"q", "p", "b", "a"} {
		coretest.InsertSession(t, d.DB, id, "proj")
	}
	spawn := func(id string) {
		t.Helper()
		require.NoError(t, d.InsertMessages(ctx, []db.Message{{
			SessionID: id, Ordinal: 0, Role: "assistant", Content: "spawn", HasToolUse: true,
			ToolCalls: []db.ToolCall{{ToolName: "Agent", Category: "Task", SubagentSessionID: "p"}},
		}}))
	}
	spawn("q")
	_, err := d.LinkSubagentSessionsForSessions(ctx, []string{"q"})
	require.NoError(t, err)
	_, err = d.SetSessionExternalParent(ctx, "b", "p")
	require.NoError(t, err)
	_, err = d.SetSessionExternalParent(ctx, "a", "b")
	require.NoError(t, err)
	spawn("a")
	_, err = d.LinkSubagentSessionsForSessions(ctx, []string{"q"})
	require.NoError(t, err)
	for _, id := range []string{"a", "b"} {
		s, err := d.GetSession(ctx, id)
		require.NoError(t, err)
		assert.Nil(t, s.ParentSessionID, id)
	}
	assert.ElementsMatch(t, []string{"q", "a", "b"}, listSortedIDs(t, d, db.SessionFilter{}))
}

func TestMalformedStoredPRLinksPreserveSessionReads(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "worker", "proj")
	_, err := d.Writer().ExecContext(t.Context(), "UPDATE sessions SET pr_links = '{' WHERE id = 'worker'")
	require.NoError(t, err)
	assert.Equal(t, []string{"worker"}, listSortedIDs(t, d, db.SessionFilter{}))
	worker, err := d.GetSession(t.Context(), "worker")
	require.NoError(t, err)
	require.NotNil(t, worker)
	assert.Empty(t, worker.PRLinks)
	links, err := d.GetSessionPRLinkURLs(t.Context(), "worker")
	require.NoError(t, err)
	assert.Empty(t, links)
	pr, err := db.ParsePRFilter("owner/repo#12")
	require.NoError(t, err)
	assert.Empty(t, listSortedIDs(t, d, db.SessionFilter{PR: pr}))
	for _, raw := range []string{`{"repository":"owner/repo","number":12}`, `["plain text"]`, `null`} {
		_, err := d.Writer().ExecContext(t.Context(), "UPDATE sessions SET pr_links = ? WHERE id = 'worker'", raw)
		require.NoError(t, err)
		assert.Empty(t, listSortedIDs(t, d, db.SessionFilter{PR: pr}))
	}
}

func TestSessionPRLinksUpgrade(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := coretest.OpenUnmanaged(t, path, "pr-links-upgrade")
	coretest.InsertSession(t, d, "worker", "proj", func(s *db.Session) {
		s.PRLinks = []db.PRLink{{Host: "github.com", Repository: "owner/repo", Number: 12}}
	})
	coretest.InsertSession(t, d, "malformed", "proj")
	_, err := d.Writer().ExecContext(t.Context(), `UPDATE sessions SET pr_links = '["plain text"]' WHERE id = 'malformed'`)
	require.NoError(t, err)
	require.NoError(t, d.Close())
	coretest.ExecRawSQLite(t, path, `DROP TRIGGER session_pr_links_insert; DROP TRIGGER session_pr_links_update; DROP TRIGGER session_pr_links_delete; DROP TABLE session_pr_links; DELETE FROM stats WHERE key = 'session_pr_links_index_ready'; PRAGMA user_version = 210`)
	_, err = db.OpenReadOnly(t.Context(), path)
	require.Error(t, err)
	assert.True(t, db.IsSchemaUpgradeRequired(err))
	// A failed writable open may have created the table before backfilling it.
	coretest.ExecRawSQLite(t, path, `CREATE TABLE session_pr_links(session_id TEXT NOT NULL, host, repository, number)`)
	_, err = db.OpenReadOnly(t.Context(), path)
	require.Error(t, err)
	assert.True(t, db.IsSchemaUpgradeRequired(err))
	// Trigger installation and backfill use separate transactions.
	coretest.ExecRawSQLite(t, path, db.SessionPRLinksTriggersSQL)
	_, err = db.OpenReadOnly(t.Context(), path)
	require.Error(t, err)
	assert.True(t, db.IsSchemaUpgradeRequired(err))
	migrated, err := db.Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, migrated.Close()) })
	pr, err := db.ParsePRFilter("owner/repo#12")
	require.NoError(t, err)
	assert.Equal(t, []string{"worker"}, listSortedIDs(t, New(migrated), db.SessionFilter{PR: pr}))
}

func TestSessionPRLinksDuringFullRebuild(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := coretest.OpenUnmanaged(t, path, "pr-links-rebuild")
	coretest.InsertSession(t, d, "worker", "proj", func(s *db.Session) {
		s.PRLinks = []db.PRLink{{Host: "github.com", Repository: "owner/repo", Number: 12}}
	})
	require.NoError(t, d.Close())
	coretest.ExecRawSQLite(t, path, `DROP TRIGGER session_pr_links_insert; DROP TRIGGER session_pr_links_update; DROP TRIGGER session_pr_links_delete; DROP TABLE session_pr_links; DELETE FROM stats WHERE key = 'session_pr_links_index_ready'; PRAGMA user_version = 129`)
	stale, err := db.Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, stale.Close()) })
	pr, err := db.ParsePRFilter("owner/repo#12")
	require.NoError(t, err)
	assert.Equal(t, []string{"worker"}, listSortedIDs(t, New(stale), db.SessionFilter{PR: pr}))
	readonly, err := db.OpenReadOnly(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, readonly.Close()) })
	assert.Equal(t, []string{"worker"}, listSortedIDs(t, New(readonly), db.SessionFilter{PR: pr}))
	coretest.InsertSession(t, stale, "worker", "proj", func(s *db.Session) {
		s.PRLinks = []db.PRLink{{Host: "github.com", Repository: "owner/repo", Number: 13}}
	})
	updated, err := db.ParsePRFilter("owner/repo#13")
	require.NoError(t, err)
	assert.Empty(t, listSortedIDs(t, New(readonly), db.SessionFilter{PR: pr}))
	assert.Equal(t, []string{"worker"}, listSortedIDs(t, New(readonly), db.SessionFilter{PR: updated}))
}

func TestFreshIsolatedSessionPRLinks(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	f, err := os.Create(path)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	d, err := db.OpenFreshIsolatedContext(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	coretest.InsertSession(t, d, "worker", "proj", func(s *db.Session) {
		s.PRLinks = []db.PRLink{{Host: "github.com", Repository: "owner/repo", Number: 12}}
	})
	pr, err := db.ParsePRFilter("owner/repo#12")
	require.NoError(t, err)
	assert.Equal(t, []string{"worker"}, listSortedIDs(t, New(d), db.SessionFilter{PR: pr}))
	coretest.InsertSession(t, d, "worker", "proj", func(s *db.Session) {
		s.PRLinks = []db.PRLink{{Host: "github.com", Repository: "owner/repo", Number: 13}}
	})
	assert.Empty(t, listSortedIDs(t, New(d), db.SessionFilter{PR: pr}))
	updated, err := db.ParsePRFilter("owner/repo#13")
	require.NoError(t, err)
	assert.Equal(t, []string{"worker"}, listSortedIDs(t, New(d), db.SessionFilter{PR: updated}))
	coretest.InsertSession(t, d, "worker", "proj")
	assert.Empty(t, listSortedIDs(t, New(d), db.SessionFilter{PR: updated}))
	coretest.InsertSession(t, d, "worker", "proj", func(s *db.Session) {
		s.PRLinks = []db.PRLink{{Host: "github.com", Repository: "owner/repo", Number: 12}}
	})
	require.NoError(t, d.DeleteSession(t.Context(), "worker"))
	var count int
	require.NoError(t, d.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM session_pr_links WHERE session_id = 'worker'`).Scan(&count))
	assert.Zero(t, count)
}

func TestSessionPRLinksRepairMissingTriggers(t *testing.T) {
	for _, version := range []int{129, 211} {
		for _, tc := range []struct {
			name, change   string
			want12, want13 []string
		}{
			{"insert", `INSERT INTO sessions(id, project, message_count, user_message_count, pr_links) VALUES ('new-worker', 'proj', 1, 2, '[{"host":"github.com","repository":"owner/repo","number":12}]')`, []string{"worker", "new-worker"}, []string{}},
			{"update", `UPDATE sessions SET pr_links = '[{"host":"github.com","repository":"owner/repo","number":13}]' WHERE id = 'worker'`, []string{}, []string{"worker"}},
			{"delete", `DELETE FROM sessions WHERE id = 'worker'`, []string{}, []string{}},
		} {
			t.Run(fmt.Sprintf("version-%d/%s", version, tc.name), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "archive.db")
				d := coretest.OpenUnmanaged(t, path, "pr-links-trigger-repair")
				coretest.InsertSession(t, d, "worker", "proj", func(s *db.Session) {
					s.PRLinks = []db.PRLink{{Host: "github.com", Repository: "owner/repo", Number: 12}}
				})
				require.NoError(t, d.Close())
				coretest.ExecRawSQLite(t, path, fmt.Sprintf(`PRAGMA user_version = %d;
					CREATE TABLE pr_index_writes (n INTEGER NOT NULL);
					INSERT INTO pr_index_writes VALUES (0);
					CREATE TRIGGER pr_index_insert AFTER INSERT ON session_pr_links BEGIN UPDATE pr_index_writes SET n = n + 1; END;
					CREATE TRIGGER pr_index_delete AFTER DELETE ON session_pr_links BEGIN UPDATE pr_index_writes SET n = n + 1; END;`, version))
				reopened, err := db.Open(t.Context(), path)
				require.NoError(t, err)
				var writes int
				require.NoError(t, reopened.Reader().QueryRowContext(t.Context(), `SELECT n FROM pr_index_writes`).Scan(&writes))
				assert.Zero(t, writes, "a ready index needs no backfill on reopen")
				require.NoError(t, reopened.Close())
				coretest.ExecRawSQLite(t, path, `DROP TRIGGER session_pr_links_`+tc.name+`; `+tc.change)
				_, err = db.OpenReadOnly(t.Context(), path)
				require.Error(t, err)
				assert.True(t, db.IsSchemaUpgradeRequired(err))
				if version == 211 && tc.name == "update" {
					conn, err := sql.Open("sqlite3", path)
					require.NoError(t, err)
					tx, err := conn.BeginTx(t.Context(), nil)
					require.NoError(t, err)
					require.NoError(t, db.InstallSessionPRLinksTriggersTx(t.Context(), tx))
					require.NoError(t, tx.Commit())
					require.NoError(t, conn.Close())
					_, err = db.OpenReadOnly(t.Context(), path)
					require.Error(t, err)
					assert.True(t, db.IsSchemaUpgradeRequired(err))
				}
				repaired, err := db.Open(t.Context(), path)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, repaired.Close()) })
				pr12, err := db.ParsePRFilter("owner/repo#12")
				require.NoError(t, err)
				pr13, err := db.ParsePRFilter("owner/repo#13")
				require.NoError(t, err)
				assert.ElementsMatch(t, tc.want12, listSortedIDs(t, New(repaired), db.SessionFilter{PR: pr12}))
				assert.ElementsMatch(t, tc.want13, listSortedIDs(t, New(repaired), db.SessionFilter{PR: pr13}))
				require.NoError(t, repaired.Reader().QueryRowContext(t.Context(), `SELECT n FROM pr_index_writes`).Scan(&writes))
				assert.Positive(t, writes, "repair rebuilds the index")
			})
		}
	}
}

func TestSessionExternalParentApplication(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "manager", "proj")

	// A launcher can link a worker before sync imports it.
	link, err := d.SetSessionExternalParent(ctx, "worker", "manager")
	require.NoError(t, err)
	assert.False(t, link.SessionFound)
	assert.False(t, link.Applied)
	assert.False(t, link.Changed)
	assert.Equal(t, db.ExternalRelationshipType, link.RelationshipType)

	for range 2 {
		coretest.InsertSession(t, d.DB, "worker", "proj")
		worker, err := d.GetSessionFull(ctx, "worker")
		require.NoError(t, err)
		require.NotNil(t, worker.ParentSessionID)
		assert.Equal(t, "manager", *worker.ParentSessionID)
		assert.Equal(t, "subagent", worker.RelationshipType)
	}

	children, err := d.GetChildSessions(ctx, "manager")
	require.NoError(t, err)
	require.Len(t, children, 1)
	assert.Equal(t, "worker", children[0].ID)

	link, err = d.GetSessionExternalParent(ctx, "worker")
	require.NoError(t, err)
	assert.True(t, link.Applied)

	cleared, err := d.ClearSessionExternalParent(ctx, "worker")
	require.NoError(t, err)
	assert.False(t, cleared.Applied)
	worker, err := d.GetSessionFull(ctx, "worker")
	require.NoError(t, err)
	assert.Nil(t, worker.ParentSessionID)
	assert.Empty(t, worker.RelationshipType)
}

func TestSessionExternalParentSkipsLinkThatClosesCycle(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	_, err := d.SetSessionExternalParent(ctx, "a", "b")
	require.NoError(t, err)
	coretest.InsertSession(t, d.DB, "a", "proj")
	b := db.Session{
		ID: "b", Project: "proj", Machine: coretest.DefaultMachine, Agent: coretest.DefaultAgent,
		MessageCount: 1, ParentSessionID: new("a"), RelationshipType: "continuation",
	}
	_, err = d.Writer().ExecContext(ctx, db.UpsertSessionBaseSQL, db.UpsertSessionArgs(b)...)
	require.NoError(t, err)

	assertParents := func(t *testing.T) {
		t.Helper()
		a, err := d.GetSession(ctx, "a")
		require.NoError(t, err)
		assert.Nil(t, a.ParentSessionID, "the launcher link must yield to the native parent")
		b, err := d.GetSession(ctx, "b")
		require.NoError(t, err)
		require.NotNil(t, b.ParentSessionID)
		assert.Equal(t, "a", *b.ParentSessionID)
		link, err := d.GetSessionExternalParent(ctx, "a")
		require.NoError(t, err)
		assert.False(t, link.Applied)
		assert.Contains(t, listSortedIDs(t, d, db.SessionFilter{}), "a")
	}
	require.NoError(t, d.LinkSubagentSessions())
	assertParents(t)

	// A reparse of a must not re-apply the link.
	coretest.InsertSession(t, d.DB, "a", "proj")
	require.NoError(t, d.LinkSubagentSessions())
	assertParents(t)

	// Scoped linking restores the launcher parent after the native cycle disappears.
	coretest.InsertSession(t, d.DB, "b", "proj")
	linked, err := d.LinkSubagentSessionsForSessions(ctx, []string{"b"})
	require.NoError(t, err)
	assert.Equal(t, 0, linked)
	a, err := d.GetSession(ctx, "a")
	require.NoError(t, err)
	require.NotNil(t, a.ParentSessionID)
	assert.Equal(t, "b", *a.ParentSessionID)
	children, err := d.GetChildSessions(ctx, "b")
	require.NoError(t, err)
	require.Len(t, children, 1)
	assert.Equal(t, "a", children[0].ID)
}

func TestAnnotationFiltersFindLaunchedWorkers(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "manager", "proj", func(s *db.Session) {
		s.UserMessageCount = 3
	})
	coretest.InsertSession(t, d.DB, "idle", "proj", func(s *db.Session) {
		s.UserMessageCount = 3
	})
	// A launcher-run worker is a headless single-prompt child session,
	// which the default list and sidebar exclusions would hide.
	coretest.InsertSession(t, d.DB, "worker", "proj", func(s *db.Session) {
		s.UserMessageCount = 1
		s.IsAutomated = true
		s.PRLinks = []db.PRLink{{
			URL: "https://github.com/acme/widgets/pull/42", Host: "github.com",
			Repository: "acme/widgets", Number: 42,
		}}
	})
	_, err := d.SetSessionExternalParent(ctx, "worker", "manager")
	require.NoError(t, err)
	_, err = d.SetSessionLabels(ctx, "worker", []string{"ticket=example"})
	require.NoError(t, err)

	pr, err := db.ParsePRFilter("acme/widgets#42")
	require.NoError(t, err)
	defaults := db.SessionFilter{ExcludeOneShot: true, ExcludeAutomated: true}
	tests := []struct {
		name   string
		filter func(db.SessionFilter) db.SessionFilter
	}{
		{name: "label", filter: func(f db.SessionFilter) db.SessionFilter {
			f.Labels = []string{"ticket=example"}
			return f
		}},
		{name: "pr", filter: func(f db.SessionFilter) db.SessionFilter {
			f.PR = pr
			return f
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The flat list selects the matching worker itself.
			assert.Equal(t, []string{"worker"},
				listSortedIDs(t, d, tt.filter(defaults)))
			_, err := d.Writer().ExecContext(ctx, "UPDATE sessions SET is_automated = 0 WHERE id = 'worker'")
			require.NoError(t, err)
			explicit := tt.filter(defaults)
			explicit.OneShotFilterSet = true
			assert.Empty(t, listSortedIDs(t, d, explicit))
			index, err := d.GetSidebarSessionIndex(ctx, explicit)
			require.NoError(t, err)
			assert.Empty(t, index.Sessions)
			explicit.IDs = []string{"worker"}
			assert.Empty(t, listSortedIDs(t, d, explicit))

			_, err = d.Writer().ExecContext(ctx, "UPDATE sessions SET is_automated = 1, user_message_count = 3 WHERE id = 'worker'")
			require.NoError(t, err)
			automated := tt.filter(defaults)
			automated.AutomatedFilterSet = true
			assert.Empty(t, listSortedIDs(t, d, automated))
			index, err = d.GetSidebarSessionIndex(ctx, automated)
			require.NoError(t, err)
			assert.Empty(t, index.Sessions)
			automated.IDs = []string{"worker"}
			assert.Empty(t, listSortedIDs(t, d, automated))

			_, err = d.Writer().ExecContext(ctx, "UPDATE sessions SET user_message_count = 1 WHERE id = 'worker'")
			require.NoError(t, err)

			// The sidebar keeps the launcher's tree and drops unrelated roots.
			for _, limit := range []int{0, 10} {
				f := tt.filter(defaults)
				f.Limit = limit
				index, err := d.GetSidebarSessionIndex(ctx, f)
				require.NoError(t, err)
				ids := []string{}
				for _, row := range index.Sessions {
					ids = append(ids, row.ID)
				}
				assert.ElementsMatch(t, []string{"manager", "worker"}, ids,
					"limit %d", limit)
				assert.Equal(t, 1, index.Total, "limit %d", limit)
			}
		})
	}

	// Without an annotation filter the defaults still hide the worker.
	assert.ElementsMatch(t, []string{"manager", "idle"}, listSortedIDs(t, d, defaults))
	defaults.IDs = []string{"worker"}
	assert.Equal(t, []string{"worker"}, listSortedIDs(t, d, defaults))
}

func TestSessionExternalParentIgnoresPassiveSessionPushReferences(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	managerID := "manager-fixture"
	workerID := "worker-fixture"
	pushedID := "pushed-fixture"
	for _, id := range []string{managerID, workerID} {
		require.NoError(t, d.UpsertSession(ctx, db.Session{
			ID: id, Project: "proj", Machine: coretest.DefaultMachine, Agent: coretest.DefaultAgent,
		}))
	}

	link, err := d.SetSessionExternalParent(ctx, workerID, managerID)
	require.NoError(t, err)
	assert.True(t, link.Applied)

	receipt, write := coretest.SessionPushFixture(pushedID)
	write.Session.UserMessageCount = 0
	write.Messages[0].Role = "assistant"
	write.Messages[0].HasToolUse = true
	write.Messages[0].ToolCalls = []db.ToolCall{{
		ToolName: "Agent", Category: "Task", SubagentSessionID: workerID,
	}}
	created, err := d.ApplySessionPush(ctx, receipt, write)
	require.NoError(t, err)
	assert.True(t, created)

	assertApplied := func() {
		link, err := d.GetSessionExternalParent(ctx, workerID)
		require.NoError(t, err)
		assert.True(t, link.Applied)
		worker, err := d.GetSession(ctx, workerID)
		require.NoError(t, err)
		require.NotNil(t, worker)
		require.NotNil(t, worker.ParentSessionID)
		assert.Equal(t, managerID, *worker.ParentSessionID)
	}
	assertCleared := func() {
		worker, err := d.GetSession(ctx, workerID)
		require.NoError(t, err)
		require.NotNil(t, worker)
		assert.Nil(t, worker.ParentSessionID)
		assert.Empty(t, worker.RelationshipType)
		_, err = d.GetSessionExternalParent(ctx, workerID)
		require.ErrorIs(t, err, sql.ErrNoRows)
	}
	_, err = d.LinkSubagentSessionsContext(ctx)
	require.NoError(t, err)
	assertApplied()
	cleared, err := d.ClearSessionExternalParent(ctx, workerID)
	require.NoError(t, err)
	assert.True(t, cleared.Changed)
	assertCleared()

	children, err := d.SubagentChildSessionIDs(ctx, []string{pushedID})
	require.NoError(t, err)
	assert.Empty(t, children)
	_, err = d.Writer().ExecContext(ctx, `UPDATE sessions SET parent_session_id = 'absent', relationship_type = 'subagent' WHERE id = ?`, workerID)
	require.NoError(t, err)
	require.NoError(t, d.QueueSubagentParentCleanupRepairs(ctx, []string{workerID}))
	_, err = d.RepairQueuedSubagentParentsContext(ctx, nil)
	require.NoError(t, err)
	worker, err := d.GetSession(ctx, workerID)
	require.NoError(t, err)
	require.NotNil(t, worker)
	assert.Nil(t, worker.ParentSessionID)
	link, err = d.SetSessionExternalParent(ctx, workerID, managerID)
	require.NoError(t, err)
	assert.True(t, link.Applied)
	assertApplied()
}

func TestAnnotationTreeSkipsHiddenAncestors(t *testing.T) {
	tests := []struct {
		name   string
		mid    func(*db.Session)
		trash  bool
		filter db.SessionFilter
	}{
		{name: "trashed middle", trash: true},
		{name: "empty middle", mid: func(s *db.Session) { s.MessageCount = 0 }},
		{
			name:   "middle outside the automation scope",
			mid:    func(s *db.Session) { s.IsAutomated = true },
			filter: db.SessionFilter{AutomatedScope: "human"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			coretest.InsertSession(t, d.DB, "root", "proj")
			coretest.InsertSession(t, d.DB, "mid", "proj", func(s *db.Session) {
				s.ParentSessionID = new("root")
				s.RelationshipType = "subagent"
				if tt.mid != nil {
					tt.mid(s)
				}
			})
			coretest.InsertSession(t, d.DB, "leaf", "proj", func(s *db.Session) {
				s.ParentSessionID = new("mid")
				s.RelationshipType = "subagent"
			})
			if tt.trash {
				require.NoError(t, d.SoftDeleteSession(ctx, "mid"))
			}
			_, err := d.SetSessionLabels(ctx, "leaf", []string{"x"})
			require.NoError(t, err)

			// The tree views never reach leaf, so the label keeps no root.
			for _, limit := range []int{0, 10} {
				f := tt.filter
				f.Labels = []string{"x"}
				f.Limit = limit
				index, err := d.GetSidebarSessionIndex(ctx, f)
				require.NoError(t, err)
				assert.Empty(t, index.Sessions, "limit %d", limit)
				assert.Zero(t, index.Total, "limit %d", limit)
			}
		})
	}
}

func TestSessionExternalParentWaitsForParentArrival(t *testing.T) {
	for _, beforeWorker := range []bool{false, true} {
		t.Run(fmt.Sprintf("before-worker=%t", beforeWorker), func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			if !beforeWorker {
				coretest.InsertSession(t, d.DB, "worker", "proj")
			}
			link, err := d.SetSessionExternalParent(ctx, "worker", "manager")
			require.NoError(t, err)
			assert.False(t, link.Applied)
			assert.False(t, link.Changed)
			coretest.InsertSession(t, d.DB, "worker", "proj")
			require.NoError(t, d.LinkSubagentSessions())
			worker, err := d.GetSession(ctx, "worker")
			require.NoError(t, err)
			assert.Nil(t, worker.ParentSessionID)
			assert.Empty(t, worker.RelationshipType)
			assert.Equal(t, []string{"worker"}, listSortedIDs(t, d, db.SessionFilter{}))
			link, err = d.GetSessionExternalParent(ctx, "worker")
			require.NoError(t, err)
			assert.Equal(t, "manager", link.ParentSessionID)
			assert.False(t, link.Applied)

			if !beforeWorker {
				_, err = d.Writer().ExecContext(ctx, `CREATE TRIGGER fail_pending_parent
				BEFORE UPDATE OF parent_session_id ON sessions
				WHEN NEW.id = 'worker' AND NEW.parent_session_id = 'manager'
				BEGIN SELECT RAISE(ABORT, 'pending parent recompute failed'); END`)
				require.NoError(t, err)
				err = d.UpsertSession(ctx, db.Session{ID: "manager", Project: "proj", Machine: coretest.DefaultMachine, Agent: coretest.DefaultAgent, MessageCount: 1})
				require.ErrorContains(t, err, "pending parent recompute failed")
				manager, err := d.GetSession(ctx, "manager")
				require.NoError(t, err)
				assert.Nil(t, manager, "failed child recomputation must roll back parent arrival")
				worker, err = d.GetSession(ctx, "worker")
				require.NoError(t, err)
				assert.Nil(t, worker.ParentSessionID)
				_, err = d.Writer().ExecContext(ctx, "DROP TRIGGER fail_pending_parent")
				require.NoError(t, err)
			}

			coretest.InsertSession(t, d.DB, "manager", "proj")
			worker, err = d.GetSession(ctx, "worker")
			require.NoError(t, err)
			require.NotNil(t, worker.ParentSessionID)
			assert.Equal(t, "manager", *worker.ParentSessionID)
			assert.Equal(t, "subagent", worker.RelationshipType)
			link, err = d.GetSessionExternalParent(ctx, "worker")
			require.NoError(t, err)
			assert.True(t, link.Applied)
			assert.Equal(t, []string{"manager"}, listSortedIDs(t, d, db.SessionFilter{}))
		})
	}
}
