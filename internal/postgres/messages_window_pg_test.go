//go:build pgtest

package postgres

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
)

const mwTestSchema = "agentsview_messages_window_test"

func mwEnsureSchema(t *testing.T, pgURL string) *sql.DB {
	t.Helper()
	pg, err := Open(t.Context(), pgURL, mwTestSchema, true)
	require.NoError(t, err, "Open")
	if takeFreshSchemaCopy(t, pgURL, mwTestSchema) {
		return pg
	}
	ctx := t.Context()
	_, err = pg.ExecContext(ctx,
		`DROP SCHEMA IF EXISTS `+mwTestSchema+` CASCADE`,
	)
	require.NoError(t, err, "drop schema")
	require.NoError(t, EnsureSchema(ctx, pg, mwTestSchema), "EnsureSchema")
	return pg
}

// mwSeedWindowMessages seeds a session with 12 messages (ordinals 0..11)
// with the same user/assistant/system role layout used by the SQLite
// GetMessagesWindow parity tests:
//
//	0 user, 1 assistant, 2 user, 3 assistant, 4 system, 5 user,
//	6 assistant, 7 user, 8 assistant, 9 system, 10 user, 11 assistant
func mwSeedWindowMessages(t *testing.T, pg *sql.DB, sessionID string) {
	t.Helper()
	_, err := pg.ExecContext(t.Context(), `
		INSERT INTO sessions
			(id, machine, project, agent,
			 message_count, user_message_count)
		VALUES ($1, 'test', 'proj', 'claude', 12, 8)
	`, sessionID)
	require.NoError(t, err, "insert session %s", sessionID)

	roles := []string{
		"user", "assistant", "user", "assistant", "system", "user",
		"assistant", "user", "assistant", "system", "user", "assistant",
	}
	for ordinal, role := range roles {
		_, err := pg.ExecContext(t.Context(), `
			INSERT INTO messages
				(session_id, ordinal, role, content,
				 content_length, is_system)
			VALUES ($1, $2, $3, 'msg', 3, $4)
		`, sessionID, ordinal, role, role == "system")
		require.NoError(t, err, "insert message %s/%d", sessionID, ordinal)
	}
}

func mwNewStore(t *testing.T, pgURL string) *Store {
	t.Helper()
	store, err := NewStore(t.Context(), pgURL, mwTestSchema, true)
	require.NoError(t, err, "NewStore")
	return store
}

func mwOrdinalsOf(msgs []db.Message) []int {
	out := make([]int, len(msgs))
	for i, m := range msgs {
		out[i] = m.Ordinal
	}
	return out
}

func TestPGGetMessagesWindow_Dialogue(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, mwTestSchema)
	pg := mwEnsureSchema(t, pgURL)
	t.Cleanup(func() { require.NoError(t, pg.Close()) })
	store := mwNewStore(t, pgURL)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	ctx := t.Context()
	_, err := pg.ExecContext(ctx, `INSERT INTO sessions
		(id, machine, project, agent, message_count, user_message_count, transcript_revision)
		VALUES ('dialogue', 'test', 'proj', 'claude', 4, 1, '7')`)
	require.NoError(t, err)
	_, err = pg.ExecContext(ctx, `INSERT INTO messages
		(session_id, ordinal, role, content, thinking_text, dialogue_text)
		VALUES
		('dialogue', 0, 'user', 'question', '', NULL),
		('dialogue', 1, 'assistant', '[Thinking] plan. Answer.', 'plan', 'Answer.'),
		('dialogue', 2, 'assistant', '[Bash] echo hi', '', ''),
		('dialogue', 3, 'assistant', '[Thinking] old plan. Legacy.', 'old plan', NULL)`)
	require.NoError(t, err)
	for _, tc := range []struct {
		name   string
		window db.MessageWindow
	}{
		{name: "unbound", window: db.MessageWindow{Asc: true, Limit: 4}},
		{name: "linear", window: db.MessageWindow{Asc: true, Limit: 4, ObservedRevision: new("")}},
		{name: "around", window: db.MessageWindow{Around: new(1), Before: 1, After: 2, ObservedRevision: new("")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msgs, err := store.GetMessagesWindow(t.Context(), "dialogue", tc.window)
			require.NoError(t, err)
			require.Len(t, msgs, 4)
			assert.Equal(t, new("question"), msgs[0].DialogueText)
			assert.Equal(t, new("Answer."), msgs[1].DialogueText)
			assert.Equal(t, new(""), msgs[2].DialogueText)
			assert.Nil(t, msgs[3].DialogueText)
			assert.Equal(t, "[Thinking] plan. Answer.", msgs[1].Content)
			if tc.window.ObservedRevision != nil {
				assert.Equal(t, "7", *tc.window.ObservedRevision)
			}
		})
	}
}

// TestPGGetMessagesWindow_AroundMidSession mirrors
// TestGetMessagesWindow_AroundMidSession.
func TestPGGetMessagesWindow_AroundMidSession(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, mwTestSchema)
	pg := mwEnsureSchema(t, pgURL)
	defer pg.Close()
	defer func() {
		_, _ = pg.ExecContext(t.Context(), `DROP SCHEMA IF EXISTS `+mwTestSchema+` CASCADE`)
	}()
	ctx := t.Context()

	mwSeedWindowMessages(t, pg, "sMid")
	store := mwNewStore(t, pgURL)
	defer store.Close()

	anchor := 6
	msgs, err := store.GetMessagesWindow(ctx, "sMid", db.MessageWindow{
		Around: &anchor, Before: 2, After: 2,
	})
	require.NoError(t, err)
	assert.Equal(t, []int{4, 5, 6, 7, 8}, mwOrdinalsOf(msgs),
		"unfiltered window should return anchor +/- 2 ordinals ascending")
}

// TestPGGetMessagesWindow_RoleFilterCountsFilteredMessages mirrors
// TestGetMessagesWindow_RoleFilterCountsFilteredMessages.
func TestPGGetMessagesWindow_RoleFilterCountsFilteredMessages(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, mwTestSchema)
	pg := mwEnsureSchema(t, pgURL)
	defer pg.Close()
	defer func() {
		_, _ = pg.ExecContext(t.Context(), `DROP SCHEMA IF EXISTS `+mwTestSchema+` CASCADE`)
	}()
	ctx := t.Context()

	mwSeedWindowMessages(t, pg, "sRoleCount")
	store := mwNewStore(t, pgURL)
	defer store.Close()

	anchor := 6
	msgs, err := store.GetMessagesWindow(ctx, "sRoleCount", db.MessageWindow{
		Around: &anchor, Before: 2, After: 2,
		Roles: []string{"user", "assistant"},
	})
	require.NoError(t, err)
	assert.Equal(t, []int{3, 5, 6, 7, 8}, mwOrdinalsOf(msgs),
		"before/after counts should count role-filtered messages, not raw ordinals")
}

// TestPGGetMessagesWindow_AnchorIncludedEvenWhenRoleFiltered mirrors
// TestGetMessagesWindow_AnchorIncludedEvenWhenRoleFiltered.
func TestPGGetMessagesWindow_AnchorIncludedEvenWhenRoleFiltered(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, mwTestSchema)
	pg := mwEnsureSchema(t, pgURL)
	defer pg.Close()
	defer func() {
		_, _ = pg.ExecContext(t.Context(), `DROP SCHEMA IF EXISTS `+mwTestSchema+` CASCADE`)
	}()
	ctx := t.Context()

	mwSeedWindowMessages(t, pg, "sAnchorFiltered")
	store := mwNewStore(t, pgURL)
	defer store.Close()

	anchor := 4 // role "system", excluded by the role filter
	msgs, err := store.GetMessagesWindow(ctx, "sAnchorFiltered", db.MessageWindow{
		Around: &anchor, Before: 1, After: 1,
		Roles: []string{"user", "assistant"},
	})
	require.NoError(t, err)
	require.Equal(t, []int{3, 4, 5}, mwOrdinalsOf(msgs),
		"anchor must be included even though its own role is filtered out")
	assert.Equal(t, "system", msgs[1].Role)
}

// TestPGGetMessagesWindow_AroundOrdinalZeroHasNoBefore mirrors
// TestGetMessagesWindow_AroundOrdinalZeroHasNoBefore.
func TestPGGetMessagesWindow_AroundOrdinalZeroHasNoBefore(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, mwTestSchema)
	pg := mwEnsureSchema(t, pgURL)
	defer pg.Close()
	defer func() {
		_, _ = pg.ExecContext(t.Context(), `DROP SCHEMA IF EXISTS `+mwTestSchema+` CASCADE`)
	}()
	ctx := t.Context()

	mwSeedWindowMessages(t, pg, "sFirst")
	store := mwNewStore(t, pgURL)
	defer store.Close()

	anchor := 0
	msgs, err := store.GetMessagesWindow(ctx, "sFirst", db.MessageWindow{
		Around: &anchor, Before: 2, After: 2,
	})
	require.NoError(t, err)
	assert.Equal(t, []int{0, 1, 2}, mwOrdinalsOf(msgs),
		"no before rows exist above the first ordinal")
}

// TestPGGetMessagesWindow_AroundLastOrdinalHasNoAfter mirrors
// TestGetMessagesWindow_AroundLastOrdinalHasNoAfter.
func TestPGGetMessagesWindow_AroundLastOrdinalHasNoAfter(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, mwTestSchema)
	pg := mwEnsureSchema(t, pgURL)
	defer pg.Close()
	defer func() {
		_, _ = pg.ExecContext(t.Context(), `DROP SCHEMA IF EXISTS `+mwTestSchema+` CASCADE`)
	}()
	ctx := t.Context()

	mwSeedWindowMessages(t, pg, "sLast")
	store := mwNewStore(t, pgURL)
	defer store.Close()

	anchor := 11
	msgs, err := store.GetMessagesWindow(ctx, "sLast", db.MessageWindow{
		Around: &anchor, Before: 2, After: 2,
	})
	require.NoError(t, err)
	assert.Equal(t, []int{9, 10, 11}, mwOrdinalsOf(msgs),
		"no after rows exist below the last ordinal")
}

// TestPGGetMessagesWindow_LinearModeWithRoles mirrors
// TestGetMessagesWindow_LinearModeWithRoles.
func TestPGGetMessagesWindow_LinearModeWithRoles(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, mwTestSchema)
	pg := mwEnsureSchema(t, pgURL)
	defer pg.Close()
	defer func() {
		_, _ = pg.ExecContext(t.Context(), `DROP SCHEMA IF EXISTS `+mwTestSchema+` CASCADE`)
	}()
	ctx := t.Context()

	mwSeedWindowMessages(t, pg, "sLinearRoles")
	store := mwNewStore(t, pgURL)
	defer store.Close()

	msgs, err := store.GetMessagesWindow(ctx, "sLinearRoles", db.MessageWindow{
		Limit: 100, Asc: true, Roles: []string{"user"},
	})
	require.NoError(t, err)
	assert.Equal(t, []int{0, 2, 5, 7, 10}, mwOrdinalsOf(msgs),
		"linear mode should apply the role filter like the around mode")
}

// TestPGGetMessagesWindow_EmptyRolesEquivalentToGetMessages mirrors
// TestGetMessagesWindow_EmptyRolesEquivalentToGetMessages.
func TestPGGetMessagesWindow_EmptyRolesEquivalentToGetMessages(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, mwTestSchema)
	pg := mwEnsureSchema(t, pgURL)
	defer pg.Close()
	defer func() {
		_, _ = pg.ExecContext(t.Context(), `DROP SCHEMA IF EXISTS `+mwTestSchema+` CASCADE`)
	}()
	ctx := t.Context()

	mwSeedWindowMessages(t, pg, "sEquiv")
	store := mwNewStore(t, pgURL)
	defer store.Close()

	direct, err := store.GetMessages(ctx, "sEquiv", 3, 5, true)
	require.NoError(t, err)

	from := 3
	windowed, err := store.GetMessagesWindow(ctx, "sEquiv", db.MessageWindow{
		From: &from, Limit: 5, Asc: true,
	})
	require.NoError(t, err)
	assert.Equal(t, direct, windowed,
		"empty Roles should behave identically to GetMessages")
}

// TestPGGetMessagesWindow_ReportsRevisionWithRows covers the revision the
// window statements select alongside their rows.
func TestPGGetMessagesWindow_ReportsRevisionWithRows(t *testing.T) {
	t.Parallel()
	pgURL := testPGSchemaURL(t, mwTestSchema)
	pg := mwEnsureSchema(t, pgURL)
	defer pg.Close()
	defer func() {
		_, _ = pg.ExecContext(t.Context(), `DROP SCHEMA IF EXISTS `+mwTestSchema+` CASCADE`)
	}()
	ctx := t.Context()

	mwSeedWindowMessages(t, pg, "sRev")
	_, err := pg.ExecContext(t.Context(), `UPDATE sessions SET transcript_revision = 'rev-7' WHERE id = $1`, "sRev")
	require.NoError(t, err)
	store := mwNewStore(t, pgURL)
	defer store.Close()

	from := 4
	revision := ""
	msgs, err := store.GetMessagesWindow(ctx, "sRev", db.MessageWindow{
		From: &from, Limit: 3, Asc: true,
		Roles:            []string{"user", "assistant"},
		ObservedRevision: &revision,
	})
	require.NoError(t, err)
	assert.Equal(t, []int{5, 6, 7}, mwOrdinalsOf(msgs))
	assert.Equal(t, "rev-7", revision,
		"linear page must report the session revision it was read at")

	anchor := 6
	revision = ""
	msgs, err = store.GetMessagesWindow(ctx, "sRev", db.MessageWindow{
		Around: &anchor, Before: 2, After: 2,
		Roles:            []string{"user", "assistant"},
		ObservedRevision: &revision,
	})
	require.NoError(t, err)
	assert.Equal(t, []int{3, 5, 6, 7, 8}, mwOrdinalsOf(msgs))
	assert.Equal(t, "rev-7", revision,
		"around window must report the session revision it was read at")

	revision = ""
	msgs, err = store.GetMessagesWindow(ctx, "missing", db.MessageWindow{
		Around: &anchor, Before: 2, After: 2, ObservedRevision: &revision,
	})
	require.NoError(t, err)
	assert.Empty(t, msgs)
	assert.Empty(t, revision, "no rows means no revision to describe them")
}

func TestPGGetMessagesWindow_CompactBoundary(t *testing.T) {
	t.Parallel()
	pgURL := testPGURL(t)
	pg := mwEnsureSchema(t, pgURL)
	defer pg.Close()
	mwSeedWindowMessages(t, pg, "boundary")
	_, err := pg.ExecContext(t.Context(), `UPDATE messages SET is_compact_boundary = TRUE, is_system = TRUE WHERE session_id = $1 AND ordinal IN (3, 8)`, "boundary")
	require.NoError(t, err)
	store := mwNewStore(t, pgURL)
	defer store.Close()
	msgs, err := store.GetMessagesWindow(t.Context(), "boundary", db.MessageWindow{Limit: 100, Asc: true, CompactBoundaryOnly: true})
	require.NoError(t, err)
	assert.Equal(t, []int{3, 8}, mwOrdinalsOf(msgs))
}
