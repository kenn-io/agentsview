package listingdb

import (
	"database/sql"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"go.kenn.io/agentsview/internal/db/sourcedb"

	"github.com/google/go-cmp/cmp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

// sessionSet inserts 3 sessions with sequential dates and
// increasing message counts (5, 15, 25).
func sessionSet(t *testing.T, d *Listing) {
	t.Helper()
	for i, mc := range []int{5, 15, 25} {
		day := fmt.Sprintf("2024-06-0%dT10:00:00Z", i+1)
		end := fmt.Sprintf("2024-06-0%dT11:00:00Z", i+1)
		coretest.InsertSession(t, d.DB, fmt.Sprintf("s%d", i+1),
			"proj", func(s *db.Session) {
				s.StartedAt = new(day)
				s.EndedAt = new(end)
				s.MessageCount = mc
			})
	}
}

// requireCount lists sessions with filter and asserts the count.
func requireCount(
	t *testing.T, d *Listing, f db.SessionFilter, want int,
) {
	t.Helper()
	page, err := d.ListSessions(
		t.Context(), f,
	)
	require.NoError(t, err, "ListSessions")
	assert.Len(t, page.Sessions, want, "session count")
}

// requireSessions lists sessions with filter and asserts the exact IDs returned.
func requireSessions(
	t *testing.T, d *Listing, f db.SessionFilter, wantIDs []string,
) {
	t.Helper()
	page, err := d.ListSessions(
		t.Context(), f,
	)
	require.NoError(t, err, "ListSessions")

	gotIDs := coretest.CollectIDs(page.Sessions)
	wantSorted := make([]string, len(wantIDs))
	copy(wantSorted, wantIDs)
	slices.Sort(wantSorted)

	gotSorted := make([]string, len(gotIDs))
	copy(gotSorted, gotIDs)
	slices.Sort(gotSorted)

	if diff := cmp.Diff(wantSorted, gotSorted); diff != "" {
		assert.Failf(t, "sessions mismatch", "(-want +got):\n%s", diff)
	}
}

func TestOpenDataVersionBump_PreservesData(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")

	// Create a valid DB (sets user_version = DataVersion).
	d, err := db.Open(t.Context(), path)
	coretest.RequireNoError(t, err, "initial open")

	err = d.UpsertSession(t.Context(), db.Session{
		ID:           "s1",
		Project:      "proj",
		Machine:      "local",
		Agent:        "codex",
		MessageCount: 1,
		FileMtime:    new(int64(12345)),
	})
	coretest.RequireNoError(t, err, "insert session")
	coretest.InsertMessages(t, d,
		coretest.UserMsg("s1", 0, "hello"),
		coretest.AsstMsg("s1", 1, "world"),
	)

	// Add a skipped file entry.
	err = sourcedb.New(d).ReplaceSkippedFiles(t.Context(), map[string]int64{
		"/tmp/skip.jsonl": 99999,
	})
	coretest.RequireNoError(t, err, "add skipped file")
	d.Close()

	// Set user_version to 0 to simulate stale data version.
	conn, err := sql.Open("sqlite3", path)
	coretest.RequireNoError(t, err, "raw open")
	_, err = conn.ExecContext(t.Context(), "PRAGMA user_version = 0")
	coretest.RequireNoError(t, err, "reset version")
	conn.Close()

	// Re-open: should detect stale version but preserve data.
	d2Core, err := db.Open(t.Context(), path)
	d2 := New(d2Core)
	coretest.RequireNoError(t, err, "reopen")
	defer d2.Close()

	// NeedsResync should be true.
	require.True(t, d2.NeedsResync(),
		"expected NeedsResync()=true after version bump")

	// Session and messages must still exist.
	page, err := d2.ListSessions(
		t.Context(),
		db.SessionFilter{Limit: 100},
	)
	coretest.RequireNoError(t, err, "list sessions")
	require.Len(t, page.Sessions, 1, "expected 1 session preserved, got")

	msgs, err := d2.GetMessages(
		t.Context(), "s1", 0, 100, true,
	)
	coretest.RequireNoError(t, err, "get messages")
	require.Len(t, msgs, 2, "expected 2 messages preserved, got")

	// user_version must stay stale — it is only bumped
	// after a successful ResyncAll, not at Open() time.
	var ver int
	err = d2.Reader().QueryRow(t.Context(),
		"PRAGMA user_version",
	).Scan(&ver)
	coretest.RequireNoError(t, err, "read version")
	require.Equal(t, 0, ver, "expected user_version=0 (stale)")
	d2.Close() // simulate process exit without resync

	// Second reopen: must still detect stale because the
	// version was not bumped.
	d3, err := db.Open(t.Context(), path)
	coretest.RequireNoError(t, err, "reopen 2")
	defer d3.Close()
	require.True(t, d3.NeedsResync(),
		"second reopen: expected NeedsResync=true")
}

func TestOpenPreservesDataAtCurrentVersion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")

	d, err := db.Open(t.Context(), path)
	coretest.RequireNoError(t, err, "initial open")
	err = d.UpsertSession(t.Context(), db.Session{
		ID:           "s1",
		Project:      "proj",
		Machine:      "local",
		Agent:        "codex",
		MessageCount: 1,
	})
	coretest.RequireNoError(t, err, "insert session")
	d.Close()

	// Re-open without changing user_version: data survives.
	d2Core, err := db.Open(t.Context(), path)
	d2 := New(d2Core)
	coretest.RequireNoError(t, err, "reopen")
	defer d2.Close()

	require.False(t, d2.NeedsResync(),
		"expected NeedsResync()=false at current version")

	page, err := d2.ListSessions(
		t.Context(),
		db.SessionFilter{Limit: 100},
	)
	coretest.RequireNoError(t, err, "list sessions")
	require.Len(t, page.Sessions, 1, "expected 1 session preserved, got")
}

func TestOpenAcceptsArchiveUserVersion111(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")

	d, err := db.Open(t.Context(), path)
	coretest.RequireNoError(t, err, "initial open")
	err = d.UpsertSession(t.Context(), db.Session{
		ID:           "s1",
		Project:      "proj",
		Machine:      "local",
		Agent:        "codex",
		MessageCount: 1,
		FileMtime:    new(int64(12345)),
	})
	coretest.RequireNoError(t, err, "insert session")
	require.NoError(t, d.Close())

	conn, err := sql.Open("sqlite3", path)
	coretest.RequireNoError(t, err, "raw sqlite open")
	_, err = conn.ExecContext(t.Context(), "PRAGMA user_version = 111")
	coretest.RequireNoError(t, err, "set archive version 111")
	require.NoError(t, conn.Close())

	d2Core, err := db.Open(t.Context(), path)
	d2 := New(d2Core)
	coretest.RequireNoError(t, err, "open version-111 archive")
	t.Cleanup(func() { require.NoError(t, d2.Close()) })
	page, err := d2.ListSessions(t.Context(), db.SessionFilter{Limit: 100})
	coretest.RequireNoError(t, err, "list sessions")
	require.Len(t, page.Sessions, 1)
}

func TestSessionParentSessionID(t *testing.T) {
	d := testDB(t)

	t.Run("UpsertWithParent", func(t *testing.T) {
		coretest.InsertSession(t, d.DB, "child-1", "proj", func(s *db.Session) {
			s.ParentSessionID = new("parent-uuid")
		})

		got := coretest.RequireSessionExists(t, d.DB, "child-1")
		require.NotNil(t, got.ParentSessionID, "parent_session_id")
		assert.Equal(t, "parent-uuid", *got.ParentSessionID,
			"parent_session_id")
	})

	t.Run("WithoutParent", func(t *testing.T) {
		coretest.InsertSession(t, d.DB, "child-2", "proj")

		got := coretest.RequireSessionExists(t, d.DB, "child-2")
		assert.Nil(t, got.ParentSessionID, "parent_session_id")
	})

	t.Run("ParentInListSessions", func(t *testing.T) {
		page, err := d.ListSessions(
			t.Context(),
			coretest.FilterWith(func(f *db.SessionFilter) {
				f.Project = "proj"
			}),
		)
		coretest.RequireNoError(t, err, "ListSessions")
		found := false
		for _, s := range page.Sessions {
			if s.ID == "child-1" {
				found = true
				if assert.NotNil(t, s.ParentSessionID,
					"parent_session_id want %q", "parent-uuid") {
					assert.Equal(t, "parent-uuid",
						*s.ParentSessionID, "parent_session_id")
				}
			}
		}
		assert.True(t, found, "child-1 not found in list")
	})

	t.Run("ParentInGetSessionFull", func(t *testing.T) {
		got, err := d.GetSessionFull(
			t.Context(), "child-1",
		)
		coretest.RequireNoError(t, err, "GetSessionFull")
		require.NotNil(t, got, "session not found")
		require.NotNil(t, got.ParentSessionID,
			"parent_session_id want %q", "parent-uuid")
		assert.Equal(t, "parent-uuid", *got.ParentSessionID,
			"parent_session_id")
	})
}

func TestGetChildSessions(t *testing.T) {
	d := testDB(t)

	// Insert a parent session.
	coretest.InsertSession(t, d.DB, "parent-1", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T10:00:00Z")
		s.EndedAt = new("2024-06-01T11:00:00Z")
		s.MessageCount = 5
	})

	// Insert child sessions with different relationship types.
	coretest.InsertSession(t, d.DB, "child-sub", "proj", func(s *db.Session) {
		s.ParentSessionID = new("parent-1")
		s.RelationshipType = "subagent"
		s.StartedAt = new("2024-06-01T10:05:00Z")
		s.EndedAt = new("2024-06-01T10:10:00Z")
		s.MessageCount = 3
	})
	coretest.InsertSession(t, d.DB, "child-fork", "proj", func(s *db.Session) {
		s.ParentSessionID = new("parent-1")
		s.RelationshipType = "fork"
		s.StartedAt = new("2024-06-01T10:10:00Z")
		s.EndedAt = new("2024-06-01T10:30:00Z")
		s.MessageCount = 2
	})
	coretest.InsertSession(t, d.DB, "child-cont", "proj", func(s *db.Session) {
		s.ParentSessionID = new("parent-1")
		s.RelationshipType = "continuation"
		s.StartedAt = new("2024-06-01T10:10:00Z")
		s.EndedAt = new("2024-06-01T10:15:00Z")
		s.MessageCount = 4
	})
	coretest.InsertSession(t, d.DB, "child-deleted", "proj", func(s *db.Session) {
		s.ParentSessionID = new("parent-1")
		s.RelationshipType = "subagent"
		s.StartedAt = new("2024-06-01T10:07:00Z")
		s.EndedAt = new("2024-06-01T10:08:00Z")
		s.MessageCount = 1
	})
	coretest.RequireNoError(t, d.SoftDeleteSession(t.Context(), "child-deleted"), "SoftDeleteSession")

	// Insert an unrelated session (no parent).
	coretest.InsertSession(t, d.DB, "unrelated", "proj", func(s *db.Session) {
		s.StartedAt = new("2024-06-01T10:00:00Z")
		s.MessageCount = 1
	})

	t.Run("ReturnsChildrenOrderedByStartedAt", func(t *testing.T) {
		children, err := d.GetChildSessions(
			t.Context(), "parent-1",
		)
		coretest.RequireNoError(t, err, "GetChildSessions")
		require.Len(t, children, 3, "expected 3 visible children")
		// Break equal start times by ID, even when inserted in reverse order.
		wantIDs := []string{"child-sub", "child-cont", "child-fork"}
		for i, want := range wantIDs {
			assert.Equal(t, want, children[i].ID,
				"children[%d].ID", i)
		}
	})

	t.Run("NoChildren", func(t *testing.T) {
		children, err := d.GetChildSessions(
			t.Context(), "unrelated",
		)
		coretest.RequireNoError(t, err, "GetChildSessions")
		require.Empty(t, children, "expected 0 children")
	})

	t.Run("NonexistentParent", func(t *testing.T) {
		children, err := d.GetChildSessions(
			t.Context(), "no-such-parent",
		)
		coretest.RequireNoError(t, err, "GetChildSessions")
		require.Empty(t, children, "expected 0 children")
	})

	t.Run("CanceledContext", func(t *testing.T) {
		_, err := d.GetChildSessions(
			coretest.CanceledCtx(), "parent-1",
		)
		coretest.RequireCanceledErr(t, err)
	})
}

func TestGetChildSessionsForUsage(t *testing.T) {
	d := testDB(t)

	for _, id := range []string{"p1", "p2", "p3", "leaf"} {
		coretest.InsertSession(t, d.DB, id, "proj", func(s *db.Session) {
			s.StartedAt = new("2024-06-01T10:00:00Z")
		})
	}
	coretest.InsertSession(t, d.DB, "p1-b", "proj", func(s *db.Session) {
		s.ParentSessionID = new("p1")
		s.RelationshipType = "subagent"
		s.Agent = "codex"
		s.UserMessageCount = 4
		s.TotalOutputTokens = 320
		s.PeakContextTokens = 1200
		s.HasTotalOutputTokens = true
		s.HasPeakContextTokens = true
		s.StartedAt = new("2024-06-01T10:10:00Z")
	})
	coretest.InsertSession(t, d.DB, "p1-a", "proj", func(s *db.Session) {
		s.ParentSessionID = new("p1")
		s.RelationshipType = "fork"
		s.Agent = "claude"
		s.UserMessageCount = 2
		s.StartedAt = new("2024-06-01T10:05:00Z")
	})
	coretest.InsertSession(t, d.DB, "p1-deleted", "proj", func(s *db.Session) {
		s.ParentSessionID = new("p1")
		s.RelationshipType = "subagent"
		s.StartedAt = new("2024-06-01T10:06:00Z")
	})
	coretest.RequireNoError(t, d.SoftDeleteSession(t.Context(), "p1-deleted"), "SoftDeleteSession")

	// Tie-break same timestamp by id ASC and handle NULL started_at via created_at.
	coretest.InsertSession(t, d.DB, "p2-z", "proj", func(s *db.Session) {
		s.ParentSessionID = new("p2")
		s.RelationshipType = "subagent"
		s.StartedAt = new("2024-06-01T10:05:00Z")
	})
	coretest.InsertSession(t, d.DB, "p2-a", "proj", func(s *db.Session) {
		s.ParentSessionID = new("p2")
		s.RelationshipType = "subagent"
		s.StartedAt = new("2024-06-01T10:05:00Z")
	})
	coretest.InsertSession(t, d.DB, "p3-only", "proj", func(s *db.Session) {
		s.ParentSessionID = new("p3")
		s.RelationshipType = "continuation"
		s.StartedAt = new("2024-06-01T10:01:00Z")
	})

	// Force multi-chunk execution with a small batch size.
	prevBatch := childUsageBatchSize
	childUsageBatchSize = 2
	t.Cleanup(func() { childUsageBatchSize = prevBatch })

	got, err := d.GetChildSessionsForUsage(
		t.Context(), []string{"p1", "p2", "p1", "leaf", "p3", "missing", ""},
	)
	coretest.RequireNoError(t, err, "GetChildSessionsForUsage")

	require.Len(t, got["p1"], 2)
	assert.Equal(t, "p1-a", got["p1"][0].ID)
	assert.Equal(t, "fork", got["p1"][0].RelationshipType)
	assert.Equal(t, UsageDescendant{
		ID:                   "p1-b",
		ParentSessionID:      "p1",
		RelationshipType:     "subagent",
		Agent:                "codex",
		UserMessageCount:     4,
		TotalOutputTokens:    320,
		PeakContextTokens:    1200,
		HasTotalOutputTokens: true,
		HasPeakContextTokens: true,
	}, got["p1"][1])

	require.Len(t, got["p2"], 2)
	assert.Equal(t, []string{"p2-a", "p2-z"}, []string{got["p2"][0].ID, got["p2"][1].ID})
	require.Len(t, got["p3"], 1)
	assert.Equal(t, "p3-only", got["p3"][0].ID)
	assert.Empty(t, got["leaf"])
	assert.Empty(t, got["missing"])

	empty, err := d.GetChildSessionsForUsage(t.Context(), nil)
	coretest.RequireNoError(t, err, "GetChildSessionsForUsage empty")
	assert.Empty(t, empty)

	_, err = d.GetChildSessionsForUsage(coretest.CanceledCtx(), []string{"p1"})
	coretest.RequireCanceledErr(t, err)
}

func TestListSessions(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	for i := range 5 {
		ea := fmt.Sprintf("2024-01-01T0%d:00:00Z", i)
		coretest.InsertSession(t, d.DB,
			fmt.Sprintf("session-%c", 'a'+i), "proj",
			func(s *db.Session) {
				s.EndedAt = new(ea)
				s.MessageCount = i + 1
			},
		)
	}

	requireCount(t, d, db.SessionFilter{Limit: 10}, 5)

	page, err := d.ListSessions(
		t.Context(), db.SessionFilter{Limit: 2},
	)
	coretest.RequireNoError(t, err, "ListSessions limit")
	assert.Len(t, page.Sessions, 2, "len")
	assert.NotEmpty(t, page.NextCursor, "expected next cursor")

	requireCount(t, d, db.SessionFilter{
		Limit:  10,
		Cursor: page.NextCursor,
	}, 3)
}

func TestListSessionsPaginationNoDuplicates(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	// 5 sessions: 2 share the same ended_at to test
	// tie-breaking at page boundaries.
	times := []string{
		"2024-01-01T01:00:00Z",
		"2024-01-01T02:00:00Z",
		"2024-01-01T02:00:00Z", // same as previous
		"2024-01-01T03:00:00Z",
		"2024-01-01T04:00:00Z",
	}
	for i, ea := range times {
		coretest.InsertSession(t, d.DB,
			fmt.Sprintf("page-%c", 'a'+i), "proj",
			func(s *db.Session) { s.EndedAt = new(ea) },
		)
	}

	// Paginate through all sessions 2 at a time.
	seen := make(map[string]bool)
	cursor := ""
	pages := 0
	for {
		page, err := d.ListSessions(
			t.Context(),
			db.SessionFilter{Limit: 2, Cursor: cursor},
		)
		require.NoError(t, err, "ListSessions page %d", pages)
		for _, s := range page.Sessions {
			assert.False(t, seen[s.ID],
				"duplicate session %s on page %d",
				s.ID, pages)
			seen[s.ID] = true
		}
		pages++
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	assert.Len(t, seen, 5, "saw")
}

func TestListSessionsPaginationEmptyTimestamps(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	// Mix of normal, NULL, and empty-string timestamps.
	// Empty-string ended_at/started_at should sort by
	// created_at, same as NULL.
	coretest.InsertSession(t, d.DB, "s-normal", "proj", func(s *db.Session) {
		s.EndedAt = new("2024-06-01T12:00:00Z")
		s.StartedAt = new("2024-06-01T10:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "s-empty-ended", "proj", func(s *db.Session) {
		s.EndedAt = new("")
		s.StartedAt = new("2024-05-01T10:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "s-both-empty", "proj", func(s *db.Session) {
		s.EndedAt = new("")
		s.StartedAt = new("")
	})
	coretest.InsertSession(t, d.DB, "s-null-ts", "proj")

	// Paginate 1 at a time to exercise cursor encoding.
	seen := make(map[string]bool)
	cursor := ""
	for {
		page, err := d.ListSessions(
			t.Context(),
			db.SessionFilter{Limit: 1, Cursor: cursor},
		)
		require.NoError(t, err, "ListSessions")
		for _, s := range page.Sessions {
			assert.False(t, seen[s.ID], "duplicate session %s", s.ID)
			seen[s.ID] = true
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	assert.Len(t, seen, 4, "saw")
}

func TestListSessionsProjectFilter(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	for i, proj := range []string{"proj_a", "proj_a", "proj_b"} {
		ea := fmt.Sprintf("2024-01-01T00:00:0%dZ", i)
		coretest.InsertSession(t, d.DB,
			fmt.Sprintf("%s-%d", proj, i), proj,
			func(s *db.Session) { s.EndedAt = new(ea) },
		)
	}

	requireCount(t, d, coretest.FilterWith(func(f *db.SessionFilter) {
		f.Project = "proj_a"
	}), 2)

	coretest.InsertSession(t, d.DB, "spaced-0", " proj_b")
	requireSessions(t, d, coretest.FilterWith(func(f *db.SessionFilter) {
		f.Project = " proj_b"
	}), []string{"spaced-0"})
}

func TestListSessionsMachineMultiSelect(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "s-local", "proj", func(s *db.Session) {
		s.Machine = "local"
		s.EndedAt = new("2024-01-01T00:00:00Z")
	})
	coretest.InsertSession(t, d.DB, "s-remote", "proj", func(s *db.Session) {
		s.Machine = "remote"
		s.EndedAt = new("2024-01-01T00:00:01Z")
	})
	coretest.InsertSession(t, d.DB, "s-other", "proj", func(s *db.Session) {
		s.Machine = "other"
		s.EndedAt = new("2024-01-01T00:00:02Z")
	})

	page, err := d.ListSessions(
		t.Context(),
		db.SessionFilter{
			Machine: "local,other",
			Limit:   10,
		},
	)
	coretest.RequireNoError(t, err, "ListSessions")
	require.Equal(t, 2, page.Total, "total")

	got := map[string]bool{}
	for _, session := range page.Sessions {
		got[session.Machine] = true
	}
	require.True(t, got["local"],
		"machines = %v, want local included", got)
	require.True(t, got["other"],
		"machines = %v, want other included", got)
	require.False(t, got["remote"],
		"machines = %v, want remote excluded", got)
}

func TestReplaceSessionMessagesClassifiesAutomationFromUserTranscript(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	title := "Generated review title"
	coretest.InsertSession(t, d.DB, "review-title", "p", func(s *db.Session) {
		s.FirstMessage = &title
		s.MessageCount = 2
		s.UserMessageCount = 1
	})

	require.NoError(t, d.ReplaceSessionMessages(ctx, "review-title", []db.Message{
		coretest.UserMsg("review-title", 0,
			"You are a code reviewer. Review the code changes shown below."),
		coretest.AsstMsg("review-title", 1, "Review complete."),
	}), "ReplaceSessionMessages")

	got, err := d.GetSession(ctx, "review-title")
	require.NoError(t, err, "GetSession")
	require.NotNil(t, got, "review-title session")
	assert.True(t, got.IsAutomated,
		"automation should be classified from the first stored user message")

	page, err := d.ListSessions(ctx, db.SessionFilter{
		ExcludeAutomated: true,
		Limit:            10,
	})
	require.NoError(t, err, "ListSessions")
	assert.Empty(t, page.Sessions,
		"automated transcript should be excluded even when first_message is a title")
}

func TestGetProjects(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	coretest.InsertSession(t, d.DB, "s1", "alpha")
	coretest.InsertSession(t, d.DB, "s2", "beta", func(s *db.Session) {
		s.MessageCount = 2
	})
	coretest.InsertSession(t, d.DB, "s3", "alpha")

	projects, err := d.GetProjects(t.Context(), false, false)
	coretest.RequireNoError(t, err, "GetProjects")
	require.Len(t, projects, 2, "len")
	assert.Equal(t, "alpha", projects[0].Name,
		"alpha: %+v", projects[0])
	assert.Equal(t, 2, projects[0].SessionCount,
		"alpha: %+v", projects[0])
}

func TestCursorEncodeDecode(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	encoded, err := d.EncodeCursor(db.SessionCursor{EndedAt: coretest.TsZero, ID: "session-1"})
	require.NoError(t, err)
	cur, err := d.DecodeCursor(encoded)
	coretest.RequireNoError(t, err, "DecodeCursor")
	assert.Equal(t, coretest.TsZero, cur.EndedAt, "EndedAt")
	assert.Equal(t, "session-1", cur.ID, "ID")

	encodedWithTotal, err := d.EncodeCursor(db.SessionCursor{
		EndedAt: coretest.TsZero,
		ID:      "session-1",
		Total:   123,
	})
	require.NoError(t, err)
	cur, err = d.DecodeCursor(encodedWithTotal)
	coretest.RequireNoError(t, err, "DecodeCursor with total")
	assert.Equal(t, 123, cur.Total, "Total")
}

func TestCursorTampering(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	// 1. Create a valid signed cursor
	original, err := d.EncodeCursor(db.SessionCursor{EndedAt: coretest.TsZero, ID: "s1", Total: 100})
	require.NoError(t, err)

	parts := strings.Split(original, ".")
	require.Len(t, parts, 2, "expected 2 parts (payload.sig)")

	payload := parts[0]
	sig := parts[1]

	// 2. Decode payload, modify Total, re-encode
	data, err := base64.RawURLEncoding.DecodeString(payload)
	coretest.RequireNoError(t, err, "DecodeString payload")
	var c db.SessionCursor
	err = json.Unmarshal(data, &c)
	require.NoError(t, err, "Unmarshal payload")
	c.Total = 999
	tamperedData, err := json.Marshal(c)
	coretest.RequireNoError(t, err, "Marshal tampered")
	tamperedPayload := base64.RawURLEncoding.EncodeToString(tamperedData)

	// 3. Construct tampered cursor with original signature
	tamperedCursor := tamperedPayload + "." + sig

	// 4. Decode should fail signature check
	_, err = d.DecodeCursor(tamperedCursor)
	require.Error(t, err, "expected error for tampered cursor, got nil")
	assert.Contains(t, err.Error(), "signature mismatch",
		"expected signature mismatch error")
}

func TestLegacyCursor(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	// Create a legacy cursor (base64 json only, no signature)
	c := db.SessionCursor{
		EndedAt: coretest.TsZero,
		ID:      "s1",
		Total:   100, // Should be ignored
	}
	data, err := json.Marshal(c)
	coretest.RequireNoError(t, err, "Marshal legacy")
	legacy := base64.RawURLEncoding.EncodeToString(data)

	// Decode
	got, err := d.DecodeCursor(legacy)
	coretest.RequireNoError(t, err, "DecodeCursor legacy")

	// Verify ID/EndedAt are preserved
	assert.Equal(t, "s1", got.ID, "ID")
	// Verify Total is ZEROED out
	assert.Equal(t, 0, got.Total, "Total")
}

func TestCursorSecretConcurrency(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	const goroutines = 8
	const iterations = 100

	var wg sync.WaitGroup
	wg.Add(goroutines)

	for i := range goroutines {
		go func(id int) {
			defer wg.Done()
			for j := range iterations {
				switch id % 3 {
				case 0:
					secret := fmt.Appendf(
						nil, "secret-%d-%d", id, j,
					)
					d.SetCursorSecret(secret)
				case 1:
					_, err := d.EncodeCursor(db.SessionCursor{
						EndedAt: coretest.TsZero,
						ID:      fmt.Sprintf("s-%d-%d", id, j),
						Total:   42,
					})
					assert.NoError(t, err)
				case 2:
					encoded, err := d.EncodeCursor(db.SessionCursor{
						EndedAt: coretest.TsZero, ID: "s1",
					})
					assert.NoError(t, err)
					// Decode may fail if secret rotated
					// between encode and decode; that's OK.
					_, err = d.DecodeCursor(encoded)
					if err != nil {
						assert.ErrorIs(t, err, ErrInvalidCursor,
							"unexpected DecodeCursor error")
					}
				}
			}
		}(i)
	}

	wg.Wait()
}

func TestSetCursorSecretDefensiveCopy(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	secret := []byte("my-secret-key-for-testing-copy!!")
	d.SetCursorSecret(secret)

	encoded, err := d.EncodeCursor(db.SessionCursor{EndedAt: coretest.TsZero, ID: "s1"})
	require.NoError(t, err)

	// Mutate the original slice — should not affect the DB.
	for i := range secret {
		secret[i] = 0
	}

	_, err = d.DecodeCursor(encoded)
	require.NoError(t, err,
		"DecodeCursor failed after caller mutated secret")
}

func TestGetAgentsExcludesEmptyAgent(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	// Insert sessions with various agent values.
	coretest.InsertSession(t, d.DB, "s1", "proj",
		func(s *db.Session) { s.Agent = "claude" })
	coretest.InsertSession(t, d.DB, "s2", "proj",
		func(s *db.Session) { s.Agent = "cursor" })
	coretest.InsertSession(t, d.DB, "s3", "proj",
		func(s *db.Session) { s.Agent = "" })

	agents, err := d.GetAgents(t.Context(), false, false)
	require.NoError(t, err, "GetAgents")

	for _, a := range agents {
		assert.NotEmpty(t, a.Name, "GetAgents returned empty agent name")
	}
	assert.Len(t, agents, 2, "len")
}

func TestGetAgentsEmptyResultSerializesAsArray(t *testing.T) {
	t.Parallel()
	d := testDB(t)

	agents, err := d.GetAgents(t.Context(), false, false)
	require.NoError(t, err, "GetAgents")
	require.NotNil(t, agents, "GetAgents returned nil, want empty slice")
	assert.Empty(t, agents, "len")

	b, err := json.Marshal(agents)
	require.NoError(t, err, "json.Marshal")
	assert.Equal(t, "[]", string(b), "JSON")
}

func TestRestoreSession(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "s1", "p")

	t.Run("restore non-trashed returns 0", func(t *testing.T) {
		n, err := d.RestoreSession(ctx, "s1")
		coretest.RequireNoError(t, err, "RestoreSession")
		assert.Equal(t, int64(0), n, "rows affected")
	})

	t.Run("restore non-existent returns 0", func(t *testing.T) {
		n, err := d.RestoreSession(ctx, "no-such-session")
		coretest.RequireNoError(t, err, "RestoreSession")
		assert.Equal(t, int64(0), n, "rows affected")
	})

	t.Run("restore trashed returns 1", func(t *testing.T) {
		coretest.RequireNoError(t, d.SoftDeleteSession(ctx, "s1"), "SoftDeleteSession")

		// Should not appear in filtered list queries.
		f := coretest.FilterWith(func(f *db.SessionFilter) {})
		page, err := d.ListSessions(ctx, f)
		coretest.RequireNoError(t, err, "ListSessions")
		require.Empty(t, page.Sessions,
			"soft-deleted session should not appear in list")

		// Should appear in trash list.
		trashed, err := d.ListTrashedSessions(ctx)
		coretest.RequireNoError(t, err, "ListTrashedSessions")
		require.Len(t, trashed, 1, "trash count =")

		n, err := d.RestoreSession(ctx, "s1")
		coretest.RequireNoError(t, err, "RestoreSession")
		assert.Equal(t, int64(1), n, "rows affected")

		// Should appear in list again.
		page, err = d.ListSessions(ctx, f)
		coretest.RequireNoError(t, err, "ListSessions")
		require.Len(t, page.Sessions, 1,
			"restored session should appear in list")
	})
}

func TestMetadataQueriesExcludeTrashed(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()

	coretest.InsertSession(t, d.DB, "s1", "proj-a", func(s *db.Session) {
		s.Agent = "claude"
		s.Machine = "laptop"
	})
	coretest.InsertSession(t, d.DB, "s2", "proj-b", func(s *db.Session) {
		s.Agent = "codex"
		s.Machine = "desktop"
	})

	// Before trashing: both projects, agents, machines visible.
	projects, err := d.GetProjects(ctx, false, false)
	coretest.RequireNoError(t, err, "GetProjects before trash")
	require.Len(t, projects, 2, "projects before trash:")

	agents, err := d.GetAgents(ctx, false, false)
	coretest.RequireNoError(t, err, "GetAgents before trash")
	require.Len(t, agents, 2, "agents before trash:")

	machines, err := d.GetMachines(ctx, false, false)
	coretest.RequireNoError(t, err, "GetMachines before trash")
	require.Len(t, machines, 2, "machines before trash:")

	// Soft-delete s2: its project/agent/machine should disappear.
	coretest.RequireNoError(t, d.SoftDeleteSession(ctx, "s2"), "soft delete s2")

	projects, err = d.GetProjects(ctx, false, false)
	coretest.RequireNoError(t, err, "GetProjects after trash")
	require.Len(t, projects, 1, "projects after trash:")
	assert.Equal(t, "proj-a", projects[0].Name, "project name")

	agents, err = d.GetAgents(ctx, false, false)
	coretest.RequireNoError(t, err, "GetAgents after trash")
	require.Len(t, agents, 1, "agents after trash:")
	assert.Equal(t, "claude", agents[0].Name, "agent name")

	machines, err = d.GetMachines(ctx, false, false)
	coretest.RequireNoError(t, err, "GetMachines after trash")
	require.Len(t, machines, 1, "machines after trash:")
	assert.Equal(t, "laptop", machines[0], "machine")
}

// TestMigration_TerminationStatusColumn simulates upgrading from a
// pre-termination_status schema. Drops the column and its index from
// a freshly-opened DB, reopens, and verifies the migration restores
// both without losing existing session data.
func TestMigration_TerminationStatusColumn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "test.db")

	d := coretest.OpenUnmanaged(t, path, "initial migration db")
	coretest.InsertSession(t, d, "s1", "proj")
	d.Close()

	conn, err := sql.Open("sqlite3", path)
	coretest.RequireNoError(t, err, "raw open")

	// SQLite supports DROP COLUMN as of 3.35; the in-tree driver is
	// recent enough. Drop the indexes and the triggers that reference the
	// column first since SQLite blocks dropping a column referenced by an
	// index or a trigger.
	_, err = conn.ExecContext(t.Context(), `DROP INDEX IF EXISTS idx_sessions_termination_status;
		DROP INDEX idx_sessions_message_count;
		DROP INDEX idx_sessions_parent;
		DROP INDEX idx_sessions_agent;
		DROP INDEX idx_sessions_machine;
		DROP INDEX idx_sessions_project_git_branch`)
	coretest.RequireNoError(t, err, "drop termination_status indexes")
	_, err = conn.ExecContext(t.Context(), `DROP TRIGGER IF EXISTS artifact_sessions_update_queue`)
	coretest.RequireNoError(t, err, "drop artifact_sessions_update_queue trigger")
	_, err = conn.ExecContext(t.Context(), db.UsageChangeJournalTriggerDropsSQL)
	coretest.RequireNoError(t, err, "drop usage change journal triggers")
	_, err = conn.ExecContext(t.Context(), `DROP TRIGGER IF EXISTS trg_dashboard_sessions_update`)
	coretest.RequireNoError(t, err, "drop dashboard sessions update trigger")
	_, err = conn.ExecContext(t.Context(), `ALTER TABLE sessions DROP COLUMN termination_status`)
	coretest.RequireNoError(t, err, "drop termination_status column")

	// Verify column and index are gone, and the row survived.
	var count int
	err = conn.QueryRowContext(t.Context(),
		`SELECT count(*) FROM pragma_table_info('sessions')
		 WHERE name = 'termination_status'`,
	).Scan(&count)
	coretest.RequireNoError(t, err, "verify column removed")
	require.Equal(t, 0, count,
		"expected termination_status column to be absent")
	err = conn.QueryRowContext(t.Context(),
		`SELECT count(*) FROM sqlite_master
		 WHERE type='index' AND name='idx_sessions_termination_status'`,
	).Scan(&count)
	coretest.RequireNoError(t, err, "verify index removed")
	require.Equal(t, 0, count,
		"expected termination_status index to be absent")
	var sessCount int
	err = conn.QueryRowContext(t.Context(), `SELECT count(*) FROM sessions`).Scan(&sessCount)
	coretest.RequireNoError(t, err, "count sessions pre-migration")
	require.Equal(t, 1, sessCount, "expected 1 session row, got")

	// Force the migration path: bump user_version down so Open()
	// re-runs the ADD COLUMN / CREATE INDEX steps.
	_, err = conn.ExecContext(t.Context(), `PRAGMA user_version = 0`)
	coretest.RequireNoError(t, err, "reset user_version")
	conn.Close()

	d2Core, err := db.Open(t.Context(), path)
	d2 := New(d2Core)
	coretest.RequireNoError(t, err, "reopen after migration")
	defer d2.Close()

	// Column and index restored, row preserved.
	err = d2.Reader().QueryRow(t.Context(),
		`SELECT count(*) FROM pragma_table_info('sessions')
		 WHERE name = 'termination_status'`,
	).Scan(&count)
	coretest.RequireNoError(t, err, "verify column added")
	require.Equal(t, 1, count,
		"expected termination_status column after migration")
	err = d2.Reader().QueryRow(t.Context(),
		`SELECT count(*) FROM sqlite_master
		 WHERE type='index' AND name='idx_sessions_termination_status'`,
	).Scan(&count)
	coretest.RequireNoError(t, err, "verify index added")
	require.Equal(t, 1, count,
		"expected termination_status index after migration")

	sessions, err := d2.ListSessions(t.Context(), db.SessionFilter{})
	coretest.RequireNoError(t, err, "list sessions")
	require.Len(t, sessions.Sessions, 1,
		"expected 1 session 's1' after migration, got %v",
		sessions.Sessions)
	require.Equal(t, "s1", sessions.Sessions[0].ID,
		"expected session id 's1' after migration, got %v",
		sessions.Sessions)
	if sessions.Sessions[0].TerminationStatus != nil {
		assert.Failf(t, "termination_status not NULL",
			"expected NULL termination_status after migration, got %q",
			*sessions.Sessions[0].TerminationStatus)
	}
}

func TestTrashListsAllSessionsWithParentBeforeSubagents(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	_, err := d.Writer().ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 510)
		INSERT INTO sessions (id, project, machine, agent, message_count, parent_session_id, relationship_type)
		SELECT 'a-' || i, 'proj', 'local', 'claude', 1, 'root', 'subagent' FROM n`)
	require.NoError(t, err)
	coretest.InsertSession(t, d.DB, "root", "proj")
	require.NoError(t, d.SoftDeleteSession(ctx, "root"))
	trashed, err := d.ListTrashedSessions(ctx)
	require.NoError(t, err)
	require.Len(t, trashed, 511)
	assert.Equal(t, "root", trashed[0].ID)
}
