package sync

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/codex"
	"go.kenn.io/agentsview/internal/sync/syncfixture"
	"go.kenn.io/agentsview/internal/testjsonl"
)

// Codex thread/revert writes rollout-<ts>-<thread>_<rollout>.jsonl into the
// dated folder of the undo. Its session_meta keeps the thread id and names the
// rollout it builds on in history_base. Each file is its own session, linked to
// its base as a continuation.

const (
	otherThreadID = "66666666-6666-4666-8666-666666666666"
)

// paginationSessionID is the session id of file page: the thread for page 0,
// else the thread's revert page for PaginationRollouts[page].
func paginationSessionID(page int) string {
	if page == 0 {
		return "codex:" + syncfixture.PaginationThread
	}
	return "codex:" + syncfixture.PaginationThread + "_" + syncfixture.PaginationRollouts[page]
}

// paginationParent is the parent a page names: the thread when every page
// bases on it (direct), else the previous page.
func paginationParent(page int, previousRollout bool) string {
	if page == 0 {
		return ""
	}
	if previousRollout {
		return paginationSessionID(page - 1)
	}
	return paginationSessionID(0)
}

// writeCodexLegacyUsagePage writes page with the older header, whose id is the
// page's own rollout. Page 0 is the thread and has no older shape.
func writeCodexLegacyUsagePage(t *testing.T, root string, page int, crossDay, previousRollout bool) string {
	t.Helper()
	return syncfixture.WriteCodexUsagePageAs(t, root, page, crossDay, previousRollout, true)
}

// assertCodexPaginationUsage checks that each file's session holds its own two
// messages and parent, and that daily usage counts each file's tokens once.
func assertCodexPaginationUsage(t *testing.T, database *db.DB, pages int, previousRollout bool) {
	t.Helper()
	want := make(map[string]int)
	for page := range pages {
		id := paginationSessionID(page)
		messages, err := database.GetAllMessages(t.Context(), id)
		require.NoError(t, err)
		if assert.Len(t, messages, 2, "messages of %s", id) {
			assert.Equal(t, fmt.Sprintf("Request %d", page), messages[0].Content)
		}
		sess, err := database.GetSession(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, sess, "session %s", id)
		if parent := paginationParent(page, previousRollout); parent != "" {
			require.NotNil(t, sess.ParentSessionID, "parent of %s", id)
			assert.Equal(t, parent, *sess.ParentSessionID)
			assert.Equal(t, "continuation", sess.RelationshipType)
		} else {
			assert.Nil(t, sess.ParentSessionID, "the thread's own rollout has no parent")
		}
		want[fmt.Sprintf("2026-09-%02d", 24+page)] = (page + 1) * 10
	}
	got, total := syncfixture.DailyOutputTokens(t, database)
	assert.Equal(t, want, got, "Usage must retain the original dates without double-counting")
	assert.Equal(t, pages*(pages+1)*5, total)
}

func newCodexRevertEngine(t *testing.T, database *db.DB, roots ...string) *Engine {
	t.Helper()
	engine := NewEngine(t.Context(), database, EngineConfig{
		AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: roots},
		Machine:   "local",
	})
	t.Cleanup(engine.Close)
	return engine
}

func messageContents(t *testing.T, database *db.DB, id string) []string {
	t.Helper()
	messages, err := database.GetAllMessages(t.Context(), id)
	require.NoError(t, err)
	texts := make([]string, 0, len(messages))
	for _, m := range messages {
		texts = append(texts, m.Content)
	}
	return texts
}

func TestCodexRevertPagesFormATree(t *testing.T) {
	t.Parallel()
	const (
		pageA = "22222222-2222-4222-8222-222222222222"
		pageB = "33333333-3333-4333-8333-333333333333"
		pageC = "44444444-4444-4444-8444-444444444444"
	)
	root := t.TempDir()
	turn := func(ts, prompt, reply string, output int) []string {
		return []string{
			fmt.Sprintf(`{"type":"turn_context","timestamp":%q,"payload":{"model":"gpt-5","turn_id":%q}}`, ts, prompt),
			syncfixture.CodexUserEntryJSON(ts, prompt),
			syncfixture.CodexAssistantEntryJSON(ts, reply),
			syncfixture.CodexTokenCountJSON(ts, output*10, output),
		}
	}
	head := []string{testjsonl.CodexSessionMetaWithFieldsJSON(
		syncfixture.PaginationThread, "/work/project", "codex_cli_rs", "2026-09-01T10:00:00Z",
		map[string]any{"history_mode": "paginated"})}
	head = append(head, turn("2026-09-01T10:00:01Z", "turn 1", "reply 1", 1)...)
	head = append(head, turn("2026-09-01T10:00:02Z", "turn 2", "reply 2", 2)...)
	head = append(head, turn("2026-09-01T10:00:03Z", "turn 3", "reply 3", 4)...)
	syncfixture.WriteCodexRollout(t, root, "01", "rollout-2026-09-01T10-00-00-"+syncfixture.PaginationThread+".jsonl",
		testjsonl.JoinJSONL(head...))
	// Page A undoes turn 3, page B undoes turns 2 and 3; both base on the head.
	syncfixture.WriteCodexRollout(t, root, "01", "rollout-2026-09-01T11-00-00-"+syncfixture.PaginationThread+"_"+pageA+".jsonl",
		testjsonl.JoinJSONL(append([]string{syncfixture.CodexRevertMeta("2026-09-01T11:00:00Z", syncfixture.PaginationThread, 7)},
			turn("2026-09-01T11:00:01Z", "page A turn", "page A reply", 8)...)...))
	syncfixture.WriteCodexRollout(t, root, "02", "rollout-2026-09-02T11-00-00-"+syncfixture.PaginationThread+"_"+pageB+".jsonl",
		testjsonl.JoinJSONL(append([]string{syncfixture.CodexRevertMeta("2026-09-02T11:00:00Z", syncfixture.PaginationThread, 4)},
			turn("2026-09-02T11:00:01Z", "page B turn", "page B reply", 16)...)...))
	// Page C reverts to before the first turn and has no base.
	syncfixture.WriteCodexRollout(t, root, "03", "rollout-2026-09-03T11-00-00-"+syncfixture.PaginationThread+"_"+pageC+".jsonl",
		testjsonl.JoinJSONL(append([]string{syncfixture.CodexRevertMeta("2026-09-03T11:00:00Z", "", 0)},
			turn("2026-09-03T11:00:01Z", "page C turn", "page C reply", 32)...)...))

	database := openTestDB(t)
	engine := newCodexRevertEngine(t, database, root)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

	headID := "codex:" + syncfixture.PaginationThread
	assert.Equal(t,
		[]string{"turn 1", "reply 1", "turn 2", "reply 2", "turn 3", "reply 3"},
		messageContents(t, database, headID),
		"the head keeps the undone turns")
	for _, tc := range []struct{ rollout, label string }{{pageA, "A"}, {pageB, "B"}, {pageC, "C"}} {
		id := headID + "_" + tc.rollout
		assert.Equal(t,
			[]string{"page " + tc.label + " turn", "page " + tc.label + " reply"},
			messageContents(t, database, id))
		sess, err := database.GetSession(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, sess)
		require.NotNil(t, sess.ParentSessionID)
		assert.Equal(t, headID, *sess.ParentSessionID)
		assert.Equal(t, "continuation", sess.RelationshipType)
	}

	usage, err := database.GetDailyUsage(t.Context(), db.UsageFilter{
		From: "2026-09-01", To: "2026-09-03", Timezone: "UTC",
	})
	require.NoError(t, err)
	assert.Equal(t, 1+2+4+8+16+32, usage.Totals.OutputTokens, "every file's tokens count once")
}

func TestCodexRevertPagesRetainDailyUsage(t *testing.T) {
	t.Parallel()
	for _, layout := range []struct {
		name     string
		crossDay bool
		previous bool
	}{
		{"same_directory_direct", false, false},
		{"cross_directory_direct", true, false},
		{"same_directory_previous", false, true},
		{"cross_directory_previous", true, true},
	} {
		for _, staged := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/staged=%t", layout.name, staged), func(t *testing.T) {
				t.Parallel()
				root := t.TempDir()
				for page := range 3 {
					syncfixture.WriteCodexUsagePage(t, root, page, layout.crossDay, layout.previous)
				}
				database := openTestDB(t)
				cfg := EngineConfig{AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local"}
				if staged {
					cfg.StagedCodexParseMinBytes = 1
				}
				engine := NewEngine(t.Context(), database, cfg)
				t.Cleanup(engine.Close)
				require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
				assertCodexPaginationUsage(t, database, 3, layout.previous)

				// Reconciliation uses streaming discovery; pages stay their own sources.
				require.Zero(t, engine.SyncAllSince(t.Context(), time.Time{}, nil).Failed)
				assertCodexPaginationUsage(t, database, 3, layout.previous)

				path := syncfixture.WriteCodexUsagePage(t, root, 3, layout.crossDay, layout.previous)
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
				assertCodexPaginationUsage(t, database, 4, layout.previous)
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
				assertCodexPaginationUsage(t, database, 4, layout.previous)

				// A removed page keeps its archived session and usage day.
				require.NoError(t, os.Remove(path))
				require.NoError(t, engine.SyncPathsContext(t.Context(), []string{path}))
				assertCodexPaginationUsage(t, database, 4, layout.previous)
				removed, err := database.GetSessionFull(t.Context(), paginationSessionID(3))
				require.NoError(t, err)
				require.NotNil(t, removed)
				assert.NotNil(t, removed.SourceMissingAt, "the removed page is marked source-missing")
			})
		}
	}
}

func TestCodexRevertPageSinceSyncParsesOnlyChangedPage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	old := time.Now().Add(-2 * time.Hour)
	for page := range 3 {
		path := syncfixture.WriteCodexUsagePage(t, root, page, true, true)
		require.NoError(t, os.Chtimes(path, old, old))
	}
	database := openTestDB(t)
	engine := newCodexRevertEngine(t, database, root)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	assertCodexPaginationUsage(t, database, 3, true)
	before := make(map[string]*string)
	for page := range 3 {
		sess, err := database.GetSessionFull(t.Context(), paginationSessionID(page))
		require.NoError(t, err)
		require.NotNil(t, sess)
		require.NotNil(t, sess.LocalModifiedAt)
		before[sess.ID] = sess.LocalModifiedAt
	}

	syncfixture.WriteCodexUsagePage(t, root, 3, true, true)
	stats := engine.SyncAllSince(t.Context(), time.Now().Add(-time.Hour), nil)
	require.Zero(t, stats.Failed)
	assert.Equal(t, 1, stats.Synced, "only the new page is parsed")
	assertCodexPaginationUsage(t, database, 4, true)
	for id, modified := range before {
		sess, err := database.GetSessionFull(t.Context(), id)
		require.NoError(t, err)
		require.NotNil(t, sess)
		assert.Equal(t, modified, sess.LocalModifiedAt, "%s must not be rewritten", id)
	}
}

func TestCodexRevertPageArchiveMoveKeepsOneSession(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	dated := filepath.Join(base, "sessions")
	archived := filepath.Join(base, "archived_sessions")
	require.NoError(t, os.MkdirAll(archived, 0o755))
	syncfixture.WriteCodexUsagePage(t, dated, 0, true, false)
	pagePath := syncfixture.WriteCodexUsagePage(t, dated, 1, true, false)
	pageID := paginationSessionID(1)

	database := openTestDB(t)
	engine := newCodexRevertEngine(t, database, dated, archived)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	assert.Equal(t, pagePath, database.GetSessionFilePath(t.Context(), pageID))

	codexSessionIDs := func() []string {
		t.Helper()
		page, err := database.ListSessions(t.Context(), db.SessionFilter{Agent: "codex", Limit: 50})
		require.NoError(t, err)
		ids := make([]string, 0, len(page.Sessions))
		for _, s := range page.Sessions {
			ids = append(ids, s.ID)
		}
		return ids
	}
	wantIDs := []string{paginationSessionID(0), pageID}

	// Codex archiving moves the page into the flat archived root.
	archivedPath := filepath.Join(archived, filepath.Base(pagePath))
	require.NoError(t, os.Rename(pagePath, archivedPath))
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	assert.ElementsMatch(t, wantIDs, codexSessionIDs())
	assert.Equal(t, archivedPath, database.GetSessionFilePath(t.Context(), pageID))
	assertCodexPaginationUsage(t, database, 2, false)

	// With copies in both roots the dated copy wins.
	content, err := os.ReadFile(archivedPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(pagePath, content, 0o600))
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
	assert.ElementsMatch(t, wantIDs, codexSessionIDs())
	assert.Equal(t, pagePath, database.GetSessionFilePath(t.Context(), pageID))
	sess, err := database.GetSessionFull(t.Context(), pageID)
	require.NoError(t, err)
	require.NotNil(t, sess)
	assert.Nil(t, sess.SourceMissingAt)
	assertCodexPaginationUsage(t, database, 2, false)
}

func TestCodexRevertPageSourceMtimeTracksThePage(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	syncfixture.WriteCodexUsagePage(t, root, 0, true, false)
	pagePath := syncfixture.WriteCodexUsagePage(t, root, 1, true, false)
	database := openTestDB(t)
	engine := newCodexRevertEngine(t, database, root)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

	pageID := paginationSessionID(1)
	before := engine.SourceMtime(t.Context(), pageID)
	require.NotZero(t, before)
	content, err := os.ReadFile(pagePath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(pagePath, append(content, '\n'), 0o600))
	later := time.Now().Add(time.Minute)
	require.NoError(t, os.Chtimes(pagePath, later, later))
	after := engine.SourceMtime(t.Context(), pageID)
	assert.NotEqual(t, before, after, "polling follows the page's own file")
}

func TestSyncPathsCodexIndexEventRefreshesRevertPageName(t *testing.T) {
	t.Parallel()
	const (
		otherThread = "66666666-6666-4666-8666-666666666666"
		otherPage   = "77777777-7777-4777-8777-777777777777"
	)
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	headPath := syncfixture.WriteCodexUsagePage(t, root, 0, true, true)
	page1Path := syncfixture.WriteCodexUsagePage(t, root, 1, true, true)
	page2Path := syncfixture.WriteCodexUsagePage(t, root, 2, true, true)
	syncfixture.WriteCodexRollout(t, root, "24", "rollout-2026-09-24T13-00-00-"+otherThread+".jsonl",
		testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaJSON(otherThread, "/work/project", "codex_cli_rs", "2026-09-24T05:00:00Z"),
			syncfixture.CodexUserEntryJSON("2026-09-24T05:00:01Z", "other thread"),
		))
	syncfixture.WriteCodexRollout(t, root, "24", "rollout-2026-09-24T14-00-00-"+otherThread+"_"+otherPage+".jsonl",
		testjsonl.JoinJSONL(
			testjsonl.CodexSessionMetaWithFieldsJSON(otherThread, "/work/project", "codex_cli_rs", "2026-09-24T06:00:00Z",
				map[string]any{"history_mode": "paginated", "history_base": map[string]any{"thread_id": otherThread}}),
			syncfixture.CodexUserEntryJSON("2026-09-24T06:00:01Z", "other page"),
		))
	indexPath := filepath.Join(home, parser.CodexSessionIndexFilename)
	writeIndex := func(title string, mtime time.Time) {
		t.Helper()
		require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
			`{"id":"%s","thread_name":"%s"}`+"\n"+`{"id":"%s","thread_name":"Other title"}`+"\n",
			syncfixture.PaginationThread, title, otherThread), 0o644))
		require.NoError(t, os.Chtimes(indexPath, mtime, mtime))
		codex.EvictCodexSessionIndex(indexPath)
	}
	writeIndex("Original title", time.Now().Add(-2*time.Hour))

	database := openTestDB(t)
	engine := newCodexRevertEngine(t, database, root)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

	sessionName := func(id string) string {
		t.Helper()
		name, found, err := database.GetSessionName(t.Context(), id)
		require.NoError(t, err)
		require.True(t, found, "session %s", id)
		return name
	}
	threadIDs := []string{paginationSessionID(0), paginationSessionID(1), paginationSessionID(2)}
	otherIDs := []string{"codex:" + otherThread, "codex:" + otherThread + "_" + otherPage}
	for _, id := range threadIDs {
		assert.Equal(t, "Original title", sessionName(id), "pages take the thread's index title")
	}
	for _, id := range otherIDs {
		assert.Equal(t, "Other title", sessionName(id))
	}

	writeIndex("Renamed title", time.Now().Add(-30*time.Minute))
	var classified []string
	for _, f := range engine.classifyCodexIndexPath(t.Context(), indexPath) {
		classified = append(classified, f.Path)
	}
	assert.ElementsMatch(t, []string{headPath, page1Path, page2Path}, classified,
		"a rename reaches the thread's pages and nothing else")

	engine.SyncPaths([]string{indexPath})
	for _, id := range threadIDs {
		assert.Equal(t, "Renamed title", sessionName(id))
	}
	for _, id := range otherIDs {
		assert.Equal(t, "Other title", sessionName(id))
	}
}

func TestCodexRevertPageUpgradeReplacesStaleThreadRow(t *testing.T) {
	t.Parallel()
	const goneOrphan = "99999999-9999-4999-8999-999999999999"
	for _, tc := range []struct {
		name                     string
		headMissing, pageMissing bool
	}{
		{"head_present", false, false},
		{"head_missing", true, false},
		{"page_missing", false, true},
		{"both_missing", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			var headPath, lastPath string
			for page := range 3 {
				lastPath = syncfixture.WriteCodexUsagePage(t, root, page, true, true)
				if page == 0 {
					headPath = lastPath
				}
			}
			database := openTestDB(t)
			cfg := EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}}, Machine: "local",
				StagedCodexParseMinBytes: 1,
			}
			engine := NewEngine(t.Context(), database, cfg)
			t.Cleanup(engine.Close)
			require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
			engine.Close()

			// Rebuild the pre-fix archive: codex:<T> holds the last-synced page's
			// messages and path, and no page session exists.
			threadID := paginationSessionID(0)
			lastMessages, err := database.GetAllMessages(t.Context(), paginationSessionID(2))
			require.NoError(t, err)
			for i := range lastMessages {
				lastMessages[i].SessionID = threadID
				lastMessages[i].Ordinal = i
			}
			require.NoError(t, database.ReplaceSessionMessages(t.Context(), threadID, lastMessages))
			savedName, note := "Saved thread", "Keep this reply"
			require.NoError(t, database.RenameSession(t.Context(), threadID, &savedName))
			starred, err := database.StarSession(t.Context(), threadID)
			require.NoError(t, err)
			require.True(t, starred)
			pinnedMessages, err := database.GetAllMessages(t.Context(), threadID)
			require.NoError(t, err)
			require.Len(t, pinnedMessages, 2)
			pinID, err := database.PinMessage(t.Context(), threadID, pinnedMessages[1].ID, &note)
			require.NoError(t, err)
			require.NotZero(t, pinID)
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{
				ID: "retained", Agent: "gemini", Project: "sample", Machine: "local", MessageCount: 1,
			}))
			require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
				{SessionID: "retained", Role: "user", Content: "Retain this archived message"},
			}))
			gonePath := filepath.Join(root, "2026", "09", "20", "rollout-2026-09-20T12-00-00-"+goneOrphan+".jsonl")
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{
				ID: "codex:" + goneOrphan, Agent: "codex", Project: "sample", Machine: "local",
				MessageCount: 1, FilePath: &gonePath,
			}))
			require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
				{SessionID: "codex:" + goneOrphan, Role: "user", Content: "Codex orphan"},
			}))
			path := database.Path()
			require.NoError(t, database.Close())
			raw, err := sql.Open("agentsview_archive_sqlite3", path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = raw.Close() })
			_, err = raw.ExecContext(t.Context(), "PRAGMA foreign_keys = ON")
			require.NoError(t, err)
			_, err = raw.ExecContext(t.Context(), `DELETE FROM sessions WHERE id IN (?, ?)`,
				paginationSessionID(1), paginationSessionID(2))
			require.NoError(t, err)
			_, err = raw.ExecContext(t.Context(), `UPDATE sessions SET file_path=?,message_count=2,user_message_count=1,data_version=130 WHERE id=?`, lastPath, threadID)
			require.NoError(t, err)
			_, err = raw.ExecContext(t.Context(), "PRAGMA user_version = 130")
			require.NoError(t, err)
			require.NoError(t, raw.Close())
			if tc.headMissing {
				require.NoError(t, os.Remove(headPath))
			}
			if tc.pageMissing {
				require.NoError(t, os.Remove(lastPath))
			}

			reopened, err := db.OpenIsolated(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			require.True(t, reopened.NeedsResync())
			upgraded := NewEngine(t.Context(), reopened, cfg)
			t.Cleanup(upgraded.Close)
			stats, err := upgraded.SyncThenRun(t.Context(), false, nil, func(full bool) error {
				assert.True(t, full)
				return nil
			})
			require.NoError(t, err)
			require.Zero(t, stats.Failed)
			require.False(t, stats.Aborted)

			metadataID := threadID
			if tc.headMissing {
				metadataID = paginationSessionID(2)
			}
			curated, err := reopened.GetSession(t.Context(), metadataID)
			require.NoError(t, err)
			require.NotNil(t, curated)
			assert.Equal(t, &savedName, curated.DisplayName)
			stars, err := reopened.ListStarredSessionIDs(t.Context())
			require.NoError(t, err)
			assert.Equal(t, []string{metadataID}, stars)
			pins, err := reopened.ListPinnedMessages(t.Context(), "", "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, paginationSessionID(2), pins[0].SessionID)
			assert.Equal(t, new("Response 2"), pins[0].Content)
			assert.Equal(t, &note, pins[0].Note)

			if tc.headMissing {
				stale, err := reopened.GetSession(t.Context(), threadID)
				require.NoError(t, err)
				assert.Nil(t, stale, "the stale thread row whose file is a page is dropped")
				for page := 1; page < 3; page++ {
					assert.Equal(t,
						[]string{fmt.Sprintf("Request %d", page), fmt.Sprintf("Response %d", page)},
						messageContents(t, reopened, paginationSessionID(page)))
				}
				got, _ := syncfixture.DailyOutputTokens(t, reopened)
				assert.Equal(t, map[string]int{"2026-09-25": 20, "2026-09-26": 30}, got)
			} else if tc.pageMissing {
				assert.Equal(t, []string{"Request 2", "Response 2"}, messageContents(t, reopened, paginationSessionID(2)))
				got, _ := syncfixture.DailyOutputTokens(t, reopened)
				assert.Equal(t, map[string]int{"2026-09-24": 10, "2026-09-25": 20, "2026-09-26": 30}, got)
				page, err := reopened.GetSession(t.Context(), paginationSessionID(2))
				require.NoError(t, err)
				require.NotNil(t, page)
				assert.Equal(t, new(threadID), page.ParentSessionID, "missing base falls back to the thread")
				assert.Equal(t, headPath, reopened.GetSessionFilePath(t.Context(), threadID))
			} else {
				assertCodexPaginationUsage(t, reopened, 3, true)
				assert.Equal(t, headPath, reopened.GetSessionFilePath(t.Context(), threadID))
			}
			assert.Equal(t, []string{"Retain this archived message"}, messageContents(t, reopened, "retained"))
			assert.Equal(t, []string{"Codex orphan"}, messageContents(t, reopened, "codex:"+goneOrphan))
		})
	}
}

func TestCodexRevertPageRebuildPreservesDeletionState(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		version     int
		trash       bool
		prefix      string
		pagePath    bool
		missingPage bool
	}{
		{"upgrade_deleted", 130, false, "", false, false},
		{"upgrade_trashed", 130, true, "", false, false},
		{"current_deleted", 131, false, "", false, false},
		{"current_trashed", 131, true, "", false, false},
		{"remote_upgrade_deleted", 130, false, "host_a~", false, false},
		{"remote_upgrade_trashed", 130, true, "host_a~", false, false},
		{"upgrade_trashed_page_path", 130, true, "", true, false},
		{"upgrade_deleted_missing_page", 130, false, "", false, true},
		{"current_deleted_missing_page", 131, false, "", false, true},
		{"remote_upgrade_deleted_missing_page", 130, false, "host_a~", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			headPath := syncfixture.WriteCodexUsagePage(t, root, 0, true, true)
			var missingPath string
			var missingContent []byte
			for page := 1; page < 3; page++ {
				pagePath := syncfixture.WriteCodexUsagePage(t, root, page, true, true)
				if tc.missingPage && page == 2 {
					missingPath = pagePath
					var err error
					missingContent, err = os.ReadFile(pagePath)
					require.NoError(t, err)
					require.NoError(t, os.Remove(pagePath))
				}
				if tc.pagePath {
					headPath = pagePath
				}
			}
			database := openTestDB(t)
			threadID := tc.prefix + paginationSessionID(0)
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{
				ID: threadID, Agent: "codex", Project: "sample", Machine: "local",
				FilePath: &headPath, MessageCount: 1,
			}))
			require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
				{SessionID: threadID, Role: "user", Content: "Hidden thread"},
			}))
			if tc.trash {
				require.NoError(t, database.SoftDeleteSession(t.Context(), threadID))
			} else {
				require.NoError(t, database.DeleteSession(t.Context(), threadID))
			}
			path := database.Path()
			require.NoError(t, database.Close())
			raw, err := sql.Open("sqlite3", path)
			require.NoError(t, err)
			_, err = raw.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", tc.version))
			require.NoError(t, err)
			require.NoError(t, raw.Close())

			reopened, err := db.OpenIsolated(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			engine := NewEngine(t.Context(), reopened, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}},
				Machine:   "local", IDPrefix: tc.prefix,
			})
			t.Cleanup(engine.Close)
			stats, err := engine.SyncThenRun(t.Context(), true, nil, func(bool) error { return nil })
			require.NoError(t, err)
			require.False(t, stats.Aborted)
			require.Zero(t, stats.Failed)

			for page := 1; page < 3; page++ {
				id := tc.prefix + paginationSessionID(page)
				session, err := reopened.GetSession(t.Context(), id)
				require.NoError(t, err)
				if tc.version < 131 {
					assert.Nil(t, session, "an upgrade must keep every page hidden")
					if tc.pagePath && page == 2 {
						// The saved transcript belongs to this page, while the
						// thread row retains the inherited trash scope.
						assert.True(t, reopened.IsSessionTrashed(t.Context(), threadID))
						assert.Equal(t, []string{"Hidden thread"}, messageContents(t, reopened, id))
						continue
					}
					if tc.trash {
						assert.True(t, reopened.IsSessionTrashed(t.Context(), id))
						assert.Equal(t, []string{fmt.Sprintf("Request %d", page), fmt.Sprintf("Response %d", page)},
							messageContents(t, reopened, id), "trash retains the page's content")
					} else {
						assert.True(t, reopened.IsSessionExcluded(t.Context(), id))
					}
				} else if !tc.missingPage || page != 2 {
					assert.NotNil(t, session, "deletion after the upgrade applies only to the selected file")
				}
			}
			if tc.missingPage {
				// A later rebuild must retain the old deletion scope even while
				// the page is still absent and the archive is already upgraded.
				stats, err = engine.SyncThenRun(t.Context(), true, nil, func(bool) error { return nil })
				require.NoError(t, err)
				require.False(t, stats.Aborted)
				require.Zero(t, stats.Failed)
				require.NoError(t, os.WriteFile(missingPath, missingContent, 0o600))
				require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)
				page, err := reopened.GetSession(t.Context(), tc.prefix+paginationSessionID(2))
				require.NoError(t, err)
				if tc.version < 131 {
					assert.Nil(t, page, "a returning file must stay deleted after the upgrade")
				} else {
					require.NotNil(t, page, "new per-file deletions must allow sibling pages")
					assert.Equal(t, []string{"Request 2", "Response 2"}, messageContents(t, reopened, page.ID))
				}
			}
		})
	}
}

func TestCodexRevertPageSpawnedSubagentLinksToThePage(t *testing.T) {
	t.Parallel()
	const childID = "88888888-8888-4888-8888-888888888888"
	root := t.TempDir()
	syncfixture.WriteCodexUsagePage(t, root, 0, true, false)
	syncfixture.WriteCodexRollout(t, root, "25",
		"rollout-2026-09-25T12-00-00-"+syncfixture.PaginationThread+"_"+syncfixture.PaginationRollouts[1]+".jsonl",
		testjsonl.JoinJSONL(
			syncfixture.CodexRevertMeta("2026-09-25T04:00:00Z", syncfixture.PaginationThread, 5),
			syncfixture.CodexUserEntryJSON("2026-09-25T04:00:01Z", "delegate"),
			testjsonl.CodexFunctionCallWithCallIDJSON("spawn_agent", "call_spawn",
				map[string]any{"task_name": "helper"}, "2026-09-25T04:00:02Z"),
			testjsonl.CodexSubagentActivityJSON("started", "call_spawn", childID,
				"/root/helper", "2026-09-25T04:00:03Z"),
		))
	syncfixture.WriteCodexRollout(t, root, "25", "rollout-2026-09-25T12-01-00-"+childID+".jsonl",
		testjsonl.JoinJSONL(
			testjsonl.CodexSubagentSessionMetaJSON(childID, syncfixture.PaginationThread,
				"/work/project", "codex_cli_rs", "2026-09-25T04:00:03Z"),
			syncfixture.CodexAssistantEntryJSON("2026-09-25T04:00:04Z", "done"),
		))

	database := openTestDB(t)
	engine := newCodexRevertEngine(t, database, root)
	require.Zero(t, engine.SyncAll(t.Context(), nil).Failed)

	child, err := database.GetSession(t.Context(), "codex:"+childID)
	require.NoError(t, err)
	require.NotNil(t, child)
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, paginationSessionID(1), *child.ParentSessionID,
		"the spawn edge in the page outranks the thread id in the child's meta")
	assert.Equal(t, "subagent", child.RelationshipType)
}

func TestCodexOlderHeaderRevertPageSecondSyncReparsesNothing(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	root := filepath.Join(home, "sessions")
	for page := range 3 {
		writeCodexLegacyUsagePage(t, root, page, true, true)
	}
	indexPath := filepath.Join(home, parser.CodexSessionIndexFilename)
	require.NoError(t, os.WriteFile(indexPath, fmt.Appendf(nil,
		`{"id":"%s","thread_name":"Thread title"}`+"\n", syncfixture.PaginationThread), 0o644))
	codex.EvictCodexSessionIndex(indexPath)

	database := openTestDB(t)
	engine := newCodexRevertEngine(t, database, root)
	first := engine.SyncAll(t.Context(), nil)
	require.Zero(t, first.Failed)
	require.Equal(t, 3, first.Synced)
	for page := range 3 {
		name, found, err := database.GetSessionName(t.Context(), paginationSessionID(page))
		require.NoError(t, err)
		require.True(t, found)
		assert.Equal(t, "Thread title", name, "page %d takes the thread title", page)
	}

	second := engine.SyncAll(t.Context(), nil)
	require.Zero(t, second.Failed)
	assert.Zero(t, second.Synced, "unchanged older-header pages are skipped")
}

// TestCodexOlderHeaderRevertPageUpgradeMovesCuration rebuilds a version-133
// archive whose older-header pages were stored as codex:<rollout>. Curation
// and deletions follow each page to codex:<thread>_<rollout>, whether the
// source files are present, gone, or never existed on this machine.
func TestCodexOlderHeaderRevertPageUpgradeMovesCuration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		prefix      string
		sources     bool
		mirrorPath  bool
		archiveOnly bool
	}{
		{"sources_present", "", true, false, false},
		{"sources_missing", "", false, false, false},
		{"http_mirror_paths", "host_a~", false, true, false},
		{"archive_only", "", false, false, true},
		{"archive_only_http_mirror", "host_a~", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			paths := make([]string, 4)
			for page := range 4 {
				paths[page] = writeCodexLegacyUsagePage(t, root, page, true, false)
			}
			if !tc.sources {
				for _, path := range paths {
					require.NoError(t, os.Remove(path))
				}
				// A resync that discovers nothing is refused to protect the
				// archive, so one unrelated session keeps discovery non-empty.
				syncfixture.WriteCodexRollout(t, root, "20", "rollout-2026-09-20T10-00-00-"+otherThreadID+".jsonl",
					`{"type":"session_meta","timestamp":"2026-09-20T10:00:00Z","payload":{"id":"`+otherThreadID+`","cwd":"/tmp/other"}}`+"\n"+
						syncfixture.CodexUserEntryJSON("2026-09-20T10:00:01Z", "Unrelated")+"\n"+
						syncfixture.CodexAssistantEntryJSON("2026-09-20T10:00:02Z", "Reply")+"\n")
			}
			rolloutID := func(page int) string { return tc.prefix + "codex:" + syncfixture.PaginationRollouts[page] }
			pageID := func(page int) string { return tc.prefix + paginationSessionID(page) }

			database := openTestDB(t)
			for page := 1; page < 4; page++ {
				stored := paths[page]
				if tc.mirrorPath {
					stored = "host_a:/remote/" + filepath.Base(paths[page])
				}
				require.NoError(t, database.UpsertSession(t.Context(), db.Session{
					ID: rolloutID(page), Agent: "codex", Project: "sample", Machine: "local",
					MessageCount: 2, FilePath: &stored,
				}))
				require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
					{SessionID: rolloutID(page), Ordinal: 0, Role: "user", Content: fmt.Sprintf("Request %d", page)},
					{SessionID: rolloutID(page), Ordinal: 1, Role: "assistant", Content: fmt.Sprintf("Response %d", page)},
				}))
			}
			savedName, trashedName, note := "Saved page", "Trashed page", "Keep this reply"
			require.NoError(t, database.RenameSession(t.Context(), rolloutID(1), &savedName))
			starred, err := database.StarSession(t.Context(), rolloutID(1))
			require.NoError(t, err)
			require.True(t, starred)
			messages, err := database.GetAllMessages(t.Context(), rolloutID(1))
			require.NoError(t, err)
			require.Len(t, messages, 2)
			_, err = database.PinMessage(t.Context(), rolloutID(1), messages[1].ID, &note)
			require.NoError(t, err)
			require.NoError(t, database.RenameSession(t.Context(), rolloutID(2), &trashedName))
			require.NoError(t, database.SoftDeleteSession(t.Context(), rolloutID(2)))
			require.NoError(t, database.DeleteSession(t.Context(), rolloutID(3)))

			path := database.Path()
			require.NoError(t, database.Close())
			raw, err := sql.Open("sqlite3", path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = raw.Close() })
			_, err = raw.ExecContext(t.Context(), `INSERT INTO session_labels(session_id,label) VALUES (?, 'keep')`, rolloutID(1))
			require.NoError(t, err)
			_, err = raw.ExecContext(t.Context(),
				`INSERT INTO session_external_parents(session_id,parent_session_id) VALUES (?, ?)`,
				rolloutID(2), rolloutID(1))
			require.NoError(t, err)
			_, err = raw.ExecContext(t.Context(), `UPDATE sessions SET data_version=133`)
			require.NoError(t, err)
			_, err = raw.ExecContext(t.Context(), "PRAGMA user_version = 133")
			require.NoError(t, err)
			require.NoError(t, raw.Close())

			reopened, err := db.OpenIsolated(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() { _ = reopened.Close() })
			if tc.archiveOnly {
				require.NoError(t, reopened.EnableArchiveOnly(t.Context()))
			}
			require.True(t, reopened.NeedsResync())
			// Archive-only archives take the real source-restricted rebuild:
			// the engine has no ArchiveReparse, so its sources are cleared and
			// ResyncAll preserves the archive rows instead of reparsing files.
			upgraded := NewEngine(t.Context(), reopened, EngineConfig{
				AgentDirs: map[parser.AgentType][]string{parser.AgentCodex: {root}},
				Machine:   "local", IDPrefix: tc.prefix,
			})
			t.Cleanup(upgraded.Close)
			var stats SyncStats
			if tc.archiveOnly {
				stats = upgraded.ResyncAll(t.Context(), nil)
			} else {
				var err error
				stats, err = upgraded.SyncThenRun(t.Context(), false, nil, func(bool) error { return nil })
				require.NoError(t, err)
			}
			require.Zero(t, stats.Failed)
			require.False(t, stats.Aborted)

			for page := 1; page < 4; page++ {
				var left int
				require.NoError(t, reopened.Reader().QueryRow(t.Context(),
					`SELECT count(*) FROM sessions WHERE id = ?`, rolloutID(page)).Scan(&left))
				assert.Zero(t, left, "no codex:<rollout> row survives for page %d", page)
			}
			curated, err := reopened.GetSession(t.Context(), pageID(1))
			require.NoError(t, err)
			require.NotNil(t, curated)
			assert.Equal(t, &savedName, curated.DisplayName)
			stars, err := reopened.ListStarredSessionIDs(t.Context())
			require.NoError(t, err)
			assert.Equal(t, []string{pageID(1)}, stars)
			pins, err := reopened.ListPinnedMessages(t.Context(), "", "")
			require.NoError(t, err)
			require.Len(t, pins, 1)
			assert.Equal(t, pageID(1), pins[0].SessionID)
			assert.Equal(t, &note, pins[0].Note)
			var labels, external int
			require.NoError(t, reopened.Reader().QueryRow(t.Context(),
				`SELECT count(*) FROM session_labels WHERE session_id = ? AND label = 'keep'`, pageID(1)).Scan(&labels))
			assert.Equal(t, 1, labels, "label follows the canonical page")
			require.NoError(t, reopened.Reader().QueryRow(t.Context(),
				`SELECT count(*) FROM session_external_parents WHERE session_id = ? AND parent_session_id = ?`,
				pageID(2), pageID(1)).Scan(&external))
			assert.Equal(t, 1, external, "both sides of an external parent are remapped")
			assert.True(t, reopened.IsSessionTrashed(t.Context(), pageID(2)))
			assert.True(t, reopened.IsSessionExcluded(t.Context(), pageID(3)))
			deleted, err := reopened.GetSession(t.Context(), pageID(3))
			require.NoError(t, err)
			assert.Nil(t, deleted, "a permanently deleted page stays deleted")
		})
	}
}
