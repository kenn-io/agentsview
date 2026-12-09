//go:build pgtest

package postgres

import (
	"slices"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

func TestGetActiveProjectLabelsIncludesRelationshipSessions(t *testing.T) {
	t.Parallel()
	pgURL := testPGStoreURL(t)
	ensureStoreSchema(t, pgURL)

	store, err := NewStore(t.Context(), pgURL, testSchema, true)
	require.NoError(t, err, "NewStore")
	defer store.Close()

	_, err = store.DB().ExecContext(t.Context(), `
		INSERT INTO sessions
			(id, machine, project, agent, relationship_type)
		VALUES
			('active-project-subagent', 'm', 'child-only', 'claude', 'subagent'),
			('active-project-fork', 'm', 'fork-only', 'claude', 'fork'),
			('active-project-deleted', 'm', 'deleted-only', 'claude', 'root');
		UPDATE sessions
		SET deleted_at = NOW()
		WHERE id = 'active-project-deleted'
	`)
	require.NoError(t, err)

	labels, err := store.GetActiveProjectLabels(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []string{
		"child-only", "fork-only", "test-project",
	}, labels)
}

func TestSessionFilterIncludesEmptyForProjectMapping(t *testing.T) {
	t.Parallel()
	pgURL := testPGStoreURL(t)
	ensureStoreSchema(t, pgURL)
	store, err := NewStore(t.Context(), pgURL, testSchema, true)
	require.NoError(t, err)
	t.Cleanup(func() { store.Close() })
	_, err = store.DB().ExecContext(t.Context(), `INSERT INTO sessions (id, machine, project, agent, message_count)
		VALUES ('empty', 'm', 'mapping', 'claude', 0), ('populated', 'm', 'mapping', 'claude', 2)`)
	require.NoError(t, err)
	for _, includeEmpty := range []bool{false, true} {
		page, err := store.ListSessions(t.Context(), db.SessionFilter{
			ProjectLabels: []string{"mapping"}, IncludeEmpty: includeEmpty,
		})
		require.NoError(t, err)
		ids := make([]string, len(page.Sessions))
		for i, session := range page.Sessions {
			ids[i] = session.ID
		}
		want := []string{"populated"}
		if includeEmpty {
			want = append(want, "empty")
		}
		assert.ElementsMatch(t, want, ids)
		assert.Equal(t, len(want), page.Total)
	}
}

func TestSidebarIncludesAutomatedLaunchChild(t *testing.T) {
	t.Parallel()
	pgURL := testPGStoreURL(t)
	ensureStoreSchema(t, pgURL)
	store, err := NewStore(t.Context(), pgURL, testSchema, true)
	require.NoError(t, err)
	t.Cleanup(func() { store.Close() })
	_, err = store.DB().ExecContext(t.Context(), `
		INSERT INTO sessions
			(id, machine, project, agent, relationship_type, parent_session_id,
			 message_count, user_message_count, is_automated, labels, created_at, session_kind)
		VALUES
			('launcher', 'm', 'launch-project', 'claude', 'root', NULL, 3, 3, false, '{}', NOW(), ''),
			('worker', 'm', 'launch-project', 'codex', 'subagent', 'launcher', 1, 1, true, '{}', NOW(), 'non-interactive'),
			('native', 'm', 'launch-project', 'codex', 'subagent', 'launcher', 1, 1, true, '{}', NOW(), 'non-interactive'),
			('spawned', 'm', 'launch-project', 'codex', 'subagent', 'launcher', 1, 1, true, '{}', NOW(), 'non-interactive')`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(t.Context(), `UPDATE sessions SET parser_parent_session_id = 'launcher' WHERE id = 'native'`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(t.Context(), `INSERT INTO tool_calls (session_id, tool_name, category, message_ordinal, subagent_session_id) VALUES ('launcher', 'Task', 'Task', 0, 'spawned')`)
	require.NoError(t, err)
	for _, limit := range []int{0, 10} {
		index, err := store.GetSidebarSessionIndex(t.Context(), db.SessionFilter{
			Project: "launch-project", ExcludeOneShot: true, ExcludeAutomated: true, Limit: limit,
		})
		require.NoError(t, err)
		ids := make([]string, 0, len(index.Sessions))
		for _, row := range index.Sessions {
			ids = append(ids, row.ID)
		}
		assert.ElementsMatch(t, []string{"launcher", "worker"}, ids, "limit %d", limit)
		assert.Equal(t, 1, index.Total, "limit %d", limit)
	}
}

func TestListSessionsDateFilterIncludesOverlappingSessions(t *testing.T) {
	t.Parallel()
	pgURL := testPGStoreURL(t)
	ensureStoreSchema(t, pgURL)

	store, err := NewStore(t.Context(), pgURL, testSchema, true)
	require.NoError(t, err, "NewStore")
	defer store.Close()

	_, err = store.DB().ExecContext(t.Context(), `
		INSERT INTO sessions
			(id, machine, project, agent, started_at, ended_at,
			 message_count, user_message_count)
		VALUES
			('date-overlap-before', 'm', 'date-overlap', 'claude',
			 '2024-06-16T02:00:00Z'::timestamptz,
			 '2024-06-16T03:59:59Z'::timestamptz, 2, 1),
			('date-overlap-spanning', 'm', 'date-overlap', 'claude',
			 '2024-06-16T03:00:00Z'::timestamptz,
			 '2024-06-16T10:00:00Z'::timestamptz, 2, 1),
			('date-overlap-open', 'm', 'date-overlap', 'claude',
			 '2024-06-16T02:00:00Z'::timestamptz,
			 NULL, 2, 1),
			('date-overlap-after', 'm', 'date-overlap', 'claude',
			 '2024-06-17T04:00:00Z'::timestamptz,
			 '2024-06-17T05:00:00Z'::timestamptz, 2, 1),
			('date-overlap-child', 'm', 'date-overlap', 'claude',
			 '2024-06-17T08:00:00Z'::timestamptz,
			 '2024-06-17T09:00:00Z'::timestamptz, 1, 1);
		UPDATE sessions
		SET parent_session_id = 'date-overlap-spanning',
			relationship_type = 'subagent'
		WHERE id = 'date-overlap-child';
		INSERT INTO messages
			(session_id, ordinal, role, content, timestamp, content_length)
		VALUES
			('date-overlap-open', 1, 'user', 'x',
			 '2024-06-17T03:59:59Z'::timestamptz, 1)
	`)
	require.NoError(t, err, "seeding date-overlap sessions")

	page, err := store.ListSessions(t.Context(), db.SessionFilter{
		Project:  "date-overlap",
		Date:     "2024-06-16",
		Timezone: "America/New_York",
		Limit:    50,
	})
	require.NoError(t, err, "ListSessions")
	ids := make([]string, len(page.Sessions))
	for i, session := range page.Sessions {
		ids[i] = session.ID
	}
	slices.Sort(ids)
	assert.Equal(t, []string{
		"date-overlap-open",
		"date-overlap-spanning",
	}, ids)

	index, err := store.GetSidebarSessionIndex(t.Context(), db.SessionFilter{
		Project:  "date-overlap",
		Date:     "2024-06-16",
		Timezone: "America/New_York",
	})
	require.NoError(t, err, "GetSidebarSessionIndex")
	ids = ids[:0]
	for _, session := range index.Sessions {
		ids = append(ids, session.ID)
	}
	slices.Sort(ids)
	assert.Equal(t, []string{
		"date-overlap-child",
		"date-overlap-open",
		"date-overlap-spanning",
	}, ids)
}

// TestListSessions_HasSecret verifies that the HasSecret filter
// returns only sessions where secret_leak_count > 0.
func TestListSessions_HasSecret(t *testing.T) {
	t.Parallel()
	pgURL := testPGStoreURL(t)
	ensureStoreSchema(t, pgURL)

	store, err := NewStore(t.Context(), pgURL, testSchema, true)
	require.NoError(t, err, "NewStore")
	defer store.Close()

	pg := store.DB()

	// Seed a session with leaks and one without.
	_, err = pg.ExecContext(t.Context(), `
		INSERT INTO sessions
			(id, machine, project, agent, first_message,
			 started_at, ended_at, message_count,
			 user_message_count, secret_leak_count)
		VALUES
			('has-secret-leaky', 'test-machine', 'test-project',
			 'claude-code', 'secret session',
			 '2026-03-12T09:00:00Z'::timestamptz,
			 '2026-03-12T09:30:00Z'::timestamptz,
			 2, 1, 3),
			('has-secret-clean', 'test-machine', 'test-project',
			 'claude-code', 'clean session',
			 '2026-03-12T08:00:00Z'::timestamptz,
			 '2026-03-12T08:30:00Z'::timestamptz,
			 2, 1, 0)
	`)
	require.NoError(t, err, "inserting test sessions")

	ctx := t.Context()
	page, err := store.ListSessions(ctx, db.SessionFilter{
		HasSecret: true,
		Limit:     50,
	})
	require.NoError(t, err, "ListSessions")

	// Only the leaky session should appear.
	for _, s := range page.Sessions {
		assert.NotEqual(t, "has-secret-clean", s.ID,
			"clean session (secret_leak_count=0) included in HasSecret results")
	}

	var found *db.Session
	for i := range page.Sessions {
		if page.Sessions[i].ID == "has-secret-leaky" {
			found = &page.Sessions[i]
			break
		}
	}
	require.NotNil(t, found, "leaky session not found in HasSecret results")
	assert.Equal(t, 3, found.SecretLeakCount)

	_, err = pg.ExecContext(t.Context(), `
		UPDATE sessions
		SET secrets_rules_version = 'v-current'
		WHERE id = 'has-secret-leaky';
		INSERT INTO sessions
			(id, machine, project, agent, first_message,
			 started_at, ended_at, message_count,
			 user_message_count, secret_leak_count, secrets_rules_version)
		VALUES
			('has-secret-stale', 'test-machine', 'test-project',
			 'claude-code', 'stale secret session',
			 '2026-03-12T07:00:00Z'::timestamptz,
			 '2026-03-12T07:30:00Z'::timestamptz,
			 2, 1, 2, 'old-rules')
	`)
	require.NoError(t, err, "seeding stale secret session")
	current, err := store.ListSessions(ctx, db.SessionFilter{
		HasSecret:            true,
		SecretsRulesVersions: []string{"v-current"},
		Limit:                50,
	})
	require.NoError(t, err, "ListSessions current rules")
	for _, s := range current.Sessions {
		require.NotEqual(t, "has-secret-stale", s.ID,
			"stale secret session included in versioned HasSecret results")
	}
}

// TestListSessions_Sort verifies a non-default sort and its keyset cursor render
// correctly on PostgreSQL (numbered placeholders, ::bigint cast). Scoped to a
// unique project so the schema's seed session does not interfere.
func TestListSessions_Sort(t *testing.T) {
	t.Parallel()
	pgURL := testPGStoreURL(t)
	ensureStoreSchema(t, pgURL)

	store, err := NewStore(t.Context(), pgURL, testSchema, true)
	require.NoError(t, err, "NewStore")
	defer store.Close()

	_, err = store.DB().ExecContext(t.Context(), `
		INSERT INTO sessions
			(id, machine, project, agent, first_message,
			 started_at, ended_at, message_count, user_message_count)
		VALUES
			('sort-a', 'm', 'sort-test', 'claude', 'a',
			 '2026-03-01T00:00:00Z'::timestamptz, '2026-03-01T00:10:00Z'::timestamptz, 3, 1),
			('sort-b', 'm', 'sort-test', 'claude', 'b',
			 '2026-03-02T00:00:00Z'::timestamptz, '2026-03-02T00:10:00Z'::timestamptz, 9, 1),
			('sort-c', 'm', 'sort-test', 'claude', 'c',
			 '2026-03-03T00:00:00Z'::timestamptz, '2026-03-03T00:10:00Z'::timestamptz, 6, 1)
	`)
	require.NoError(t, err, "seeding sort sessions")

	ctx := t.Context()
	ids := func(sessions []db.Session) []string {
		out := make([]string, len(sessions))
		for i, s := range sessions {
			out[i] = s.ID
		}
		return out
	}

	// messages ascending (the default for non-recent sorts).
	asc, err := store.ListSessions(ctx, db.SessionFilter{
		Project: "sort-test", OrderBy: "messages", Limit: 10,
	})
	require.NoError(t, err, "ListSessions sort asc")
	require.Equal(t, []string{"sort-a", "sort-c", "sort-b"}, ids(asc.Sessions))

	// Paginated walk one row at a time exercises the ::bigint keyset cursor.
	var walked []string
	cursor := ""
	for {
		page, err := store.ListSessions(ctx, db.SessionFilter{
			Project: "sort-test", OrderBy: "messages", Limit: 1, Cursor: cursor,
		})
		require.NoError(t, err, "ListSessions sort page")
		walked = append(walked, ids(page.Sessions)...)
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	require.Equal(t, []string{"sort-a", "sort-c", "sort-b"}, walked)
}

// TestListSessions_SortMultiKey verifies a mixed-direction multi-key sort on
// PostgreSQL, where the lexicographic OR-expansion places ::bigint and
// ::timestamptz casts on the equality and comparison clauses. The paginated walk
// must match the full listing.
func TestListSessions_SortMultiKey(t *testing.T) {
	t.Parallel()
	pgURL := testPGStoreURL(t)
	ensureStoreSchema(t, pgURL)

	store, err := NewStore(t.Context(), pgURL, testSchema, true)
	require.NoError(t, err, "NewStore")
	defer store.Close()

	_, err = store.DB().ExecContext(t.Context(), `
		INSERT INTO sessions
			(id, machine, project, agent, first_message,
			 started_at, message_count, user_message_count)
		VALUES
			('mk-a', 'm', 'mk', 'claude', 'a', '2024-03-01T00:00:00Z'::timestamptz, 1, 2),
			('mk-b', 'm', 'mk', 'claude', 'b', '2024-01-01T00:00:00Z'::timestamptz, 1, 2),
			('mk-c', 'm', 'mk', 'claude', 'c', '2024-02-01T00:00:00Z'::timestamptz, 2, 2),
			('mk-d', 'm', 'mk', 'claude', 'd', '2024-05-01T00:00:00Z'::timestamptz, 2, 2),
			('mk-e', 'm', 'mk', 'claude', 'e', '2024-03-01T00:00:00Z'::timestamptz, 1, 2)
	`)
	require.NoError(t, err, "seeding multi-key sessions")

	ctx := t.Context()
	ids := func(sessions []db.Session) []string {
		out := make([]string, len(sessions))
		for i, s := range sessions {
			out[i] = s.ID
		}
		return out
	}
	asc, desc := false, true
	sortKeys := []db.SortKey{
		{Key: "messages", Descending: &asc},
		{Key: "started", Descending: &desc},
	}

	full, err := store.ListSessions(ctx, db.SessionFilter{
		Project: "mk", Sort: sortKeys, Limit: 100,
	})
	require.NoError(t, err, "ListSessions multi-key")
	want := ids(full.Sessions)
	require.Equal(t, []string{"mk-e", "mk-a", "mk-b", "mk-d", "mk-c"}, want)

	var walked []string
	seen := map[string]bool{}
	cursor := ""
	for {
		page, err := store.ListSessions(ctx, db.SessionFilter{
			Project: "mk", Sort: sortKeys, Limit: 1, Cursor: cursor,
		})
		require.NoError(t, err, "ListSessions multi-key page")
		for _, s := range page.Sessions {
			require.False(t, seen[s.ID], "duplicate %s", s.ID)
			seen[s.ID] = true
			walked = append(walked, s.ID)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	require.Equal(t, want, walked, "paginated walk matches full listing")
}

// TestListSessions_SortSecretsVersioned verifies the version-gated secrets sort
// renders on PostgreSQL, where the gating CASE places numbered placeholders
// inside both ORDER BY and the keyset cursor predicate.
func TestListSessions_SortSecretsVersioned(t *testing.T) {
	t.Parallel()
	pgURL := testPGStoreURL(t)
	ensureStoreSchema(t, pgURL)

	store, err := NewStore(t.Context(), pgURL, testSchema, true)
	require.NoError(t, err, "NewStore")
	defer store.Close()

	_, err = store.DB().ExecContext(t.Context(), `
		INSERT INTO sessions
			(id, machine, project, agent, first_message,
			 started_at, ended_at, message_count, user_message_count,
			 secret_leak_count, secrets_rules_version)
		VALUES
			('sec-cur', 'm', 'sec-test', 'claude', 'a',
			 '2026-03-01T00:00:00Z'::timestamptz, '2026-03-01T00:10:00Z'::timestamptz, 2, 1, 5, 'v1'),
			('sec-stale', 'm', 'sec-test', 'claude', 'b',
			 '2026-03-02T00:00:00Z'::timestamptz, '2026-03-02T00:10:00Z'::timestamptz, 2, 1, 9, 'old'),
			('sec-none', 'm', 'sec-test', 'claude', 'c',
			 '2026-03-03T00:00:00Z'::timestamptz, '2026-03-03T00:10:00Z'::timestamptz, 2, 1, 0, '')
	`)
	require.NoError(t, err, "seeding secret sessions")

	ctx := t.Context()
	ids := func(sessions []db.Session) []string {
		out := make([]string, len(sessions))
		for i, s := range sessions {
			out[i] = s.ID
		}
		return out
	}

	// With v1 active, the stale 9 gates to 0, so the current-version 5 leads.
	gated, err := store.ListSessions(ctx, db.SessionFilter{
		Project:              "sec-test",
		OrderBy:              "secrets",
		Descending:           new(true),
		SecretsRulesVersions: []string{"v1"},
		Limit:                10,
	})
	require.NoError(t, err, "ListSessions secrets gated")
	require.Equal(t, "sec-cur", ids(gated.Sessions)[0])

	// Paginate one at a time so the gating CASE also renders in the cursor
	// predicate; the current-version session must still lead with no dupes.
	var walked []string
	seen := map[string]bool{}
	cursor := ""
	for {
		page, err := store.ListSessions(ctx, db.SessionFilter{
			Project:              "sec-test",
			OrderBy:              "secrets",
			Descending:           new(true),
			SecretsRulesVersions: []string{"v1"},
			Limit:                1,
			Cursor:               cursor,
		})
		require.NoError(t, err, "ListSessions secrets page")
		for _, s := range page.Sessions {
			require.False(t, seen[s.ID], "duplicate %s", s.ID)
			seen[s.ID] = true
			walked = append(walked, s.ID)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	require.Len(t, walked, 3)
	require.Equal(t, "sec-cur", walked[0])
}

// TestListSessions_SortNullsLast verifies a nullable sort (health) places NULL
// rows last on PostgreSQL and paginates across the sentinel boundary.
func TestListSessions_SortNullsLast(t *testing.T) {
	t.Parallel()
	pgURL := testPGStoreURL(t)
	ensureStoreSchema(t, pgURL)

	store, err := NewStore(t.Context(), pgURL, testSchema, true)
	require.NoError(t, err, "NewStore")
	defer store.Close()

	_, err = store.DB().ExecContext(t.Context(), `
		INSERT INTO sessions
			(id, machine, project, agent, first_message,
			 started_at, ended_at, message_count, user_message_count, health_score)
		VALUES
			('h20', 'm', 'null-test', 'claude', 'a',
			 '2026-03-01T00:00:00Z'::timestamptz, '2026-03-01T00:10:00Z'::timestamptz, 2, 1, 20),
			('h80', 'm', 'null-test', 'claude', 'b',
			 '2026-03-02T00:00:00Z'::timestamptz, '2026-03-02T00:10:00Z'::timestamptz, 2, 1, 80),
			('hnull', 'm', 'null-test', 'claude', 'c',
			 '2026-03-03T00:00:00Z'::timestamptz, '2026-03-03T00:10:00Z'::timestamptz, 2, 1, NULL)
	`)
	require.NoError(t, err, "seeding health sessions")

	ctx := t.Context()
	var walked []string
	cursor := ""
	for {
		page, err := store.ListSessions(ctx, db.SessionFilter{
			Project: "null-test", OrderBy: "health", Limit: 1, Cursor: cursor,
		})
		require.NoError(t, err, "ListSessions health page")
		for _, s := range page.Sessions {
			walked = append(walked, s.ID)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	// Ascending with NULLs last, paginated across the sentinel boundary.
	require.Equal(t, []string{"h20", "h80", "hnull"}, walked)
}

func TestFindSessionIDsByPartialLiteralCaseSensitivePG(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)

	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	local := testDB(t)
	for _, id := range []string{"abc_def", "abcXdef", "abc%def", "ABCdef"} {
		require.NoError(t, local.UpsertSession(t.Context(), db.Session{
			ID: id, Project: "proj", Machine: "local",
			Agent: "claude", MessageCount: 1,
		}), "upsert %q", id)
	}

	syncer := &Sync{
		pg:         pg,
		local:      local,
		machine:    "test-machine",
		schema:     schema,
		schemaDone: true,
	}
	_, err = syncer.Push(ctx, true, nil)
	require.NoError(t, err, "Push")

	store := &Store{pg: pg}
	got, err := store.FindSessionIDsByPartial(ctx, "c_d", 10)
	require.NoError(t, err, "underscore lookup")
	assert.Equal(t, []string{"abc_def"}, got)

	got, err = store.FindSessionIDsByPartial(ctx, "c%d", 10)
	require.NoError(t, err, "percent lookup")
	assert.Equal(t, []string{"abc%def"}, got)

	got, err = store.FindSessionIDsByPartial(ctx, "abc", 10)
	require.NoError(t, err, "case-sensitive lookup")
	assert.ElementsMatch(t, []string{"abc_def", "abcXdef", "abc%def"}, got)
	assert.NotContains(t, got, "ABCdef")
}

func TestFindSessionIDsByRawSuffixPG(t *testing.T) {
	t.Parallel()
	const schema = pgPushTestSchema
	pgURL := testPGSchemaURL(t, schema)

	pg, err := Open(t.Context(), pgURL, schema, true)
	require.NoError(t, err, "Open")
	defer pg.Close()

	ctx := t.Context()
	require.NoError(t, EnsureSchema(ctx, pg, schema), "EnsureSchema")

	insert := func(id, ended string, deleted bool) {
		deletedAt := any(nil)
		if deleted {
			deletedAt = "2024-01-01T00:00:00Z"
		}
		_, insertErr := pg.ExecContext(t.Context(), `
			INSERT INTO sessions
				(id, machine, project, agent, message_count, created_at, ended_at, deleted_at)
			VALUES ($1, 'test', 'project', 'claude', 1, $2, $2, $3)`,
			id, ended, deletedAt,
		)
		require.NoError(t, insertErr, "insert %q", id)
	}
	insert("remote~U", "2024-01-01T00:00:00Z", false)
	for i := range 1000 {
		insert("remote~U-E"+strconv.Itoa(i), "2025-01-01T00:00:00Z", false)
	}
	insert("host~P-E", "2024-01-02T00:00:00Z", false)
	insert("codex:colon", "2024-01-02T00:00:00Z", false)
	insert("host~wild_%_literal", "2024-01-03T00:00:00Z", false)
	insert("host~trashed", "2024-01-04T00:00:00Z", true)
	insert("plain-id", "2024-01-05T00:00:00Z", false)

	store := &Store{pg: pg}
	got, err := store.FindSessionIDsByRawSuffix(ctx, "U", 2)
	require.NoError(t, err, "host suffix lookup")
	assert.Equal(t, []string{"remote~U"}, got)
	rootIDs := append([]string(nil), got...)

	got, err = store.FindSessionIDsByRawSuffix(ctx, "colon", 2)
	require.NoError(t, err, "colon suffix lookup")
	assert.Equal(t, []string{"codex:colon"}, got)
	colonIDs := append([]string(nil), got...)

	got, err = store.FindSessionIDsByRawSuffix(ctx, "wild_%_literal", 2)
	require.NoError(t, err, "literal wildcard lookup")
	assert.Equal(t, []string{"host~wild_%_literal"}, got)
	wildcardIDs := append([]string(nil), got...)

	got, err = store.FindSessionIDsByRawSuffix(ctx, "trashed", 2)
	require.NoError(t, err, "visibility lookup")
	assert.Empty(t, got)
	trashedIDs := append([]string(nil), got...)

	got, err = store.FindSessionIDsByRawSuffix(ctx, "E", 2)
	require.NoError(t, err, "fork entry lookup")
	assert.Empty(t, got)
	entryIDs := append([]string(nil), got...)

	got, err = store.FindSessionIDsByRawSuffix(ctx, "plain-id", 2)
	require.NoError(t, err, "exact lookup")
	assert.Equal(t, []string{"plain-id"}, got)
	t.Logf("head: postgres_root=%v colon=%v wildcard=%v trashed=%v entry=%v exact=%v", rootIDs, colonIDs, wildcardIDs, trashedIDs, entryIDs, got)
}

func TestGetMatchingMachineIDs(t *testing.T) {
	t.Parallel()
	pgURL := testPGStoreURL(t)
	ensureStoreSchema(t, pgURL)
	store, err := NewStore(t.Context(), pgURL, testSchema, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	_, err = store.DB().ExecContext(t.Context(), `INSERT INTO sessions (id, machine, project, agent)
		VALUES ('machine-match', 'machine-a', 'project', 'claude')`)
	require.NoError(t, err)
	ids, err := store.GetMatchingMachineIDs(t.Context(), []string{"machine-a", "missing"})
	require.NoError(t, err)
	assert.Equal(t, []string{"machine-a"}, ids)
}

func TestListSessionsModelFilterAndModels(t *testing.T) {
	t.Parallel()
	pgURL := testPGStoreURL(t)
	ensureStoreSchema(t, pgURL)
	store, err := NewStore(t.Context(), pgURL, testSchema, true)
	require.NoError(t, err)
	t.Cleanup(func() { store.Close() })
	ctx := t.Context()
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sessions (id, machine, project, agent, message_count, user_message_count)
		VALUES
			('mixed', 'm', 'model-project', 'claude', 3, 1),
			('usage-only', 'm', 'model-project', 'claude', 1, 1),
			('other', 'm', 'model-project', 'claude', 1, 1)`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (session_id, ordinal, role, content, content_length, model, token_usage)
		VALUES
			('mixed', 0, 'user', 'hi', 2, 'user-selected', ''),
			('mixed', 1, 'assistant', 'a', 1, 'model-a', ''),
			('mixed', 2, 'assistant', 'b', 1, 'model-b', ''),
			('usage-only', 0, 'user', 'hi', 2, '', ''),
			('other', 0, 'assistant', 'c', 1, 'model-c', '')`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO usage_events (session_id, source, model, input_tokens)
		VALUES
			('mixed', 'session', 'model-usage', 1),
			('usage-only', 'session', 'model-usage', 1),
			('usage-only', 'session', '<synthetic>', 1)`)
	require.NoError(t, err)

	list := func(f db.SessionFilter) map[string][]string {
		t.Helper()
		f.Project = "model-project"
		page, err := store.ListSessions(ctx, f)
		require.NoError(t, err)
		got := map[string][]string{}
		for _, s := range page.Sessions {
			got[s.ID] = s.Models
		}
		return got
	}

	assert.Equal(t, map[string][]string{
		"mixed":      {"model-a", "model-b", "model-usage"},
		"usage-only": {"model-usage"},
		"other":      {"model-c"},
	}, list(db.SessionFilter{}))
	assert.Equal(t, map[string][]string{
		"mixed":      {"model-a", "model-b", "model-usage"},
		"usage-only": {"model-usage"},
	}, list(db.SessionFilter{Model: "model-usage"}))
	assert.Equal(t, map[string][]string{
		"mixed": {"model-a", "model-b", "model-usage"},
	}, list(db.SessionFilter{Model: "model-b"}))
	assert.Empty(t, list(db.SessionFilter{Model: "user-selected"}), "a user message's selected model is not use")
	assert.Empty(t, list(db.SessionFilter{Model: "<synthetic>"}))
}

func TestListSessionsModelUseBoundedByDateRange(t *testing.T) {
	t.Parallel()
	pgURL := testPGStoreURL(t)
	ensureStoreSchema(t, pgURL)
	store, err := NewStore(t.Context(), pgURL, testSchema, true)
	require.NoError(t, err)
	t.Cleanup(func() { store.Close() })
	ctx := t.Context()
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO sessions (id, machine, project, agent, message_count, user_message_count, started_at, ended_at)
		VALUES
			('recent', 'm', 'window', 'claude', 2, 1, '2026-05-01T09:00:00Z', '2026-05-20T09:00:00Z'),
			('old', 'm', 'window', 'claude', 2, 1, '2026-05-01T09:00:00Z', '2026-05-20T09:00:00Z'),
			('usage-old', 'm', 'window', 'claude', 2, 1, '2026-05-01T09:00:00Z', '2026-05-20T09:00:00Z'),
			('untimed-in', 'm', 'window', 'claude', 2, 1, '2026-05-16T09:00:00Z', '2026-05-20T09:00:00Z'),
			('untimed-out', 'm', 'window', 'claude', 2, 1, '2026-05-01T09:00:00Z', '2026-05-20T09:00:00Z'),
			('usage-untimed-in', 'm', 'window', 'claude', 2, 1, '2026-05-16T09:00:00Z', '2026-05-20T09:00:00Z'),
			('usage-untimed-out', 'm', 'window', 'claude', 2, 1, '2026-05-01T09:00:00Z', '2026-05-20T09:00:00Z')`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO messages (session_id, ordinal, role, content, content_length, model, token_usage, timestamp)
		VALUES
			('recent', 0, 'assistant', 'a', 1, 'old-model', '', '2026-05-02T09:00:00Z'),
			('recent', 1, 'assistant', 'b', 1, 'target', '', '2026-05-19T09:00:00Z'),
			('old', 0, 'assistant', 'a', 1, 'target', '', '2026-05-02T09:00:00Z'),
			('old', 1, 'assistant', 'b', 1, 'other', '', '2026-05-19T09:00:00Z'),
			('untimed-in', 0, 'assistant', 'a', 1, 'target', '', NULL),
			('untimed-out', 0, 'assistant', 'a', 1, 'target', '', NULL)`)
	require.NoError(t, err)
	_, err = store.DB().ExecContext(ctx, `
		INSERT INTO usage_events (session_id, source, model, input_tokens, occurred_at)
		VALUES
			('usage-old', 'session', 'target', 1, '2026-05-02T09:00:00Z'),
			('usage-untimed-in', 'session', 'target', 1, NULL),
			('usage-untimed-out', 'session', 'target', 1, NULL)`)
	require.NoError(t, err)

	ids := func(f db.SessionFilter) []string {
		t.Helper()
		f.Project, f.Model = "window", "target"
		page, err := store.ListSessions(ctx, f)
		require.NoError(t, err)
		var out []string
		for _, s := range page.Sessions {
			out = append(out, s.ID)
		}
		return out
	}
	assert.ElementsMatch(t, []string{"recent", "untimed-in", "usage-untimed-in"},
		ids(db.SessionFilter{DateFrom: "2026-05-15"}))
	assert.ElementsMatch(t, []string{"recent", "untimed-in", "usage-untimed-in"},
		ids(db.SessionFilter{ActiveSince: "2026-05-15T00:00:00Z"}))
	assert.ElementsMatch(t, []string{"old", "usage-old", "untimed-out", "usage-untimed-out"},
		ids(db.SessionFilter{DateTo: "2026-05-10"}))
}
