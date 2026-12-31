//go:build chtest

package clickhouse

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/clickhouse/chtest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/annotationdb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/readbase"
	"go.kenn.io/agentsview/internal/readbase/readbasetest"
)

func TestReadStatusHonorsProjectFilters(t *testing.T) {
	t.Parallel()
	_, syncer, local := newPushedStore(t)
	ctx := t.Context()
	archiveID, err := local.GetArchiveID(ctx)
	require.NoError(t, err)

	all, err := ReadStatus(ctx, syncer.target, fixtureMachine, archiveID, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, 3, all.Sessions)
	assert.Equal(t, 4, all.Messages)

	alpha, err := ReadStatus(ctx, syncer.target, fixtureMachine, archiveID, []string{"alpha"}, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, alpha.Sessions, "alpha root and its child")
	assert.Equal(t, 3, alpha.Messages)

	notAlpha, err := ReadStatus(ctx, syncer.target, fixtureMachine, archiveID, nil, []string{"alpha"})
	require.NoError(t, err)
	assert.Equal(t, 1, notAlpha.Sessions)
	assert.Equal(t, 1, notAlpha.Messages)
}

func TestStoreSessionsMessagesAndSearch(t *testing.T) {
	t.Parallel()
	store := newClonedReadStore(t)
	ctx := t.Context()

	t.Run("list_sessions_default_sort_and_cursor", func(t *testing.T) {
		page, err := store.ListSessions(ctx, db.SessionFilter{Limit: 1})
		require.NoError(t, err)
		assert.Equal(t, 2, page.Total)
		require.Len(t, page.Sessions, 1)
		assert.Equal(t, fixtureBetaID, page.Sessions[0].ID)
		require.NotEmpty(t, page.NextCursor)

		next, err := store.ListSessions(ctx, db.SessionFilter{
			Limit: 1, Cursor: page.NextCursor,
		})
		require.NoError(t, err)
		require.Len(t, next.Sessions, 1)
		assert.Equal(t, fixtureAlphaID, next.Sessions[0].ID)
		assert.Equal(t, 2, next.Total)
	})

	t.Run("stats_counts_orphans_without_parented_continuation", func(t *testing.T) {
		store, syncer, local := newPushedStore(t)
		orphanID := "ch-orphan-child"
		orphan := fixtureSession(orphanID, "alpha", "orphan first", "2026-01-10T00:06:00.000Z", 1)
		orphan.RelationshipType = "subagent"
		orphan.ParentSessionID = nil
		_, err := local.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
			Session: orphan,
			Messages: []db.Message{
				fixtureMessage(orphanID, 0, "user", "orphan first", "2026-01-10T00:06:00.000Z"),
			},
			DataVersion:     1,
			ReplaceMessages: true,
		}})
		require.NoError(t, err)

		for _, row := range []struct{ id, relationship, parent, project string }{
			{"ch-missing-parent", "subagent", "missing-parent", "gamma"},
			{"ch-continuation", "continuation", fixtureAlphaID, "alpha"},
		} {
			session := fixtureSession(row.id, row.project, "child first", "2026-01-10T00:07:00.000Z", 1)
			session.RelationshipType = row.relationship
			session.ParentSessionID = &row.parent
			_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
				Session:     session,
				Messages:    []db.Message{fixtureMessage(row.id, 0, "user", "child first", "2026-01-10T00:07:00.000Z")},
				DataVersion: 1, ReplaceMessages: true,
			}})
			require.NoError(t, err)
		}
		_, err = syncer.Push(ctx, false, nil)
		require.NoError(t, err)
		stats, err := store.GetStats(ctx, false, false)
		require.NoError(t, err)
		assert.Equal(t, 4, stats.SessionCount)
		assert.Equal(t, 6, stats.MessageCount)
		assert.Equal(t, 3, stats.ProjectCount)
		index, err := store.GetSidebarSessionIndex(ctx, db.SessionFilter{})
		require.NoError(t, err)
		assert.Equal(t, index.Total, stats.SessionCount)
		ids := make([]string, len(index.Sessions))
		for i, row := range index.Sessions {
			ids[i] = row.ID
		}
		assert.Contains(t, ids, orphanID)
	})

	t.Run("sidebar_includes_child_under_parent", func(t *testing.T) {
		index, err := store.GetSidebarSessionIndex(ctx, db.SessionFilter{Project: "alpha"})
		require.NoError(t, err)
		assert.Equal(t, 1, index.Total)
		ids := make([]string, len(index.Sessions))
		for i, row := range index.Sessions {
			ids[i] = row.ID
		}
		assert.ElementsMatch(t, []string{fixtureAlphaID, fixtureChildID}, ids)
	})

	t.Run("sidebar_excludes_automated_children_without_launcher_provenance", func(t *testing.T) {
		store, syncer, local := newPushedStore(t)
		for _, id := range []string{"ch-native-kind", "ch-launched"} {
			session := fixtureSession(id, "alpha", "You are a code reviewer. Review the code.", "2026-01-10T00:07:00.000Z", 1)
			if id != "ch-launched" {
				session.RelationshipType = "subagent"
				parent := fixtureAlphaID
				session.ParentSessionID = &parent
			}
			session.IsAutomated = true
			session.SessionKind = "non-interactive"
			_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
				Session: session, Messages: []db.Message{fixtureMessage(id, 0, "user", "You are a code reviewer. Review the code.", "2026-01-10T00:07:00.000Z")},
				DataVersion: 1, ReplaceMessages: true,
			}})
			require.NoError(t, err)
		}
		_, err := local.SetSessionExternalParent(ctx, "ch-launched", fixtureAlphaID)
		require.NoError(t, err)
		_, err = syncer.Push(ctx, false, nil)
		require.NoError(t, err)
		index, err := store.GetSidebarSessionIndex(ctx, db.SessionFilter{Project: "alpha", ExcludeAutomated: true})
		require.NoError(t, err)
		ids := make([]string, len(index.Sessions))
		for i, row := range index.Sessions {
			ids[i] = row.ID
		}
		assert.Contains(t, ids, fixtureAlphaID)
		assert.NotContains(t, ids, "ch-native-kind")
		assert.NotContains(t, ids, "ch-launched")
	})

	t.Run("get_session_and_find", func(t *testing.T) {
		sess, err := store.GetSession(ctx, fixtureAlphaID)
		require.NoError(t, err)
		require.NotNil(t, sess)
		assert.Equal(t, "alpha", sess.Project)

		children, err := store.GetChildSessions(ctx, fixtureAlphaID)
		require.NoError(t, err)
		require.Len(t, children, 1)
		assert.Equal(t, fixtureChildID, children[0].ID)

		ids, err := store.FindSessionIDsByPartial(ctx, "ch-sync-alpha", 5)
		require.NoError(t, err)
		assert.Contains(t, ids, fixtureAlphaID)
	})

	t.Run("messages_window_and_tool_result", func(t *testing.T) {
		asc, err := store.GetMessages(ctx, fixtureAlphaID, 0, 10, true)
		require.NoError(t, err)
		require.Len(t, asc, 2)
		assert.Equal(t, []int{0, 1}, []int{asc[0].Ordinal, asc[1].Ordinal})
		require.Len(t, asc[1].ToolCalls, 2)
		require.Len(t, asc[1].ToolCalls[0].ResultEvents, 1)
		assert.Equal(t, "clickhouse result", asc[1].ToolCalls[0].ResultEvents[0].Content)
		assert.Equal(t, "clickhouse result", asc[1].ToolCalls[0].ResultContent)

		desc, err := store.GetMessages(ctx, fixtureAlphaID, 1, 10, false)
		require.NoError(t, err)
		require.Len(t, desc, 2)
		assert.Equal(t, []int{1, 0}, []int{desc[0].Ordinal, desc[1].Ordinal})

		anchor := 1
		window, err := store.GetMessagesWindow(ctx, fixtureAlphaID, db.MessageWindow{
			Around: &anchor, Before: 1, After: 1,
		})
		require.NoError(t, err)
		require.NotEmpty(t, window)
		assert.Equal(t, 1, window[len(window)-1].Ordinal)

		recorder := &readbasetest.RecordingSessions{SessionsBackend: sessionsSQL{store}, T: t}
		reader := readbase.NewSessions(recorder)
		for _, tc := range []struct {
			ordinal      int
			toolOrdinals [][]int
		}{{0, [][]int{{}, {}}}, {1, [][]int{{1, 1}, {1}}}} {
			recorder.ToolOrdinals = nil
			window, err := reader.GetMessagesWindow(ctx, fixtureAlphaID, db.MessageWindow{From: &tc.ordinal, Limit: 1, Asc: true})
			require.NoError(t, err)
			require.Len(t, window, 1)
			assert.Equal(t, tc.ordinal, window[0].Ordinal)
			assert.Equal(t, tc.toolOrdinals, recorder.ToolOrdinals)
		}

		counts, err := store.GetResumeModelCounts(ctx, fixtureAlphaID)
		require.NoError(t, err)
		assert.Equal(t, []db.ModelCount{{Model: "claude-test", Count: 1}}, counts)

		timing, err := store.GetSessionTiming(ctx, fixtureAlphaID)
		require.NoError(t, err)
		require.NotNil(t, timing)

		activity, err := store.GetSessionActivity(ctx, fixtureAlphaID)
		require.NoError(t, err)
		require.NotNil(t, activity)
		assert.Equal(t, 2, activity.TotalMessages)
		assert.NotEmpty(t, activity.Buckets)
	})

	t.Run("search_and_secrets", func(t *testing.T) {
		// The matching message is at 00:01 UTC on January 10, still January 9 in New York.
		page, err := store.Search(ctx, db.SearchFilter{
			Query: "secret token", DateFrom: "2026-01-09", DateTo: "2026-01-09",
			Timezone: "America/New_York", Limit: 5,
		})
		require.NoError(t, err)
		require.Len(t, page.Results, 1)
		assert.Equal(t, fixtureAlphaID, page.Results[0].SessionID)
		assert.Equal(t, fixtureMachine, page.Results[0].Machine)

		content, err := store.SearchContent(ctx, db.ContentSearchFilter{
			Pattern:        "clickhouse result",
			Sources:        []string{"tool_result"},
			IncludeOneShot: true,
			Limit:          5,
		})
		require.NoError(t, err)
		require.NotEmpty(t, content.Matches)
		assert.Equal(t, "tool_result", content.Matches[0].Location)
		assert.Equal(t, fixtureAlphaID, content.Matches[0].SessionID)
		assert.Equal(t, fixtureMachine, content.Matches[0].Machine)
		require.NotNil(t, content.Matches[0].DisplayName)
		assert.Equal(t, "Alpha Saved Title", *content.Matches[0].DisplayName)

		findings, err := store.ListSecretFindings(ctx, annotationdb.SecretFindingFilter{
			Project: "alpha", Limit: 10,
		})
		require.NoError(t, err)
		require.Len(t, findings.Findings, 1)
		source, ok, err := store.SecretFindingSource(ctx, findings.Findings[0].SecretFinding)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Contains(t, source, "secret token")
	})

	t.Run("metadata_stars_and_pins", func(t *testing.T) {
		stats, err := store.GetStats(ctx, false, false)
		require.NoError(t, err)
		assert.Equal(t, 2, stats.SessionCount)
		assert.Equal(t, 3, stats.MessageCount)

		projects, err := store.GetProjects(ctx, false, false)
		require.NoError(t, err)
		names := make([]string, len(projects))
		for i, p := range projects {
			names[i] = p.Name
		}
		assert.Equal(t, []string{"alpha", "beta"}, names)

		agents, err := store.GetAgents(ctx, false, false)
		require.NoError(t, err)
		require.Len(t, agents, 1)
		assert.Equal(t, "claude", agents[0].Name)

		machines, err := store.GetMachines(ctx, false, false)
		require.NoError(t, err)
		assert.Equal(t, []string{fixtureMachine}, machines)

		branches, err := store.GetBranches(ctx, false, false)
		require.NoError(t, err)
		foundMain := false
		for _, b := range branches {
			if b.Project == "alpha" && b.Branch == "main" {
				foundMain = true
			}
		}
		assert.True(t, foundMain)

		_, err = store.GetMachineLabels(ctx)
		require.NoError(t, err)
		_, err = store.GetMachineAliases(ctx)
		require.NoError(t, err)

		stars, err := store.ListStarredSessionIDs(ctx)
		require.NoError(t, err)
		assert.Equal(t, []string{fixtureAlphaID}, stars)

		pins, err := store.ListPinnedMessages(ctx, fixtureAlphaID, "")
		require.NoError(t, err)
		require.Len(t, pins, 1)
		require.NotNil(t, pins[0].Note)
		assert.Equal(t, "pin alpha", *pins[0].Note)

		projectPins, err := store.ListPinnedMessages(ctx, "", "alpha")
		require.NoError(t, err)
		require.Len(t, projectPins, 1)
		assert.Equal(t, fixtureAlphaID, projectPins[0].SessionID)
		require.NotNil(t, projectPins[0].Content)
		assert.Equal(t, "alpha first", *projectPins[0].Content)
	})

	t.Run("writes_are_read_only", func(t *testing.T) {
		ok, err := store.StarSession(t.Context(), fixtureBetaID)
		require.ErrorIs(t, err, db.ErrReadOnly)
		assert.False(t, ok)
		require.ErrorIs(t, store.UnstarSession(t.Context(), fixtureAlphaID), db.ErrReadOnly)
		require.ErrorIs(t, store.BulkStarSessions(t.Context(), []string{fixtureBetaID}), db.ErrReadOnly)
		pinID, err := store.PinMessage(t.Context(), fixtureAlphaID, 1, nil)
		require.ErrorIs(t, err, db.ErrReadOnly)
		assert.Zero(t, pinID)
		require.ErrorIs(t, store.UnpinMessage(t.Context(), fixtureAlphaID, 1), db.ErrReadOnly)
		require.ErrorIs(t, store.RenameSession(t.Context(), fixtureAlphaID, nil), db.ErrReadOnly)
		require.ErrorIs(t, store.SoftDeleteSession(t.Context(), fixtureAlphaID), db.ErrReadOnly)
		_, err = store.RestoreSession(t.Context(), fixtureAlphaID)
		require.ErrorIs(t, err, db.ErrReadOnly)
		_, err = store.DeleteSessionIfTrashed(t.Context(), fixtureAlphaID)
		require.ErrorIs(t, err, db.ErrReadOnly)
		_, err = store.EmptyTrash(t.Context())
		require.ErrorIs(t, err, db.ErrReadOnly)
		_, err = store.InsertInsight(t.Context(), annotationdb.Insight{})
		require.ErrorIs(t, err, db.ErrReadOnly)
	})
}

func TestSearchContentExcludeActiveSince(t *testing.T) {
	t.Parallel()
	store := newClonedReadStore(t)
	for _, mode := range []string{"substring", "regex", "fts"} {
		t.Run(mode, func(t *testing.T) {
			page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
				Pattern: "first", Mode: mode, Limit: 1, IncludeOneShot: true,
				ExcludeActiveSince: time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC),
			})
			require.NoError(t, err)
			require.Len(t, page.Matches, 1)
			assert.Equal(t, fixtureAlphaID, page.Matches[0].SessionID)
		})
	}
	store.SetVectorSearcher(&activityVectorSearcher{hits: []db.VectorHit{
		{SessionID: fixtureBetaID},
		{SessionID: fixtureAlphaID},
	}})
	for _, mode := range []string{"semantic", "hybrid"} {
		t.Run(mode, func(t *testing.T) {
			filter := db.ContentSearchFilter{Pattern: "absent keyword", Mode: mode, Limit: 1, IncludeOneShot: true, ExcludeActiveSince: time.Date(2026, 1, 10, 0, 0, 0, 0, time.UTC)}
			page, err := store.SearchContent(t.Context(), filter)
			require.NoError(t, err)
			require.Len(t, page.Matches, 1)
			assert.Equal(t, fixtureAlphaID, page.Matches[0].SessionID)
			filter.ExcludeActiveSince = time.Unix(0, 0)
			page, err = store.SearchContent(t.Context(), filter)
			require.NoError(t, err)
			assert.Empty(t, page.Matches)
		})
	}
}

// TestHybridFillsPastDeletedMessages matches the SQLite contract: a vector
// hit on a message the mirror no longer holds gives its place to the next
// unit, as it does in semantic mode, instead of leaving the page short.
func TestHybridFillsPastDeletedMessages(t *testing.T) {
	t.Parallel()
	store := newClonedReadStore(t)
	store.SetVectorSearcher(&activityVectorSearcher{hits: []db.VectorHit{
		{SessionID: fixtureAlphaID, Ordinal: 99, OrdinalStart: 99, OrdinalEnd: 99},
		{SessionID: fixtureBetaID},
		{SessionID: fixtureAlphaID},
		{SessionID: fixtureAlphaID, Ordinal: 1, OrdinalStart: 1, OrdinalEnd: 1},
	}})

	page, err := store.SearchContent(t.Context(), db.ContentSearchFilter{
		Pattern: "absent keyword", Mode: "hybrid", Limit: 2, IncludeOneShot: true,
	})
	require.NoError(t, err)
	got := make([]db.MessageRef, len(page.Matches))
	for i, m := range page.Matches {
		got[i] = db.MessageRef{SessionID: m.SessionID, Ordinal: m.Ordinal}
	}
	assert.Equal(t, []db.MessageRef{
		{SessionID: fixtureBetaID, Ordinal: 0},
		{SessionID: fixtureAlphaID, Ordinal: 0},
	}, got)
}

func TestSearchTreatsUnderscoreAsLiteral(t *testing.T) {
	t.Parallel()
	store, syncer, local := newPushedStore(t)
	ctx := t.Context()
	appendMessage(t, local, fixtureAlphaID, "hello_world unique token", "2026-01-10T00:04:00.000Z")
	appendMessage(t, local, fixtureBetaID, "helloXworld unique token", "2026-01-11T00:04:00.000Z")
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)

	literal, err := store.Search(ctx, db.SearchFilter{Query: "hello_world", Limit: 5})
	require.NoError(t, err)
	require.Len(t, literal.Results, 1,
		"hello_world must match the underscore session and not helloXworld")
	assert.Equal(t, fixtureAlphaID, literal.Results[0].SessionID)
}

func TestGetSessionFullReturnsFilePath(t *testing.T) {
	t.Parallel()
	store, _, local := newPushedStore(t)
	ctx := t.Context()
	want, err := local.GetSessionFull(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.NotNil(t, want)
	require.NotNil(t, want.FilePath)

	got, err := store.GetSessionFull(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.NotNil(t, got.FilePath)
	assert.Equal(t, *want.FilePath, *got.FilePath)
	assert.Nil(t, got.FileHash)
	assert.Nil(t, got.LocalModifiedAt)

	listed, err := store.GetSession(ctx, fixtureAlphaID)
	require.NoError(t, err)
	require.NotNil(t, listed)
	assert.Nil(t, listed.FilePath)
}

func TestStoreGetSessionHidesTrash(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, syncer, local := newPushedStore(t)
	require.NoError(t, local.SoftDeleteSession(t.Context(), fixtureBetaID))
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)

	hidden, err := store.GetSession(ctx, fixtureBetaID)
	require.NoError(t, err)
	assert.Nil(t, hidden)

	full, err := store.GetSessionFull(ctx, fixtureBetaID)
	require.NoError(t, err)
	require.NotNil(t, full)
	require.NotNil(t, full.DeletedAt)
	assert.Equal(t, fixtureBetaID, full.ID)

	trash, err := store.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trash, 1)
	assert.Equal(t, fixtureBetaID, trash[0].ID)
}

func TestStoreStarredSessionsHideTrashUntilRestorePush(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, syncer, local := newPushedStore(t)
	for _, id := range []string{fixtureAlphaID, fixtureBetaID} {
		ok, err := local.StarSession(ctx, id)
		require.NoError(t, err)
		require.True(t, ok)
	}
	checkAfterPush := func(want ...string) {
		t.Helper()
		result, err := syncer.Push(ctx, false, nil)
		require.NoError(t, err)
		require.Zero(t, result.Errors)
		ids, err := store.ListStarredSessionIDs(ctx)
		require.NoError(t, err)
		assert.ElementsMatch(t, want, ids)
	}

	checkAfterPush(fixtureAlphaID, fixtureBetaID)
	require.NoError(t, local.SoftDeleteSession(ctx, fixtureBetaID))
	checkAfterPush(fixtureAlphaID)
	restored, err := local.RestoreSession(ctx, fixtureBetaID)
	require.NoError(t, err)
	require.EqualValues(t, 1, restored)
	checkAfterPush(fixtureAlphaID, fixtureBetaID)
}

func TestStoreGetSessionVersionChangesAfterPush(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, syncer, local := newPushedStore(t)
	marker, err := store.GetSessionTreeMarker(ctx, fixtureAlphaID)
	require.NoError(t, err)
	entries := make([]db.SessionTreeEntry, 0, 2)
	for _, id := range []string{fixtureAlphaID, fixtureChildID} {
		count, version, ok := store.GetSessionVersion(ctx, id)
		require.True(t, ok)
		entries = append(entries, db.SessionTreeEntry{ID: id, Count: count, Version: version})
	}
	want, err := db.SessionTreeMarker(entries)
	require.NoError(t, err)
	assert.Equal(t, want, marker.Marker)
	assert.Equal(t, entries[0].Count, marker.ParentCount)
	assert.Equal(t, entries[0].Version, marker.ParentVersion)
	count, version, ok := store.GetSessionVersion(t.Context(), fixtureAlphaID)
	require.True(t, ok)
	assert.Equal(t, 2, count)

	appendMessage(t, local, fixtureAlphaID, "a later message", "2026-01-10T00:03:00.000Z")
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)

	count2, version2, ok := store.GetSessionVersion(t.Context(), fixtureAlphaID)
	require.True(t, ok)
	assert.Equal(t, 3, count2)
	assert.NotEqual(t, version, version2)
	updatedMarker, err := store.GetSessionTreeMarker(ctx, fixtureAlphaID)
	require.NoError(t, err)
	assert.NotEqual(t, marker, updatedMarker)
	_, err = local.SetSessionLabels(ctx, fixtureChildID, []string{"review"})
	require.NoError(t, err)
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	labelMarker, err := store.GetSessionTreeMarker(ctx, fixtureAlphaID)
	require.NoError(t, err)
	assert.NotEqual(t, updatedMarker, labelMarker)
}

func TestStoreMessageWindowReportsRevisionWithRows(t *testing.T) {
	t.Parallel()
	store := newClonedReadStore(t)
	ctx := t.Context()

	from := 0
	revision := ""
	msgs, err := store.GetMessagesWindow(ctx, fixtureAlphaID, db.MessageWindow{
		From: &from, Limit: 10, Asc: true,
		Roles:            []string{"user", "assistant"},
		ObservedRevision: &revision,
	})
	require.NoError(t, err)
	assert.Equal(t, []int{0, 1}, []int{msgs[0].Ordinal, msgs[1].Ordinal})
	assert.Equal(t, "1", revision,
		"linear page must report the fixture session revision")

	anchor := 1
	revision = ""
	msgs, err = store.GetMessagesWindow(ctx, fixtureAlphaID, db.MessageWindow{
		Around: &anchor, Before: 5, After: 5,
		Roles:            []string{"user", "assistant"},
		ObservedRevision: &revision,
	})
	require.NoError(t, err)
	assert.Equal(t, []int{0, 1}, []int{msgs[0].Ordinal, msgs[1].Ordinal})
	assert.Equal(t, "1", revision,
		"around window must report the fixture session revision")

	revision = ""
	msgs, err = store.GetMessagesWindow(ctx, "missing", db.MessageWindow{
		Around: &anchor, Before: 5, After: 5, ObservedRevision: &revision,
	})
	require.NoError(t, err)
	assert.Empty(t, msgs)
	assert.Empty(t, revision, "no rows means no revision to describe them")
}

type activityVectorSearcher struct {
	hits []db.VectorHit
}

func (s *activityVectorSearcher) PrepareSemanticSearch(context.Context, string) (db.VectorSearchPage, int, error) {
	return func(_ context.Context, k int) ([]db.VectorHit, bool, error) {
		return s.hits[:min(k, len(s.hits))], len(s.hits) < k, nil
	}, 0, nil
}

func (s *activityVectorSearcher) ResolveMessageUnits(_ context.Context, refs []db.MessageRef) ([]db.UnitRef, error) {
	return make([]db.UnitRef, len(refs)), nil
}

func TestStoreSessionVersionTracksPushedAnnotations(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	store, syncer, local := newPushedStore(t)
	for _, tt := range []struct {
		name  string
		write func() error
	}{
		{"parent set", func() error { _, err := local.SetSessionExternalParent(ctx, fixtureBetaID, fixtureAlphaID); return err }},
		{"parent clear", func() error { _, err := local.ClearSessionExternalParent(ctx, fixtureBetaID); return err }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, local.Update(ctx, func(tx *sql.Tx) error {
				_, err := tx.ExecContext(ctx, `UPDATE sessions SET sync_marker = '2000-01-01T00:00:00Z' WHERE id = ?`, fixtureBetaID)
				return err
			}))
			_, err := syncer.Push(ctx, true, nil)
			require.NoError(t, err)
			count, before, ok := store.GetSessionVersion(ctx, fixtureBetaID)
			require.True(t, ok)
			require.NoError(t, tt.write())
			res, err := syncer.Push(ctx, false, nil)
			require.NoError(t, err)
			assert.Equal(t, 1, res.SessionsPushed)
			afterCount, after, ok := store.GetSessionVersion(ctx, fixtureBetaID)
			require.True(t, ok)
			assert.Equal(t, count, afterCount)
			assert.NotEqual(t, before, after)
		})
	}
}

func TestMachineSelectorLookupIncludesUnmergedIdentity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dsn, database := chtest.FreshDatabase(t)
	conn := chtest.Open(t, dsn, database)
	require.NoError(t, EnsureSchemaOn(ctx, conn))
	// Keep both versions in separate parts to exercise FINAL semantics.
	for _, query := range []string{
		`SYSTEM STOP MERGES sessions`,
		`INSERT INTO sessions (id, machine, push_version) VALUES ('updated', 'retired-host', 1)`,
	} {
		_, err := conn.ExecContext(ctx, query)
		require.NoError(t, err)
	}
	// Only the newest version owns the session identity.
	_, err := conn.ExecContext(ctx, `INSERT INTO sessions (id, machine, push_version) VALUES ('updated', 'current-host', 2)`)
	require.NoError(t, err)
	ids, err := newTestStore(t, conn, Target{URL: dsn, Database: database}).GetMatchingMachineIDs(ctx, []string{"retired-host"})
	require.NoError(t, err)
	assert.Empty(t, ids)
	ids, err = newTestStore(t, conn, Target{URL: dsn, Database: database}).GetMatchingMachineIDs(ctx, []string{"current-host"})
	require.NoError(t, err)
	assert.Equal(t, []string{"current-host"}, ids)
}

func TestStorePoolsCapQueryThreads(t *testing.T) {
	t.Parallel()
	store := newClonedReadStore(t)
	ctx := t.Context()
	require.NotSame(t, store.conn, store.pages, "serve keeps page reads on their own pool")
	for name, row := range map[string]*sql.Row{
		"scans": store.queryRowContext(ctx, `SELECT getSetting('max_threads')`),
		"pages": store.pageQueryRowContext(ctx, `SELECT getSetting('max_threads')`),
	} {
		var threads uint64
		require.NoError(t, row.Scan(&threads), name)
		assert.Equal(t, uint64(8), threads, name)
	}
	assert.Equal(t, 4, store.pages.Stats().MaxOpenConnections)
	assert.Equal(t, 12, store.conn.Stats().MaxOpenConnections)
}

func TestStoreMessageWindowCompactBoundary(t *testing.T) {
	t.Parallel()
	store, syncer, local := newPushedStore(t)
	ctx := t.Context()
	session, err := local.GetSessionFull(ctx, fixtureAlphaID)
	require.NoError(t, err)
	messages, err := local.GetAllMessages(ctx, fixtureAlphaID)
	require.NoError(t, err)
	messages = append(messages, db.Message{SessionID: fixtureAlphaID, Ordinal: 2, Role: "assistant", IsSystem: true, IsCompactBoundary: true, Content: "summary"})
	session.MessageCount = len(messages)
	_, err = local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: *session, Messages: messages, DataVersion: 1, ReplaceMessages: true}})
	require.NoError(t, err)
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	got, err := store.GetMessagesWindow(ctx, fixtureAlphaID, db.MessageWindow{Limit: 10, Asc: true, CompactBoundaryOnly: true})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, 2, got[0].Ordinal)
}

func TestSearchExactPhraseTie(t *testing.T) {
	store, syncer, local := newPushedStore(t)
	ctx := t.Context()
	for _, id := range []string{"tie-a", "tie-b"} {
		messages := []db.Message{fixtureMessage(id, 11, "user", "Replace violet with amber.", "2026-01-10T00:06:00.000Z")}
		if id == "tie-b" {
			messages = append(messages, fixtureMessage(id, 31, "user", " Replace amber with violet.", "2026-01-10T00:06:00.000Z"))
		}
		_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: fixtureSession(id, "project", "first", "2026-01-10T00:06:00.000Z", len(messages)), Messages: messages, DataVersion: 1, ReplaceMessages: true}})
		require.NoError(t, err)
	}
	_, err := syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	page, err := store.Search(ctx, db.SearchFilter{Query: "Replace amber with violet", Limit: 1})
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	require.Equal(t, "tie-b", page.Results[0].SessionID)
	require.Equal(t, 31, page.Results[0].Ordinal)
}

func TestListSessions_RecentMessageCursor(t *testing.T) {
	t.Parallel()
	store, syncer, local := newPushedStore(t)
	ctx := t.Context()
	session := fixtureSession("ongoing", "alpha", "hello", "2026-01-01T11:00:00Z", 1)
	session.EndedAt = nil
	_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
		Session: session, Messages: []db.Message{fixtureMessage(session.ID, 0, "user", "hello", "2026-02-01T12:30:00Z")},
		DataVersion: 1, ReplaceMessages: true,
	}})
	require.NoError(t, err)
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)
	f := db.SessionFilter{Limit: 1, IDs: []string{session.ID, fixtureBetaID}}
	for _, id := range []string{session.ID, fixtureBetaID} {
		page, err := store.ListSessions(ctx, f)
		require.NoError(t, err)
		require.Len(t, page.Sessions, 1)
		require.Equal(t, id, page.Sessions[0].ID)
		f.Cursor = page.NextCursor
	}
	require.Empty(t, f.Cursor)
}

func TestStoreMessageWindowExcludeSystem(t *testing.T) {
	t.Parallel()
	store, syncer, local := newPushedStore(t)
	ctx := t.Context()
	const ts = "2026-01-10T00:06:00.000Z"
	var messages []db.Message
	for i := range 10 {
		msg := fixtureMessage("visible", i, "user", "msg", ts)
		msg.IsSystem = i == 2 || i == 4 || i == 6
		if i == 3 || i == 7 {
			msg.Content = "<system-reminder>Notes saved</system-reminder>"
		}
		messages = append(messages, msg)
	}
	_, err := local.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: fixtureSession("visible", "project", "first", ts, len(messages)), Messages: messages, DataVersion: 1, ReplaceMessages: true}})
	require.NoError(t, err)
	_, err = syncer.Push(ctx, false, nil)
	require.NoError(t, err)

	dbtest.AssertWindowExcludeSystem(t, store.GetMessagesWindow)
}
