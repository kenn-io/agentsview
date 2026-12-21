//go:build pgtest

package postgres

import (
	"database/sql"
	"encoding/base64"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/rawderive"
	"testing"
	"time"
)

func TestDiscardedPromptClearsGroupLabelOnUpsert(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t, "tenant-group-label")
	sess := db.Session{
		ID: "group-label-discard", Machine: "device-a", Agent: "hermes", Project: "scheduled",
		CreatedAt: "2026-01-01T00:00:00Z", GroupKey: "job-a", SessionName: new("Private job title · Jan 01 00:00"), StartedAt: new("2026-01-01T00:00:00Z"),
	}
	options := pgSessionWriteOptions{Machine: "device-a", SkipAliases: true}
	write := func() {
		tx, err := f.runtime.BeginTx(t.Context(), nil)
		require.NoError(t, err)
		defer tx.Rollback()
		require.NoError(t, writePGSession(t.Context(), tx, sess, "", nil, options))
		require.NoError(t, tx.Commit())
	}
	read := func(wantLabel sql.NullString) {
		var key string
		var label sql.NullString
		require.NoError(t, f.runtime.QueryRowContext(t.Context(), `SELECT group_key, session_name FROM sessions WHERE id=$1`, sess.ID).Scan(&key, &label))
		assert.Equal(t, "job-a", key)
		assert.Equal(t, wantLabel, label)
	}
	write()
	read(sql.NullString{String: "Private job title · Jan 01 00:00", Valid: true})
	options.UsageOnly = true
	write()
	read(sql.NullString{})
	store, err := NewHostedStore(t.Context(), f.dsn, f.schema, f.tenant, false)
	require.NoError(t, err)
	defer store.Close()
	stored, err := store.physical.GetSession(t.Context(), sess.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "job-a", stored.GroupKey)
	assert.Nil(t, stored.SessionName)
	sess.SessionName = new("stale title · Jan 01 00:00")
	_, err = f.runtime.ExecContext(t.Context(), `UPDATE sessions SET session_name='stale title · Jan 01 00:00' WHERE id=$1`, sess.ID)
	require.NoError(t, err)
	write()
	read(sql.NullString{})
	_, err = f.runtime.ExecContext(t.Context(), `INSERT INTO usage_events(session_id, source, model, input_tokens, output_tokens, occurred_at) VALUES ($1, 'session', 'gpt-5.4', 10, 2, '2026-01-01T00:00:00Z')`, sess.ID)
	require.NoError(t, err)
	rows, err := store.physical.GetTopSessionsByCost(t.Context(), db.UsageFilter{TopSessionsByGroup: true}, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Empty(t, rows[0].GroupLabel)
	assert.Equal(t, "job-a", rows[0].DisplayName)
}

// A physical Store passed through the hosted constructor cannot resolve the
// provider alias and leaks storage identities in its list and transcript.
func TestHostedPublicReadBoundary(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	m, _ := f.accept(t, "device-a", "capture-a", "")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, projectionOutcome("public transcript")))
	raw, err := f.sink.Resolve(t.Context(), "codex:portable")
	require.NoError(t, err)
	store, err := NewHostedStore(t.Context(), f.dsn, f.schema, f.tenant, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	session, err := store.GetSession(t.Context(), "codex:portable")
	require.NoError(t, err)
	require.NotNil(t, session)
	assert.Equal(t, "codex:portable", session.ID)
	messages, err := store.GetAllMessages(t.Context(), session.ID)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, "public transcript", messages[0].Content)
	assert.Equal(t, "codex:portable", messages[0].SessionID)
	require.Len(t, messages[1].ToolCalls, 1)
	assert.Equal(t, "codex:portable", messages[1].ToolCalls[0].SessionID)
	hidden, err := store.GetSession(t.Context(), raw.SessionID)
	require.NoError(t, err)
	assert.Nil(t, hidden)
	page, err := store.ListSessions(t.Context(), db.SessionFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	assert.Equal(t, "codex:portable", page.Sessions[0].ID)
	selected, err := store.ListSessions(t.Context(), db.SessionFilter{IDs: []string{"codex:portable", "missing"}})
	require.NoError(t, err)
	require.Len(t, selected.Sessions, 1)
	assert.Equal(t, "codex:portable", selected.Sessions[0].ID)
	unknown, err := store.ListSessions(t.Context(), db.SessionFilter{IDs: []string{"missing"}})
	require.NoError(t, err)
	assert.Empty(t, unknown.Sessions)
	hiddenPage, err := store.ListSessions(t.Context(), db.SessionFilter{IDs: []string{raw.SessionID}})
	require.NoError(t, err)
	assert.Empty(t, hiddenPage.Sessions)
	search, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "public transcript", SessionID: "codex:portable", IncludeOneShot: true,
	})
	require.NoError(t, err)
	require.Len(t, search.Matches, 1)
	assert.Equal(t, "codex:portable", search.Matches[0].SessionID)
	search, err = store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "public transcript", SessionID: "missing", IncludeOneShot: true,
	})
	require.NoError(t, err)
	assert.Empty(t, search.Matches)
}

// The last completed call can fall outside the listed calls, so its session
// needs the same public alias as the latest attempt and the listed calls.
func TestHostedRecentFileActivityMapsLastCompletedSession(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	m, _ := f.accept(t, "device-a", "capture-a", "")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, projectionOutcome("public transcript")))
	raw, err := f.sink.Resolve(t.Context(), "codex:portable")
	require.NoError(t, err)
	for _, q := range []string{
		`UPDATE tool_calls SET tool_name = 'Edit', category = 'Edit', file_path = 'ticket.txt' WHERE session_id = $1`,
		`INSERT INTO tool_calls (session_id, message_ordinal, call_index, tool_name, category, tool_use_id, file_path) VALUES ($1, 1, 1, 'Edit', 'Edit', 'call-2', 'ticket.txt')`,
		`INSERT INTO tool_result_events (session_id, tool_call_message_ordinal, call_index, tool_use_id, source, status, content) VALUES ($1, 1, 0, 'call-1', 'tool_result', 'completed', ''), ($1, 1, 1, 'call-2', 'tool_result', 'errored', '')`,
	} {
		_, err := f.runtime.ExecContext(t.Context(), q, raw.SessionID)
		require.NoError(t, err)
	}
	store, err := NewHostedStore(t.Context(), f.dsn, f.schema, f.tenant, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, store.Close()) })
	res, err := store.RecentFileActivity(t.Context(), db.RecentFileActivityParams{MaxCallsPerFile: 1})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	file := res.Files[0]
	assert.Equal(t, "errored", file.LastOutcome)
	assert.Equal(t, "codex:portable", file.LastSessionID)
	assert.Equal(t, "codex:portable", file.LastCompletedSessionID)
	require.Len(t, file.Calls, 1)
	assert.Equal(t, "codex:portable", file.Calls[0].SessionID)
}

func TestHostedTrashedExactLegacyIDDoesNotResolveLiveAlias(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	m, _ := f.accept(t, "device-a", "capture-a", "")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, projectionOutcome("live transcript")))
	_, err := f.runtime.ExecContext(t.Context(), `INSERT INTO sessions(id,project,machine,agent,deleted_at) VALUES('portable','legacy','archive','codex','2026-01-01T00:00:00Z')`)
	require.NoError(t, err)
	h, err := NewHostedStore(t.Context(), f.dsn, f.schema, f.tenant, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.Close()) })
	ids, err := h.FindSessionIDsByRawSuffix(t.Context(), "codex:portable", 5)
	require.NoError(t, err)
	assert.Equal(t, []string{"codex:portable"}, ids)
	ids, err = h.FindSessionIDsByRawSuffix(t.Context(), "portable", 5)
	require.ErrorIs(t, err, db.ErrSessionTrashed)
	assert.Empty(t, ids)
}

func TestHostedPublicConflictCurationAndCursor(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	a, accepted := f.accept(t, "device-a", "capture-a", "")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, a), a, projectionOutcome("first transcript")))
	h, err := NewHostedStore(t.Context(), f.dsn, f.schema, f.tenant, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.Close()) })
	h.SetCursorSecret([]byte("synthetic test cursor secret"))
	_, err = h.PinMessage(t.Context(), "codex:portable", 0, nil)
	require.NoError(t, err)
	require.NoError(t, h.RenameSession(t.Context(), "codex:portable", new("Saved title")))
	_, err = h.StarSession(t.Context(), "codex:portable")
	require.NoError(t, err)
	b, _ := f.accept(t, "device-b", "capture-b", "")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, b), b, projectionOutcome("second transcript")))
	_, err = h.GetSession(t.Context(), "codex:portable")
	var conflict *db.SessionIdentityError
	require.ErrorAs(t, err, &conflict)
	require.Len(t, conflict.Variants, 2)
	_, err = h.ListSessions(t.Context(), db.SessionFilter{IDs: []string{"codex:portable"}})
	require.ErrorAs(t, err, &conflict)
	variantPage, err := h.ListSessions(t.Context(), db.SessionFilter{IDs: conflict.Variants, Limit: 10})
	require.NoError(t, err)
	require.Len(t, variantPage.Sessions, 2)
	page, err := h.ListSessions(t.Context(), db.SessionFilter{Limit: 1})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 1)
	require.NotEmpty(t, page.NextCursor)
	assert.Equal(t, "Saved title", *page.Sessions[0].DisplayName)
	decoded, err := base64.RawURLEncoding.DecodeString(page.NextCursor)
	require.NoError(t, err)
	assert.NotContains(t, string(decoded), "raw-row-")
	next, err := h.ListSessions(t.Context(), db.SessionFilter{Limit: 1, Cursor: page.NextCursor})
	require.NoError(t, err)
	require.Len(t, next.Sessions, 1)
	assert.NotEqual(t, page.Sessions[0].ID, next.Sessions[0].ID)
	_, err = h.ListSessions(t.Context(), db.SessionFilter{Cursor: h.physical.EncodeCursor(db.SessionCursor{ID: "raw-row-forged"})})
	assert.ErrorIs(t, err, ErrHostedCursor)
	search, err := h.SearchContent(t.Context(), db.ContentSearchFilter{Pattern: "transcript", ExcludeSessionIDs: []string{"codex:portable"}, IncludeOneShot: true})
	require.NoError(t, err)
	assert.Empty(t, search.Matches)
	changed, _ := f.accept(t, "device-a", "capture-next", accepted.Receipt)
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, changed), changed, projectionOutcome("second transcript")))
	_, err = h.ListSessions(t.Context(), db.SessionFilter{Cursor: page.NextCursor})
	assert.ErrorIs(t, err, ErrHostedCursor)
	pins, err := h.ListPinnedMessages(t.Context(), "codex:portable", "")
	require.NoError(t, err)
	require.Len(t, pins, 1)
	assert.True(t, pins[0].Unresolved)
	require.NotEmpty(t, pins[0].MessageKey)
	allPins, e := h.ListPinnedMessages(t.Context(), "", "")
	require.NoError(t, e)
	require.Len(t, allPins, 1)
	assert.True(t, allPins[0].Unresolved)
	assert.Equal(t, pins[0].MessageKey, allPins[0].MessageKey)
	require.NotNil(t, allPins[0].SessionProject)
	assert.Equal(t, "synthetic", *allPins[0].SessionProject)
	require.NoError(t, h.RemovePinReference(t.Context(), "codex:portable", pins[0].MessageKey))
	pins, err = h.ListPinnedMessages(t.Context(), "codex:portable", "")
	require.NoError(t, err)
	assert.Empty(t, pins)
}

func TestHostedSharedChildTraversesBothParentVariants(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	outcome := func(parentText string) rawderive.ParsedManifest {
		p := projectionOutcome(parentText)
		child := projectionOutcome("shared child").Outcome.Results[0]
		child.Result.Session.ID = "codex:child"
		child.Result.Session.SourceSessionID = "child"
		child.Result.Session.ParentSessionID = "codex:portable"
		child.Result.Session.RelationshipType = "subagent"
		child.Result.Session.EndedAt = child.Result.Session.StartedAt.Add(7 * time.Second)
		p.Outcome.Results[0].Result.Messages[1].ToolCalls[0].SubagentSessionID = "codex:child"
		p.Outcome.Results[0].Result.Messages[1].HasToolUse = true
		p.Outcome.Results = append(p.Outcome.Results, child)
		return p
	}
	a, _ := f.accept(t, "device-a", "capture-a", "")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, a), a, outcome("parent one")))
	b, acceptedB := f.accept(t, "device-b", "capture-b", "")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, b), b, outcome("parent two")))
	h, err := NewHostedStore(t.Context(), f.dsn, f.schema, f.tenant, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.Close()) })
	_, err = h.GetSession(t.Context(), "codex:portable")
	var conflict *db.SessionIdentityError
	require.ErrorAs(t, err, &conflict)
	child, err := h.GetSession(t.Context(), "codex:child")
	require.NoError(t, err)
	require.NotNil(t, child)
	assert.Nil(t, child.ParentSessionID)
	assert.Equal(t, conflict.Variants, child.ParentSessionIDs)
	sidebar, err := h.GetSidebarSessionIndex(t.Context(), db.SessionFilter{Limit: 1})
	require.NoError(t, err)
	assert.Equal(t, 2, sidebar.Total)
	require.Len(t, sidebar.Sessions, 2)
	require.NotEmpty(t, sidebar.NextCursor)
	second, err := h.GetSidebarSessionIndex(t.Context(), db.SessionFilter{Limit: 1, Cursor: sidebar.NextCursor})
	require.NoError(t, err)
	require.Len(t, second.Sessions, 2)
	for _, parent := range conflict.Variants {
		children, e := h.GetChildSessions(t.Context(), parent)
		require.NoError(t, e)
		require.Len(t, children, 1)
		assert.Equal(t, "codex:child", children[0].ID)
		require.NotNil(t, children[0].ParentSessionID)
		assert.Equal(t, parent, *children[0].ParentSessionID)
		messages, e := h.GetAllMessages(t.Context(), parent)
		require.NoError(t, e)
		require.Len(t, messages, 2)
		require.Len(t, messages[1].ToolCalls, 1)
		assert.Equal(t, "codex:child", messages[1].ToolCalls[0].SubagentSessionID)
		timing, e := h.GetSessionTiming(t.Context(), parent)
		require.NoError(t, e)
		require.NotNil(t, timing)
		require.NotNil(t, timing.SlowestCall)
		require.NotNil(t, timing.SlowestCall.DurationMs)
		assert.Equal(t, int64(7000), *timing.SlowestCall.DurationMs)
	}
	batched, err := h.GetChildSessionsForUsage(t.Context(), append(append([]string(nil), conflict.Variants...), "codex:missing"))
	require.NoError(t, err)
	for _, parent := range conflict.Variants {
		require.Len(t, batched[parent], 1)
		assert.Equal(t, "codex:child", batched[parent][0].ID)
		assert.Equal(t, parent, batched[parent][0].ParentSessionID)
	}
	assert.Empty(t, batched["codex:missing"])
	removed, _ := f.accept(t, "device-b", "capture-without-parent", acceptedB.Receipt)
	withoutParent := outcome("parent two")
	withoutParent.Outcome.Results = withoutParent.Outcome.Results[1:]
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, removed), removed, withoutParent))
	child, err = h.GetSession(t.Context(), "codex:child")
	require.NoError(t, err)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "codex:portable", *child.ParentSessionID)
	assert.Empty(t, child.ParentSessionIDs)
	sidebar, err = h.GetSidebarSessionIndex(t.Context(), db.SessionFilter{Limit: 10})
	require.NoError(t, err)
	assert.Equal(t, 1, sidebar.Total)
	require.Len(t, sidebar.Sessions, 2)

}

func TestHostedTreeMarkerTracksChildContent(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	outcome := projectionOutcome("parent")
	child := projectionOutcome("child").Outcome.Results[0]
	child.Result.Session.ID = "codex:child"
	child.Result.Session.SourceSessionID = "child"
	child.Result.Session.ParentSessionID = "codex:portable"
	child.Result.Session.RelationshipType = "subagent"
	outcome.Outcome.Results = append(outcome.Outcome.Results, child)
	manifest, _ := f.accept(t, "device-a", "capture-a", "")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, manifest), manifest, outcome))
	h, err := NewHostedStore(t.Context(), f.dsn, f.schema, f.tenant, false)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, h.Close()) })
	parent, err := f.sink.Resolve(t.Context(), "codex:portable")
	require.NoError(t, err)
	children, err := h.physical.GetChildSessions(t.Context(), parent.SessionID)
	require.NoError(t, err)
	entries := make([]db.SessionTreeEntry, 0, len(children)+1)
	ids := []string{parent.SessionID}
	for _, child := range children {
		ids = append(ids, child.ID)
	}
	for _, id := range ids {
		count, version, ok := h.physical.GetSessionVersion(t.Context(), id)
		require.True(t, ok)
		entries = append(entries, db.SessionTreeEntry{ID: id, Count: count, Version: version})
	}
	want, err := db.SessionTreeMarker(entries)
	require.NoError(t, err)
	physicalMarker, err := h.physical.GetSessionTreeMarker(t.Context(), parent.SessionID)
	require.NoError(t, err)
	assert.Equal(t, want, physicalMarker.Marker)
	assert.Equal(t, entries[0].Count, physicalMarker.ParentCount)
	assert.Equal(t, entries[0].Version, physicalMarker.ParentVersion)
	before, err := h.GetSessionTreeMarker(t.Context(), "codex:portable")
	require.NoError(t, err)
	_, err = f.runtime.ExecContext(t.Context(), `UPDATE raw_corpus_state SET identity_revision=identity_revision+1 WHERE singleton=1`)
	require.NoError(t, err)
	same, err := h.GetSessionTreeMarker(t.Context(), "codex:portable")
	require.NoError(t, err)
	assert.Equal(t, before, same)
	identity, err := f.sink.Resolve(t.Context(), "codex:child")
	require.NoError(t, err)
	_, err = f.runtime.ExecContext(t.Context(), `UPDATE sessions SET raw_content_revision='changed' WHERE id=$1`, identity.SessionID)
	require.NoError(t, err)
	after, err := h.GetSessionTreeMarker(t.Context(), "codex:portable")
	require.NoError(t, err)
	assert.NotEqual(t, before, after)
}

func TestHostedReadKeepsOneIdentitySnapshot(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	m, accepted := f.accept(t, "device-a", "capture-a", "")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, projectionOutcome("before")))
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	reads := 0
	value, err := hostedRead(t.Context(), h, func(h *HostedStore, _ hostedRevision) (string, error) {
		reads++
		target, e := h.resolve(t.Context(), "codex:portable")
		if e != nil {
			return "", e
		}
		messages, e := h.physical.GetAllMessages(t.Context(), target.SessionID)
		if e != nil {
			return "", e
		}
		if reads == 1 {
			next, _ := f.accept(t, "device-a", "capture-b", accepted.Receipt)
			require.NoError(t, f.sink.Project(t.Context(), f.lease(t, next), next, projectionOutcome("after")))
		}
		return messages[0].Content, nil
	})
	require.NoError(t, err)
	assert.Equal(t, "before", value)
	assert.Equal(t, 1, reads)
	t.Run("corpus", func(t *testing.T) {
		reads = 0
		before, err := h.revision(t.Context())
		require.NoError(t, err)
		got, err := hostedRead(t.Context(), h, func(h *HostedStore, rev hostedRevision) (hostedRevision, error) {
			reads++
			if reads == 1 {
				_, err := f.runtime.ExecContext(t.Context(), `UPDATE raw_corpus_state SET corpus_revision=corpus_revision+1 WHERE singleton=1`)
				require.NoError(t, err)
			}
			return rev, nil
		})
		require.NoError(t, err)
		assert.Equal(t, before, got)
		assert.Equal(t, 1, reads)
	})
	_, err = f.runtime.ExecContext(t.Context(), `INSERT INTO sessions(id,project,machine,agent) VALUES('revision-probe','synthetic','archive','codex')`)
	require.NoError(t, err)
	before, err := h.revision(t.Context())
	require.NoError(t, err)
	reads = 0
	_, err = hostedRead(t.Context(), h, func(h *HostedStore, _ hostedRevision) (string, error) {
		reads++
		_, err := f.runtime.ExecContext(t.Context(), `UPDATE sessions SET display_name='still changing' WHERE id='revision-probe'`)
		require.NoError(t, err)
		return "", sql.ErrNoRows
	})
	assert.ErrorIs(t, err, sql.ErrNoRows)
	assert.Equal(t, 1, reads)
	after, err := h.revision(t.Context())
	require.NoError(t, err)
	assert.Equal(t, before.Identity, after.Identity)
	assert.Equal(t, before.Selection, after.Selection)
	assert.Equal(t, before.Corpus+1, after.Corpus)
	_, err = f.runtime.ExecContext(t.Context(), `DELETE FROM sessions WHERE id='revision-probe'`)
	require.NoError(t, err)
	// A legacy collision changes public identity while preserving both variants.
	before, err = h.revision(t.Context())
	require.NoError(t, err)
	_, err = f.runtime.ExecContext(t.Context(), `INSERT INTO sessions(id,project,machine,agent,message_count,user_message_count) VALUES('codex:portable','legacy','archive','codex',2,1)`)
	require.NoError(t, err)
	after, err = h.revision(t.Context())
	require.NoError(t, err)
	assert.Greater(t, after.Identity, before.Identity)
	_, err = h.GetSession(t.Context(), "codex:portable")
	var conflict *db.SessionIdentityError
	require.ErrorAs(t, err, &conflict)
	require.Len(t, conflict.Variants, 2)
	page, err := h.ListSessions(t.Context(), db.SessionFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, page.Sessions, 2)
	for _, s := range page.Sessions {
		assert.NotEqual(t, "codex:portable", s.ID)
		full, e := h.GetSessionFull(t.Context(), s.ID)
		require.NoError(t, e)
		require.NotNil(t, full)
		assert.Equal(t, s.ID, full.ID)
	}
	_, err = f.runtime.ExecContext(t.Context(), `UPDATE sessions SET display_name='archive title' WHERE id='codex:portable'`)
	require.NoError(t, err)
	content, err := h.revision(t.Context())
	require.NoError(t, err)
	assert.Equal(t, after.Identity, content.Identity)
	assert.Greater(t, content.Corpus, after.Corpus)
}

func TestHostedActivityUntitledSession(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t, "tenant-activity")
	ctx := t.Context()
	_, err := f.runtime.ExecContext(ctx, `INSERT INTO raw_session_groups(group_id,provider,logical_key,base_alias)
		VALUES('fixture-group','codex','portable','codex:portable')`)
	require.NoError(t, err)
	_, err = f.runtime.ExecContext(ctx, `INSERT INTO sessions(id,project,machine,agent,raw_group_id,provenance_kind,message_count,started_at)
		VALUES('raw-internal','orbit','device','codex','fixture-group','raw',2,'2026-01-01T12:00:00Z')`)
	require.NoError(t, err)
	h, err := newHostedAdapter(ctx, f.runtime, f.tenant)
	require.NoError(t, err)
	query, err := activity.ResolveQuery(activity.QueryInput{Date: "2026-01-01", Preset: "day", Timezone: "UTC"},
		time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	artifacts, err := h.BuildActivityReportArtifacts(ctx, db.AnalyticsFilter{}, query, nil)
	require.NoError(t, err)
	require.Len(t, artifacts.Sessions, 1)
	assert.Equal(t, "codex:portable", artifacts.Sessions[0].SessionID)
	assert.Empty(t, artifacts.Sessions[0].Title)
}

func TestHostedUsageAndActivityReferences(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	m, _ := f.accept(t, "device-a", "capture-a", "")
	p := projectionOutcome("usage transcript")
	r := &p.Outcome.Results[0].Result
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	r.Session.EndedAt = start.Add(time.Minute)
	r.Messages[0].Timestamp = start
	r.Messages[1].Timestamp = start.Add(time.Minute)
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, p))
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	rows, err := h.GetSessionUsageRows(t.Context(), []string{"codex:portable"})
	require.NoError(t, err)
	require.NotNil(t, rows)
	require.Len(t, rows.Rows, 1)
	assert.Equal(t, "codex:portable", rows.Rows[0].SessionID)
	assert.Equal(t, "codex:portable", rows.Rows[0].SourceSessionID)
	assert.Equal(t, 11, rows.Rows[0].InputTokens)
	assert.Equal(t, 7, rows.Rows[0].OutputTokens)
	assert.Equal(t, map[string]int{"codex:portable": 7}, rows.RawOutputTokensBySession)
	usage, err := h.GetSessionUsage(t.Context(), "codex:portable", true)
	require.NoError(t, err)
	require.NotNil(t, usage)
	assert.Equal(t, "codex:portable", usage.SessionID)
	require.Len(t, usage.Breakdown, 1)
	assert.Equal(t, 11, usage.Breakdown[0].InputTokens)
	assert.Equal(t, 7, usage.Breakdown[0].OutputTokens)
	query, err := activity.ResolveQuery(activity.QueryInput{Date: "2026-01-01", Preset: "day", Timezone: "UTC"}, start.Add(48*time.Hour))
	require.NoError(t, err)
	artifacts, err := h.BuildActivityReportArtifacts(t.Context(), db.AnalyticsFilter{}, query, nil)
	require.NoError(t, err)
	require.Len(t, artifacts.Sessions, 1)
	assert.Equal(t, "codex:portable", artifacts.Sessions[0].SessionID)
	assert.Contains(t, artifacts.Membership, "codex:portable")
	for _, interval := range artifacts.Report.Intervals {
		assert.Equal(t, "codex:portable", interval.SessionID)
	}
}

func TestHostedCurationGuardChecksCollisionInsideTransaction(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	m, _ := f.accept(t, "device-a", "capture-a", "")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, projectionOutcome("raw transcript")))
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	_, err = f.runtime.ExecContext(t.Context(), `INSERT INTO sessions(id,project,machine,agent) VALUES('codex:portable','legacy','archive','codex')`)
	require.NoError(t, err)
	// This bypasses the adapter's optimistic preflight deliberately: the core
	// write's configured public guard must still reject the colliding base.
	err = h.core.SetCuration(t.Context(), "codex:portable", "starred", true)
	var conflict *db.SessionIdentityError
	require.ErrorAs(t, err, &conflict)
	require.Len(t, conflict.Variants, 2)
	stars, err := h.ListStarredSessionIDs(t.Context())
	require.NoError(t, err)
	assert.Empty(t, stars)
}

func TestHostedBulkCurationResolvesEntireBatchBeforeWriting(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	m, _ := f.accept(t, "device-a", "capture-a", "")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, projectionOutcome("visible")))
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	var gone *db.SessionIdentityError
	err = h.BulkStarSessions(t.Context(), []string{"codex:portable", "missing"})
	require.ErrorAs(t, err, &gone)
	stars, err := h.ListStarredSessionIDs(t.Context())
	require.NoError(t, err)
	assert.Empty(t, stars)
	count, err := h.SoftDeleteSessions(t.Context(), []string{"codex:portable", "missing"})
	require.ErrorAs(t, err, &gone)
	assert.Zero(t, count)
	session, err := h.GetSession(t.Context(), "codex:portable")
	require.NoError(t, err)
	require.NotNil(t, session)
}

func TestHostedConstructorRejectsMissingRevisionProtection(t *testing.T) {
	t.Parallel()
	f := newHostedFixture(t, "tenant-projection")
	_, err := f.admin.ExecContext(t.Context(), `DROP TRIGGER hosted_legacy_revision ON sessions`)
	require.NoError(t, err)
	_, err = NewHostedStore(t.Context(), f.dsn, f.schema, f.tenant, false)
	require.ErrorContains(t, err, "owner must reprovision")
}

func TestHostedConstructorRejectsWeakenedRevisionProtection(t *testing.T) {
	t.Parallel()
	for _, alteration := range []string{
		`DROP TRIGGER hosted_legacy_revision ON sessions; CREATE TRIGGER hosted_legacy_revision AFTER INSERT OR UPDATE OR DELETE ON sessions FOR EACH ROW WHEN (false) EXECUTE FUNCTION hosted_legacy_revision()`,
		`CREATE FUNCTION noop_revision() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$; DROP TRIGGER hosted_legacy_revision ON sessions; CREATE TRIGGER hosted_legacy_revision AFTER INSERT OR UPDATE OR DELETE ON sessions FOR EACH ROW EXECUTE FUNCTION noop_revision()`,
		`CREATE OR REPLACE FUNCTION hosted_legacy_revision() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$`,
	} {
		t.Run(alteration[:min(35, len(alteration))], func(t *testing.T) {
			f := newHostedFixture(t, "tenant-projection")
			_, err := f.admin.ExecContext(t.Context(), alteration)
			require.NoError(t, err)
			_, err = NewHostedStore(t.Context(), f.dsn, f.schema, f.tenant, false)
			require.ErrorContains(t, err, "owner must reprovision")
		})
	}
}

func TestHostedUnresolvedPinRetainsCreationTime(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	m, accepted := f.accept(t, "device-a", "pin-time-a", "")
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, m), m, projectionOutcome("original pinned message")))
	h, err := newHostedAdapter(t.Context(), f.runtime, f.tenant)
	require.NoError(t, err)
	_, err = h.PinMessage(t.Context(), "codex:portable", 0, new("retained note"))
	require.NoError(t, err)
	before, err := h.ListPinnedMessages(t.Context(), "codex:portable", "")
	require.NoError(t, err)
	require.Len(t, before, 1)
	next, _ := f.accept(t, "device-a", "pin-time-b", accepted.Receipt)
	require.NoError(t, f.sink.Project(t.Context(), f.lease(t, next), next, projectionOutcome("replacement at same ordinal")))
	after, err := h.ListPinnedMessages(t.Context(), "", "")
	require.NoError(t, err)
	require.Len(t, after, 1)
	assert.True(t, after[0].Unresolved)
	assert.Equal(t, before[0].CreatedAt, after[0].CreatedAt)
	assert.NotEmpty(t, after[0].CreatedAt)
}

func TestHostedTrendsKeptPublication(t *testing.T) {
	t.Parallel()
	f := newProjectionFixture(t)
	ctx := t.Context()
	m, accepted := f.accept(t, "device-a", "capture-a", "")
	require.NoError(t, f.sink.Project(ctx, f.lease(t, m), m, projectionOutcome("alpha")))
	h, err := newHostedAdapter(ctx, f.runtime, f.tenant)
	require.NoError(t, err)
	counter := &analyticsReadCounter{storeExecutor: h.physical.pg}
	h.physical.pg = counter
	filter := db.AnalyticsFilter{From: "2026-01-01", To: "2026-01-02", Timezone: "UTC"}
	terms := []db.TrendTermInput{{Term: "alpha", Variants: []string{"alpha"}, Matchers: []string{"alpha"}}}
	read := func(f db.AnalyticsFilter) db.TrendsTermsResponse {
		result, err := h.GetTrendsTerms(ctx, f, terms, "day")
		require.NoError(t, err)
		return result
	}
	first := read(filter)
	require.Equal(t, 1, first.Series[0].Total)
	count := counter.count()
	require.Equal(t, first, read(filter))
	require.Equal(t, count, counter.count())
	next, _ := f.accept(t, "device-a", "capture-b", accepted.Receipt)
	require.NoError(t, f.sink.Project(ctx, f.lease(t, next), next, projectionOutcome("bravo")))
	require.Zero(t, read(filter).Series[0].Total)

	local := testDB(t)
	session := db.Session{ID: "legacy-session", Project: "legacy", Machine: "device-b", Agent: "claude", StartedAt: new("2026-01-01T01:00:00Z"), MessageCount: 1}
	messages := []db.Message{{SessionID: session.ID, Ordinal: 0, Role: "user", Content: "alpha", ContentLength: 5, Timestamp: "2026-01-01T01:00:00Z"}}
	_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: session, Messages: messages, DataVersion: 1, ReplaceMessages: true}})
	require.NoError(t, err)
	syncer := &Sync{pg: f.runtime, local: local, machine: "device-b", schema: f.schema, schemaDone: true}
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	legacy := filter
	legacy.Project = "legacy"
	require.Equal(t, 1, read(legacy).Series[0].Total)

	session.Project = "other"
	_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: session, Messages: messages, DataVersion: 1, ReplaceMessages: false}})
	require.NoError(t, err)
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	require.Zero(t, read(legacy).Series[0].Total)
}
