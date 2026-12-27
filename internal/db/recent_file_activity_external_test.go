package db_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/signals"
)

func editMessage(sessionID string, ordinal int, filePath, ts string) db.Message {
	return db.Message{
		SessionID:     sessionID,
		Ordinal:       ordinal,
		Role:          "assistant",
		Content:       "[Edit: " + filePath + "]",
		ContentLength: 10,
		Timestamp:     ts,
		HasToolUse:    true,
		ToolCalls: []db.ToolCall{
			{
				SessionID: sessionID,
				ToolName:  "Edit",
				Category:  "Edit",
				FilePath:  filePath,
				CallIndex: 0,
			},
		},
	}
}

func TestRecentFileActivityGroupingAndOrdering(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()

	// projA: edits config.go twice (newer ts), projB: edits config.go once.
	dbtest.SeedSessionWithMessages(t, d, "sA1", "projA", []db.Message{
		editMessage("sA1", 1, "config.go", "2026-06-24T10:00:00Z"),
		editMessage("sA1", 2, "config.go", "2026-06-24T12:00:00Z"),
	})
	dbtest.SeedSessionWithMessages(t, d, "sB1", "projB", []db.Message{
		editMessage("sB1", 1, "config.go", "2026-06-24T11:00:00Z"),
	})

	res, err := d.RecentFileActivity(ctx, db.RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, res.Files, 2, "same relative path in two projects = 2 rows")
	// Most recent group first: projA (12:00) before projB (11:00).
	assert.Equal(t, "projA", res.Files[0].Project)
	assert.Equal(t, "config.go", res.Files[0].FilePath)
	assert.Equal(t, 2, res.Files[0].CallCount)
	assert.Equal(t, "projB", res.Files[1].Project)
	assert.Equal(t, "config.go", res.Files[1].FilePath)
	assert.Equal(t, 1, res.Files[1].CallCount)
	assert.False(t, res.HasMore)
}

func TestRecentFileActivityOrdersWithinOneSecond(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()

	dbtest.SeedSessionWithMessages(t, d, "s000", "proj", []db.Message{editMessage("s000", 1, "shared.go", "2026-06-24T10:00:02Z")})
	dbtest.SeedSessionWithMessages(t, d, "s310", "proj", []db.Message{editMessage("s310", 1, "shared.go", "2026-06-24T10:00:02.31Z")})
	dbtest.SeedSessionWithMessages(t, d, "s319", "proj", []db.Message{editMessage("s319", 1, "shared.go", "2026-06-24T10:00:02.319Z")})
	dbtest.SeedSessionWithMessages(t, d, "s500", "proj", []db.Message{editMessage("s500", 1, "shared.go", "2026-06-24T10:00:02.5Z")})
	dbtest.SeedSessionWithMessages(t, d, "other", "proj", []db.Message{editMessage("other", 1, "other.go", "2026-06-24T10:00:02.4Z")})

	res, err := d.RecentFileActivity(ctx, db.RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, res.Files, 2)
	shared := res.Files[0]
	assert.Equal(t, "shared.go", shared.FilePath)
	assert.Equal(t, "s500", shared.LastSessionID)
	assert.Equal(t, "2026-06-24T10:00:02.5Z", shared.LastActivityAt)
	var order []string
	for _, c := range shared.Calls {
		order = append(order, c.SessionID)
	}
	assert.Equal(t, []string{"s500", "s319", "s310", "s000"}, order)
}

func TestRecentFileActivityExcludesTrash(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()

	dbtest.SeedSessionWithMessages(t, d, "sLive", "proj", []db.Message{editMessage("sLive", 1, "main.go", "2026-06-24T10:00:00Z")})
	dbtest.SeedSessionWithMessages(t, d, "sDead", "proj", []db.Message{editMessage("sDead", 1, "deleted.go", "2026-06-24T11:00:00Z")})
	require.NoError(t, d.SoftDeleteSession(ctx, "sDead"))

	res, err := d.RecentFileActivity(ctx, db.RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, res.Files, 1, "trashed session's edits must be excluded")
	assert.Equal(t, "main.go", res.Files[0].FilePath)
}

func TestRecentFileActivitySearchFilter(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()

	paths := []string{
		"internal/db/Recent.go", "internal/server/handler.go",
		"docs/café.md", "docs/cafe.md", "docs/κόσμος.md", "docs/Kelvin.md",
		"été/report_12%.csv", "été/reporta12%.csv", "été/report_129.csv",
		"docs/ſet.md", "docs/key.md",
	}
	msgs := make([]db.Message, len(paths))
	for i, path := range paths {
		msgs[i] = editMessage("s1", i, path, "2026-06-24T10:00:00Z")
	}
	dbtest.SeedSessionWithMessages(t, d, "s1", "proj", msgs)

	for _, search := range []string{"cafe", "CAFÉ"} {
		res, err := d.RecentFileActivity(ctx, db.RecentFileActivityParams{Search: search})
		require.NoError(t, err)
		require.Len(t, res.Files, 2, "accented and plain spellings match %q", search)
	}

	for _, tc := range []struct{ search, want string }{
		{"recent", "internal/db/Recent.go"},
		{"server/", "internal/server/handler.go"},
		{"ΚΌΣΜΟΣ", "docs/κόσμος.md"},
		{"KELVIN", "docs/Kelvin.md"},
		{"set", "docs/ſet.md"},
		{"Key", "docs/key.md"},
		{"report_12%", "été/report_12%.csv"},
		{"ÉTÉ/report_12%", "été/report_12%.csv"},
	} {
		t.Run(tc.search, func(t *testing.T) {
			res, err := d.RecentFileActivity(ctx, db.RecentFileActivityParams{Search: tc.search})
			require.NoError(t, err)
			require.Len(t, res.Files, 1)
			assert.Equal(t, tc.want, res.Files[0].FilePath)
		})
	}

	// Project and search compose.
	dbtest.SeedSessionWithMessages(t, d, "s5", "other", []db.Message{editMessage("s5", 1, "internal/db/Recent.go", "2026-06-24T06:00:00Z")})
	res, err := d.RecentFileActivity(ctx, db.RecentFileActivityParams{Project: "proj", Search: "recent"})
	require.NoError(t, err)
	require.Len(t, res.Files, 1, "project and search both apply")
	assert.Equal(t, "proj", res.Files[0].Project)
}

func TestRecentFileActivityTruncationAndHasMore(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()

	// Three distinct files in same project.
	dbtest.SeedSessionWithMessages(t, d, "s1", "proj", []db.Message{editMessage("s1", 1, "a.go", "2026-06-24T10:00:00Z")})
	dbtest.SeedSessionWithMessages(t, d, "s2", "proj", []db.Message{editMessage("s2", 1, "b.go", "2026-06-24T09:00:00Z")})
	dbtest.SeedSessionWithMessages(t, d, "s3", "proj", []db.Message{editMessage("s3", 1, "c.go", "2026-06-24T08:00:00Z")})

	// Limit=2: HasMore should be true, only 2 files returned.
	res, err := d.RecentFileActivity(ctx, db.RecentFileActivityParams{Limit: 2})
	require.NoError(t, err)
	assert.Len(t, res.Files, 2, "only Limit files should be returned")
	assert.True(t, res.HasMore, "HasMore should be true when more files exist")

	// MaxCallsPerFile=1 with a file that has 2 edits => CallsTruncated.
	dbtest.SeedMessages(t, d, editMessage("s1", 2, "a.go", "2026-06-24T11:00:00Z"))
	res2, err := d.RecentFileActivity(ctx, db.RecentFileActivityParams{MaxCallsPerFile: 1})
	require.NoError(t, err)
	var found bool
	for _, f := range res2.Files {
		if f.FilePath == "a.go" {
			assert.True(t, f.CallsTruncated, "a.go has 2 edits, MaxCallsPerFile=1 => truncated")
			assert.Len(t, f.Calls, 1, "only 1 edit inlined")
			found = true
		}
	}
	assert.True(t, found, "a.go should appear in result")
}

func TestRecentFileActivityNullTimestampsSortLast(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()

	// File with a real timestamp.
	dbtest.SeedSessionWithMessages(t, d, "sReal", "proj", []db.Message{editMessage("sReal", 1, "real.go", "2026-06-24T10:00:00Z")})
	// File with a null timestamp (empty string maps to NULL in INSERT path).
	dbtest.SeedSessionWithMessages(t, d, "sNull", "proj", []db.Message{editMessage("sNull", 1, "null.go", "")})

	res, err := d.RecentFileActivity(ctx, db.RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, res.Files, 2, "both files should appear")
	// real.go (has timestamp) should sort before null.go (NULL timestamp).
	assert.Equal(t, "real.go", res.Files[0].FilePath, "timestamped file first")
	assert.Equal(t, "null.go", res.Files[1].FilePath, "null-timestamp file last")
}

func TestRecentFileActivityTieByCallIndex(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()

	// Same session, same ordinal, two Edit calls: callIndex 1 and 0.
	// Higher call_index (1) should rank first (rn=1).
	dbtest.SeedSessionWithMessages(t, d, "sTie", "proj", []db.Message{{
		SessionID:     "sTie",
		Ordinal:       1,
		Role:          "assistant",
		Content:       "[Edit: tie.go x2]",
		ContentLength: 17,
		Timestamp:     "2026-06-24T10:00:00Z",
		HasToolUse:    true,
		ToolCalls: []db.ToolCall{
			{
				SessionID: "sTie", ToolName: "Edit", Category: "Edit",
				FilePath: "tie.go", CallIndex: 0,
			},
			{
				SessionID: "sTie", ToolName: "Edit", Category: "Edit",
				FilePath: "tie.go", CallIndex: 1,
			},
		},
	}})

	res, err := d.RecentFileActivity(ctx, db.RecentFileActivityParams{MaxCallsPerFile: 5})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	require.Len(t, res.Files[0].Calls, 2, "both edits inlined")
	// The first entry in Calls must have the higher call_index.
	assert.Equal(t, 1, res.Files[0].Calls[0].CallIndex, "higher call_index ranks first")
	assert.Equal(t, 0, res.Files[0].Calls[1].CallIndex)
}

func TestRecentFileActivityFileGroupTieByCallIndex(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()

	// One message edits two files at the same timestamp/ordinal. The later
	// tool call (call_index 1) must rank its file ahead, even though its path
	// sorts lexically lower. Guards the file_page last_call_index tie-breaker.
	dbtest.SeedSessionWithMessages(t, d, "sGroup", "proj", []db.Message{{
		SessionID:     "sGroup",
		Ordinal:       1,
		Role:          "assistant",
		Content:       "[Edit: zzz.go then aaa.go]",
		ContentLength: 26,
		Timestamp:     "2026-06-24T10:00:00Z",
		HasToolUse:    true,
		ToolCalls: []db.ToolCall{
			{
				SessionID: "sGroup", ToolName: "Edit", Category: "Edit",
				FilePath: "zzz.go",
			},
			{
				SessionID: "sGroup", ToolName: "Edit", Category: "Edit",
				FilePath: "aaa.go",
			},
		},
	}})

	res, err := d.RecentFileActivity(ctx, db.RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, res.Files, 2)
	assert.Equal(t, "aaa.go", res.Files[0].FilePath, "later call_index file first")
	assert.Equal(t, "zzz.go", res.Files[1].FilePath)
}

func TestRecentFileActivityFingerprint(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	m1 := editMessage("s1", 1, "a.go", "2026-06-24T10:00:00Z")
	m1.ToolCalls[0].ToolUseID = "same"
	m1.ToolCalls[0].InputJSON = `{"text":"one"}`
	m2 := editMessage("s1", 2, "a.go", "2026-06-24T11:00:00Z")
	m2.ToolCalls[0].ToolUseID = "same"
	m2.ToolCalls[0].InputJSON = `{"text":"two"}`
	dbtest.SeedSessionWithMessages(t, d, "s1", "proj", []db.Message{m1, m2})

	res, err := d.RecentFileActivity(t.Context(), db.RecentFileActivityParams{})
	require.NoError(t, err)
	require.Len(t, res.Files, 1)
	require.Len(t, res.Files[0].Calls, 2)
	calls := res.Files[0].Calls
	assert.Equal(t, "same", calls[0].ToolUseID)
	assert.Equal(t, calls[0].ToolUseID, calls[1].ToolUseID)
	assert.Equal(t, (signals.ToolCallRow{ToolName: "Edit", InputJSON: `{"text":"two"}`}).Fingerprint(), calls[0].CallFingerprint)
	assert.Equal(t, (signals.ToolCallRow{ToolName: "Edit", InputJSON: `{"text":"one"}`}).Fingerprint(), calls[1].CallFingerprint)
	assert.NotEqual(t, calls[0].CallFingerprint, calls[1].CallFingerprint)
}

func TestRecentFileActivityRecordedDirectories(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()
	dbtest.SeedSessionWithMessages(t, d, "one", "proj", []db.Message{editMessage("one", 1, "package.json", "2026-06-24T10:00:00Z")}, func(s *db.Session) { s.Cwd = "/proj/one" })
	dbtest.SeedSessionWithMessages(t, d, "two", "proj", []db.Message{editMessage("two", 1, "package.json", "2026-06-24T11:00:00Z")}, func(s *db.Session) { s.Cwd = "/proj/two" })
	dbtest.SeedSessionWithMessages(t, d, "absolute", "proj", []db.Message{editMessage("absolute", 1, "/proj/one/package.json", "2026-06-24T12:00:00Z")}, func(s *db.Session) { s.Cwd = "/proj/absolute" })

	page, err := d.RecentFileActivity(ctx, db.RecentFileActivityParams{Limit: 1})
	require.NoError(t, err)
	require.Len(t, page.Files, 1)
	assert.True(t, page.HasMore)
	file := page.Files[0]
	assert.Equal(t, "/proj/one/package.json", file.FilePath)
	assert.Equal(t, 2, file.CallCount)
	assert.Equal(t, 2, file.SessionCount)
	require.Len(t, file.Calls, 2)
	assert.Equal(t, "absolute", file.Calls[0].SessionID)
	assert.Equal(t, "one", file.Calls[1].SessionID)

	page, err = d.RecentFileActivity(ctx, db.RecentFileActivityParams{Search: "/proj/two/"})
	require.NoError(t, err)
	require.Len(t, page.Files, 1)
	assert.Equal(t, "/proj/two/package.json", page.Files[0].FilePath)
	assert.Equal(t, 1, page.Files[0].CallCount)
}

func TestRecentFileActivityFullWindowsSearch(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()
	dbtest.SeedSessionWithMessages(t, d, "win", "proj", []db.Message{editMessage("win", 1, "src/App.tsx", "2026-06-24T11:00:00Z")}, func(s *db.Session) { s.Cwd = `C:\Work` })

	page, err := d.RecentFileActivity(ctx, db.RecentFileActivityParams{Search: `c:\work\src\app.tsx`})
	require.NoError(t, err)
	require.Len(t, page.Files, 1)
	assert.Equal(t, "C:/Work/src/App.tsx", page.Files[0].FilePath)
}

func TestRecentFileActivityWindowsPath(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()
	dbtest.SeedSessionWithMessages(t, d, "older", "proj", []db.Message{editMessage("older", 1, "c:/work/src/app.tsx", "2026-06-24T10:00:00Z")})
	dbtest.SeedSessionWithMessages(t, d, "newer", "proj", []db.Message{editMessage("newer", 1, `src\App.tsx`, "2026-06-24T11:00:00Z")}, func(s *db.Session) { s.Cwd = `C:\Work` })

	page, err := d.RecentFileActivity(ctx, db.RecentFileActivityParams{Search: `src\App.tsx`})
	require.NoError(t, err)
	require.Len(t, page.Files, 1)
	assert.Equal(t, "C:/Work/src/App.tsx", page.Files[0].FilePath)
	assert.Equal(t, 2, page.Files[0].CallCount)
	assert.Len(t, page.Files[0].Calls, 2)
}

func TestRecentFileActivityLiteralBackslash(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()
	dbtest.SeedSessionWithMessages(t, d, "unix", "proj", []db.Message{
		editMessage("unix", 1, `a\b.go`, "2026-06-24T10:00:00Z"),
		editMessage("unix", 2, "a/b.go", "2026-06-24T11:00:00Z"),
	}, func(s *db.Session) { s.Cwd = "/repo" })
	dbtest.SeedSessionWithMessages(t, d, "unknown", "proj", []db.Message{editMessage("unknown", 1, `src\app.py`, "2026-06-24T12:00:00Z")})

	page, err := d.RecentFileActivity(ctx, db.RecentFileActivityParams{Search: `a\b.go`})
	require.NoError(t, err)
	require.Len(t, page.Files, 1)
	assert.Equal(t, `/repo/a\b.go`, page.Files[0].FilePath)
	page, err = d.RecentFileActivity(ctx, db.RecentFileActivityParams{Search: `src\app.py`})
	require.NoError(t, err)
	require.Len(t, page.Files, 1)
	assert.Equal(t, `src\app.py`, page.Files[0].FilePath)
}

func TestRecentFileActivitySearchIncludesAbsoluteEdits(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	ctx := t.Context()
	dbtest.SeedSessionWithMessages(t, d, "other-absolute", "other", []db.Message{editMessage("other-absolute", 1, "/proj/a.go", "2026-06-24T12:00:00Z")})
	dbtest.SeedSessionWithMessages(t, d, "relative", "proj", []db.Message{editMessage("relative", 1, "../a.go", "2026-06-24T10:00:00Z")}, func(s *db.Session) { s.Cwd = "/proj/sub" })
	dbtest.SeedSessionWithMessages(t, d, "absolute", "proj", []db.Message{editMessage("absolute", 1, "/proj/a.go", "2026-06-24T11:00:00Z")})

	page, err := d.RecentFileActivity(ctx, db.RecentFileActivityParams{Search: "../"})
	require.NoError(t, err)
	require.Len(t, page.Files, 1)
	file := page.Files[0]
	assert.Equal(t, "/proj/a.go", file.FilePath)
	assert.Equal(t, 2, file.CallCount)
	assert.Equal(t, 2, file.SessionCount)
	assert.Equal(t, "2026-06-24T11:00:00Z", file.LastActivityAt)
	require.Len(t, file.Calls, 2)
	assert.Equal(t, "absolute", file.Calls[0].SessionID)
	assert.Equal(t, "relative", file.Calls[1].SessionID)
}

func TestResolveRecordedPathLiteralTilde(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "/repo/~/.config/app", db.ResolveRecordedPath("~/.config/app", "/repo"))
	assert.Equal(t, "c:/repo/~/.config/app", db.ResolveRecordedPath("~/.config/app", "C:/repo"))
}
