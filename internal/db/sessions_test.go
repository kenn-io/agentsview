package db_test

import (
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// TestSessionIDTail checks the Go tail against the SQLite expression that
// idx_sessions_id_tail indexes. If they disagree, raw ID lookups seek the
// wrong index entry and miss sessions.
func TestSessionIDTail(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	for _, tc := range []struct{ id, want string }{
		{"uuid", "uuid"},
		{"codex:uuid", "uuid"},
		{"host~uuid", "uuid"},
		{"host~codex:uuid", "uuid"},
		{"kimi:project-hash:session-uuid", "session-uuid"},
		{"a:b~c", "c"},
		{"a~b:c", "c"},
		{"a:xa:x", "x"},
		{"host~trailing:", ""},
		{"trailing~", ""},
		{":", ""},
		{"wild_%_literal", "wild_%_literal"},
		{"caf\u00e9:th\u00e9", "th\u00e9"},
	} {
		assert.Equal(t, tc.want, db.SessionIDTail(tc.id), "Go tail of %q", tc.id)
		var got string
		require.NoError(t, d.Reader().QueryRow(t.Context(),
			`SELECT `+db.SqliteSessionIDTailExprForTest+` FROM (SELECT ? AS id)`, tc.id,
		).Scan(&got))
		assert.Equal(t, tc.want, got, "SQLite tail of %q", tc.id)
	}
}

func TestFindSessionIDsByRawSuffixSeeksTailIndex(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	rows, err := d.Reader().QueryContext(t.Context(),
		`EXPLAIN QUERY PLAN `+db.RawSuffixLookupSQLForTest, "uuid", 5, "uuid")
	require.NoError(t, err)
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	require.NoError(t, rows.Err())
	assert.Contains(t, plan, "SEARCH sessions USING INDEX idx_sessions_id_tail (<expr>=?)")
}

func TestUpsertSession_DisplayNameUpdateBehavior(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()

	sessionName := "My Chat Title"
	err := d.UpsertSession(ctx, db.Session{
		ID:           "claude-ai:dn-test",
		Project:      "claude.ai",
		Machine:      "local",
		Agent:        "claude-ai",
		SessionName:  &sessionName,
		MessageCount: 1,
	})
	require.NoError(t, err, "UpsertSession insert")

	// Verify session_name is visible via COALESCE in GetSession.
	s, err := d.GetSession(ctx, "claude-ai:dn-test")
	require.NoError(t, err, "GetSession after insert")
	require.NotNil(t, s, "GetSession returned nil after insert")
	require.NotNil(t, s.DisplayName, "DisplayName is nil after insert")
	assert.Equal(t, "My Chat Title", *s.DisplayName, "DisplayName")

	// Re-upsert with a different session_name: should overwrite (agent names
	// are always refreshed on re-parse; only display_name is user-protected).
	newName := "Updated Title"
	err = d.UpsertSession(ctx, db.Session{
		ID:           "claude-ai:dn-test",
		Project:      "claude.ai",
		Machine:      "local",
		Agent:        "claude-ai",
		SessionName:  &newName,
		MessageCount: 2,
	})
	require.NoError(t, err, "UpsertSession update")

	// session_name should be updated on re-upsert.
	s, err = d.GetSession(ctx, "claude-ai:dn-test")
	require.NoError(t, err, "GetSession after re-upsert")
	require.NotNil(t, s, "GetSession returned nil after re-upsert")
	require.NotNil(t, s.DisplayName, "DisplayName is nil after re-upsert")
	assert.Equal(t, "Updated Title", *s.DisplayName,
		"session_name should be updated on re-upsert")
	// Other fields should also update.
	assert.Equal(t, 2, s.MessageCount, "MessageCount")
}

// TestUpsertSessionDoesNotAdvanceDataVersion guards the
// invariant that data_version is never touched by
// UpsertSession -- it must only advance via
// SetSessionDataVersion after a successful message rewrite,
// so a transient write failure cannot leave a session row
// stamped at the current parser version with stale
// messages.
func TestUpsertSessionDoesNotAdvanceDataVersion(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)

	// New session: data_version stays 0 even when the
	// caller passes a non-zero value on the struct.
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID:           "dv-1",
		Project:      "p",
		Machine:      "m",
		Agent:        "claude",
		MessageCount: 1,
		DataVersion:  db.CurrentDataVersion(),
	}), "UpsertSession (insert)")
	assert.Equal(t, 0, d.GetSessionDataVersion(t.Context(), "dv-1"),
		"after insert, data_version")

	// Stamp a current value to simulate a successful write.
	require.NoError(t, d.SetSessionDataVersion(t.Context(),
		"dv-1", db.CurrentDataVersion(),
	), "SetSessionDataVersion")
	assert.Equal(t, db.CurrentDataVersion(), d.GetSessionDataVersion(t.Context(), "dv-1"),
		"after Set, data_version")

	// Re-upserting (e.g. as part of an incremental sync)
	// must NOT clobber the stamped version with the
	// struct's value (here 0), and must NOT replace it
	// with a future "current" value before the rewrite
	// succeeds.
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID:           "dv-1",
		Project:      "p",
		Machine:      "m",
		Agent:        "claude",
		MessageCount: 5,
		DataVersion:  0,
	}), "UpsertSession (update)")
	assert.Equal(t, db.CurrentDataVersion(), d.GetSessionDataVersion(t.Context(), "dv-1"),
		"after re-upsert, data_version (must be preserved across UpsertSession)")
}

func TestSetSessionDataVersionsIsAtomic(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	for _, id := range []string{"source-main", "source-fork"} {
		require.NoError(t, d.UpsertSession(t.Context(), db.Session{
			ID: id, Project: "p", Machine: "m", Agent: "claude",
		}))
		require.NoError(t, d.SetSessionDataVersion(t.Context(), id, 1))
	}

	raw, err := sql.Open("sqlite3", d.Path())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, raw.Close()) })
	_, err = raw.ExecContext(t.Context(), `
		CREATE TRIGGER fail_fork_promotion
		BEFORE UPDATE OF data_version ON sessions
		WHEN NEW.id = 'source-fork' AND NEW.data_version > OLD.data_version
		BEGIN
			SELECT RAISE(FAIL, 'injected fork promotion failure');
		END;
	`)
	require.NoError(t, err)

	err = d.SetSessionDataVersions(
		[]string{"source-main", "source-fork"}, db.CurrentDataVersion(),
	)
	require.ErrorContains(t, err, "injected fork promotion failure")
	assert.Equal(t, 1, d.GetSessionDataVersion(t.Context(), "source-main"),
		"a later member failure must roll back an earlier promotion")
	assert.Equal(t, 1, d.GetSessionDataVersion(t.Context(), "source-fork"))

	_, err = raw.ExecContext(t.Context(), `DROP TRIGGER fail_fork_promotion`)
	require.NoError(t, err)
	require.NoError(t, d.SetSessionDataVersions(
		[]string{"source-main", "source-fork"}, db.CurrentDataVersion(),
	))
	assert.Equal(t, db.CurrentDataVersion(),
		d.GetSessionDataVersion(t.Context(), "source-main"))
	assert.Equal(t, db.CurrentDataVersion(),
		d.GetSessionDataVersion(t.Context(), "source-fork"))
}

func TestSessionTranscriptFidelityRoundTrips(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()
	s := db.Session{
		ID:                 "antigravity-cli:fidelity-rt",
		Agent:              "antigravity-cli",
		TranscriptFidelity: "summary",
	}
	require.NoError(t, d.UpsertSession(ctx, s))

	got, err := d.GetSession(ctx, s.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "summary", got.TranscriptFidelity)
}

func TestUpsertSessionTerminationStatus(t *testing.T) {
	d := coretest.Open(t)
	ctx := t.Context()

	clean := "clean"
	pending := "tool_call_pending"

	tests := []struct {
		name string
		val  *string
	}{
		{name: "null", val: nil},
		{name: "clean", val: &clean},
		{name: "tool_call_pending", val: &pending},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			id := "session_" + tc.name
			s := db.Session{
				ID:                id,
				Project:           "p",
				Machine:           "local",
				Agent:             "claude",
				MessageCount:      1,
				UserMessageCount:  1,
				TerminationStatus: tc.val,
			}
			require.NoError(t, d.UpsertSession(ctx, s), "upsert")

			got, err := d.GetSession(ctx, id)
			require.NoError(t, err, "get")
			require.NotNil(t, got, "session not found")

			if tc.val == nil {
				assert.Nil(t, got.TerminationStatus, "nil mismatch")
			} else {
				require.NotNil(t, got.TerminationStatus, "nil mismatch")
				assert.Equal(t, *tc.val, *got.TerminationStatus, "value mismatch")
			}
		})
	}
}

func TestUpsertSessionNameOwnership(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)

	// Agent name lands on a fresh row via session_name.
	coretest.RequireNoError(t, d.UpsertSession(t.Context(), db.Session{
		ID: "s1", Project: "p", Machine: "local", Agent: "claude",
		SessionName: coretest.Ptr("agent-one"),
	}), "insert agent name")
	got := coretest.GetSessionRow(t, d, "s1")
	require.NotNil(t, got.SessionName)
	assert.Equal(t, "agent-one", *got.SessionName)
	assert.Nil(t, got.DisplayName, "display_name not set by upsert")

	// A newer agent name overwrites session_name.
	coretest.RequireNoError(t, d.UpsertSession(t.Context(), db.Session{
		ID: "s1", Project: "p", Machine: "local", Agent: "claude",
		SessionName: coretest.Ptr("agent-two"),
	}), "update agent name")
	got = coretest.GetSessionRow(t, d, "s1")
	assert.Equal(t, "agent-two", *got.SessionName, "session_name updated on re-upsert")
	assert.Nil(t, got.DisplayName, "display_name still not set by upsert")

	// A manual rename sets display_name.
	coretest.RequireNoError(t, d.RenameSession(t.Context(), "s1", coretest.Ptr("user-name")), "rename")

	// A subsequent agent name must NOT overwrite the user's display_name.
	coretest.RequireNoError(t, d.UpsertSession(t.Context(), db.Session{
		ID: "s1", Project: "p", Machine: "local", Agent: "claude",
		SessionName: coretest.Ptr("agent-three"),
	}), "agent after user")
	got = coretest.GetSessionRow(t, d, "s1")
	assert.Equal(t, "user-name", *got.DisplayName, "user display_name must survive re-parse")
	assert.Equal(t, "agent-three", *got.SessionName, "session_name always updated")
}

// TestGetSessionFullPopulatesSessionName verifies that GetSessionFull
// keeps the raw session_name on the Go struct while DisplayName carries
// the visible name (user rename, else session_name), matching the replica
// GetSessionFull implementations. session_name is a backend-only
// field: it is NOT serialised in JSON responses (json:"-" on
// Session.SessionName). Push paths that need display_name unmerged read
// via ListSessionsModifiedBetween, not GetSessionFull.
func TestGetSessionFullPopulatesSessionName(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()

	// Insert a session with an agent-provided session_name.
	coretest.RequireNoError(t, d.UpsertSession(ctx, db.Session{
		ID:           "s-ns",
		Project:      "p",
		Machine:      "local",
		Agent:        "claude",
		SessionName:  coretest.Ptr("Agent Title"),
		MessageCount: 1,
	}), "upsert agent-named session")

	// GetSessionFull populates Session.SessionName from the DB for internal use.
	s, err := d.GetSessionFull(ctx, "s-ns")
	require.NoError(t, err, "GetSessionFull")
	require.NotNil(t, s, "session not found")
	require.NotNil(t, s.SessionName, "SessionName is nil after GetSessionFull")
	assert.Equal(t, "Agent Title", *s.SessionName, "SessionName round-trips")
	// No user rename yet: DisplayName falls back to session_name.
	require.NotNil(t, s.DisplayName, "DisplayName coalesces to session_name")
	assert.Equal(t, "Agent Title", *s.DisplayName, "visible name before rename")

	// After a manual rename, display_name is set; session_name is unchanged.
	coretest.RequireNoError(t, d.RenameSession(ctx, "s-ns", coretest.Ptr("User Title")), "rename")
	s, err = d.GetSessionFull(ctx, "s-ns")
	require.NoError(t, err, "GetSessionFull after rename")
	require.NotNil(t, s, "session not found after rename")
	require.NotNil(t, s.DisplayName, "DisplayName should be set after rename")
	assert.Equal(t, "User Title", *s.DisplayName, "display_name after rename")
	require.NotNil(t, s.SessionName, "SessionName should still be set after rename")
	assert.Equal(t, "Agent Title", *s.SessionName, "SessionName unchanged after rename")
}

func TestSessionKindAndPromptSourcePersist(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()

	coretest.InsertSession(t, d, "sk-persist", "sk-persist", func(s *db.Session) {
		s.Agent = "claude"
		s.Entrypoint = "sdk-cli"
		s.SessionKind = "bg"
		s.MessageCount = 2
		s.UserMessageCount = 2
	})
	coretest.InsertMessages(t, d,
		db.Message{
			SessionID: "sk-persist", Ordinal: 0, Role: "user",
			Content: "first", PromptSource: "typed",
		},
		db.Message{
			SessionID: "sk-persist", Ordinal: 1, Role: "user",
			Content: "second", PromptSource: "queued",
		},
	)

	session, err := d.GetSession(ctx, "sk-persist")
	require.NoError(t, err)
	assert.Equal(t, "bg", session.SessionKind)
	assert.Equal(t, "sdk-cli", session.Entrypoint)

	msgs, err := d.GetMessages(ctx, "sk-persist", 0, 10, true)
	require.NoError(t, err)
	require.Len(t, msgs, 2)
	assert.Equal(t, "typed", msgs[0].PromptSource)
	assert.Equal(t, "queued", msgs[1].PromptSource)
}

func TestSessionKindAndPromptSourceDefaultEmpty(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()

	// A session/message written without the new fields reads back empty,
	// so historical rows and other agents are unaffected.
	coretest.InsertSession(t, d, "sk-default", "sk-default", func(s *db.Session) {
		s.Agent = "codex"
	})
	coretest.InsertMessages(t, d, db.Message{
		SessionID: "sk-default", Ordinal: 0, Role: "user", Content: "x",
	})

	session, err := d.GetSession(ctx, "sk-default")
	require.NoError(t, err)
	assert.Empty(t, session.SessionKind)

	msgs, err := d.GetMessages(ctx, "sk-default", 0, 10, true)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Empty(t, msgs[0].PromptSource)
}

func TestGetSessionName(t *testing.T) {
	d := coretest.Open(t)
	ctx := t.Context()

	require.NoError(t, d.UpsertSession(ctx, db.Session{
		ID: "null-name", Project: "p", Machine: "local", Agent: "codex",
	}), "upsert session with null name")
	require.NoError(t, d.UpsertSession(ctx, db.Session{
		ID: "stored-name", Project: "p", Machine: "local", Agent: "codex",
		SessionName: coretest.Ptr("Agent Title"),
	}), "upsert session with stored name")

	tests := []struct {
		name      string
		id        string
		wantName  string
		wantFound bool
	}{
		{name: "missing", id: "missing", wantFound: false},
		{name: "null", id: "null-name", wantFound: true},
		{name: "stored", id: "stored-name", wantName: "Agent Title", wantFound: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, found, err := d.GetSessionName(ctx, tt.id)
			require.NoError(t, err)
			assert.Equal(t, tt.wantName, name)
			assert.Equal(t, tt.wantFound, found)
		})
	}
}

func TestRenameSessionSetsAndClears(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	coretest.RequireNoError(t, d.UpsertSession(t.Context(), db.Session{
		ID: "s1", Project: "p", Machine: "local", Agent: "claude",
		SessionName: coretest.Ptr("Agent Name"),
	}), "upsert")

	coretest.RequireNoError(t, d.RenameSession(t.Context(), "s1", coretest.Ptr("User Name")), "rename")
	got := coretest.GetSessionRow(t, d, "s1")
	require.NotNil(t, got.DisplayName, "display_name set after rename")
	assert.Equal(t, "User Name", *got.DisplayName)
	// session_name is unchanged by RenameSession.
	require.NotNil(t, got.SessionName, "session_name not cleared by rename")
	assert.Equal(t, "Agent Name", *got.SessionName)

	coretest.RequireNoError(t, d.RenameSession(t.Context(), "s1", nil), "clear")
	got = coretest.GetSessionRow(t, d, "s1")
	assert.Nil(t, got.DisplayName, "display_name cleared")
	// session_name persists after clearing the user rename.
	require.NotNil(t, got.SessionName, "session_name persists")
	assert.Equal(t, "Agent Name", *got.SessionName)
}

func TestSessionNameCOALESCEInGetSession(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	ctx := t.Context()

	// Session with only session_name — GetSession should return it via COALESCE.
	coretest.RequireNoError(t, d.UpsertSession(ctx, db.Session{
		ID: "s1", Project: "p", Machine: "local", Agent: "claude",
		SessionName: coretest.Ptr("Agent Title"), MessageCount: 1,
	}), "upsert with session_name")
	s, err := d.GetSession(ctx, "s1")
	require.NoError(t, err)
	require.NotNil(t, s.DisplayName)
	assert.Equal(t, "Agent Title", *s.DisplayName, "COALESCE returns session_name when no user rename")

	// User renames — display_name wins.
	coretest.RequireNoError(t, d.RenameSession(ctx, "s1", coretest.Ptr("User Title")), "rename")
	s, err = d.GetSession(ctx, "s1")
	require.NoError(t, err)
	require.NotNil(t, s.DisplayName)
	assert.Equal(t, "User Title", *s.DisplayName, "display_name wins over session_name")

	// Clear rename — session_name visible again.
	coretest.RequireNoError(t, d.RenameSession(ctx, "s1", nil), "clear rename")
	s, err = d.GetSession(ctx, "s1")
	require.NoError(t, err)
	require.NotNil(t, s.DisplayName)
	assert.Equal(t, "Agent Title", *s.DisplayName, "session_name restored after clearing rename")
}
