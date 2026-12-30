//go:build fts5

package searchdb

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestSearchKeptSelections(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "session", "project")
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "session", Role: "user", Content: "needle", Timestamp: "2024-06-01T09:00:00Z"})
	var loads atomic.Int32
	d.searchKept.Size = func(SearchPage) int64 { loads.Add(1); return 1 }
	f := db.SearchFilter{Query: "needle"}
	page, err := d.Search(ctx, f)
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	repeat, err := d.Search(ctx, f)
	require.NoError(t, err)
	require.Equal(t, page, repeat)
	require.EqualValues(t, 1, loads.Load())
	_, err = d.Writer().ExecContext(ctx, `INSERT INTO usage_events(session_id,source,model,output_tokens) VALUES('session','session','model-x',7)`)
	require.NoError(t, err)
	repeat, err = d.Search(ctx, f)
	require.NoError(t, err)
	require.Equal(t, page, repeat)
	require.EqualValues(t, 1, loads.Load())
	for _, other := range []db.SearchFilter{{Query: "needle", Sort: "recency"}, {Query: "needle", Cursor: 1}, {Query: "needle", Limit: 1}, {Query: "absent"}} {
		_, err = d.Search(ctx, other)
		require.NoError(t, err)
		_, err = d.Search(ctx, other)
		require.NoError(t, err)
	}
	require.EqualValues(t, 5, loads.Load())
	readOnlyCore, err := db.OpenReadOnly(ctx, d.Path())
	require.NoError(t, err)
	readOnly := New(readOnlyCore)
	t.Cleanup(func() { require.NoError(t, readOnly.Close()) })
	var readOnlyLoads atomic.Int32
	readOnly.searchKept.Size = func(SearchPage) int64 { readOnlyLoads.Add(1); return 1 }
	for range 2 {
		page, err := readOnly.Search(ctx, f)
		require.NoError(t, err)
		require.Len(t, page.Results, 1)
	}
	require.Zero(t, readOnlyLoads.Load())
}

func TestSearchKeptCJKAvailability(t *testing.T) {
	if !db.SimpleFTSRuntimeConfig.Available() {
		t.Skip("simple FTS runtime is not installed")
	}
	d := testDB(t)
	ctx := t.Context()
	coretest.SeedSearchSession(t, d.DB, "chinese", "project", [][2]string{{"user", "法国的首都是巴黎。"}})
	require.True(t, d.HasCJKFTS(ctx))
	var loads atomic.Int32
	d.searchKept.Size = func(SearchPage) int64 { loads.Add(1); return 1 }
	filter := db.SearchFilter{Query: "巴黎"}
	page, err := d.Search(ctx, filter)
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	original := db.SimpleFTSRuntimeConfig.Fingerprint
	t.Cleanup(func() { db.SimpleFTSRuntimeConfig.Fingerprint = original })
	db.SimpleFTSRuntimeConfig.Fingerprint = original + "-changed"
	_, err = d.Writer().ExecContext(ctx, `UPDATE stats SET value = ? WHERE key = ?`, db.SimpleFTSRuntimeConfig.Fingerprint, db.CjkFTSFingerprintStatsKey)
	require.NoError(t, err)
	require.True(t, d.HasCJKFTS(ctx))
	page, err = d.Search(ctx, filter)
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	require.EqualValues(t, 2, loads.Load())
	_, err = d.Writer().ExecContext(ctx, `UPDATE stats SET value = 'stale' WHERE key = ?`, db.CjkFTSFingerprintStatsKey)
	require.NoError(t, err)
	require.False(t, d.HasCJKFTS(ctx))
	_, err = d.Search(ctx, filter)
	require.NoError(t, err)
	require.EqualValues(t, 3, loads.Load())
}

func TestCJKRepairPublishesSearchTokenWithIndex(t *testing.T) {
	t.Parallel()
	if !db.SimpleFTSRuntimeConfig.Available() {
		t.Skip("simple FTS runtime is not installed")
	}
	ctx := t.Context()
	d := testDB(t)
	for _, id := range []string{"first", "second"} {
		coretest.SeedSearchSession(t, d.DB, id, "project", [][2]string{{"user", "法国的首都是巴黎。"}})
	}
	_, err := d.Writer().ExecContext(ctx, `INSERT INTO messages_cjk_fts(messages_cjk_fts, rowid, rendered, content)
 SELECT 'delete', id, content, COALESCE(dialogue_text, content) FROM messages WHERE session_id='second'`)
	require.NoError(t, err)
	filter := db.SearchFilter{Query: "巴黎"}
	page, err := d.Search(ctx, filter)
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	var token string
	require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key='search_history_token'`).Scan(&token))
	_, err = d.Writer().ExecContext(ctx, `DELETE FROM stats WHERE key=?`, db.CjkFTSFingerprintStatsKey)
	require.NoError(t, err)
	d.SearchIndexRepairPending.Store(true)
	_, err = d.Writer().ExecContext(ctx, `CREATE TRIGGER fail_search_token BEFORE INSERT ON archive_metadata WHEN NEW.key='search_history_token' BEGIN SELECT RAISE(ABORT, 'token failure'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, d.RepairMessageFTS(ctx), "token failure")
	require.False(t, d.HasCJKFTS(ctx), "a failed token update must roll back the rebuilt index")
	var fingerprint, after string
	require.ErrorIs(t, d.Reader().QueryRowContext(ctx, `SELECT value FROM stats WHERE key=?`, db.CjkFTSFingerprintStatsKey).Scan(&fingerprint), sql.ErrNoRows)
	require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key='search_history_token'`).Scan(&after))
	require.Equal(t, token, after)
	_, err = d.Writer().ExecContext(ctx, `DROP TRIGGER fail_search_token`)
	require.NoError(t, err)
	require.NoError(t, d.RepairMessageFTS(ctx))
	require.True(t, d.HasCJKFTS(ctx))
	page, err = d.Search(ctx, filter)
	require.NoError(t, err)
	require.Len(t, page.Results, 2)
	require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key='search_history_token'`).Scan(&after))
	require.NotEqual(t, token, after)
}

func TestSearchKeptFirstMessageEdit(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	session := db.Session{ID: "session", Project: "project", Machine: coretest.DefaultMachine, Agent: coretest.DefaultAgent, MessageCount: 1, FirstMessage: new("needle")}
	require.NoError(t, d.UpsertSession(ctx, session))
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "session", Role: "user", Content: "other"})
	var loads atomic.Int32
	d.searchKept.Size = func(SearchPage) int64 { loads.Add(1); return 1 }
	filter := db.SearchFilter{Query: "needle"}
	page, err := d.Search(ctx, filter)
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	_, err = d.Search(ctx, filter)
	require.NoError(t, err)
	require.EqualValues(t, 1, loads.Load())
	session.FirstMessage = new("other")
	require.NoError(t, d.UpsertSession(ctx, session))
	page, err = d.Search(ctx, filter)
	require.NoError(t, err)
	require.Empty(t, page.Results)
}

func TestSearchKeptSearchableEdits(t *testing.T) {
	dialogue := func(content string, text *string, messagesOnly bool) func(*testing.T, *Searcher) {
		return func(t *testing.T, d *Searcher) {
			t.Helper()
			messages := []db.Message{{SessionID: "session", Role: "assistant", Content: content, DialogueText: text}}
			if messagesOnly {
				require.NoError(t, d.ReplaceSessionMessages(t.Context(), "session", messages))
			} else {
				require.NoError(t, d.ReplaceSessionContent(t.Context(), "session", messages, db.SessionSignalUpdate{}, nil))
			}
		}
	}
	for _, tc := range []struct {
		name  string
		seed  func(*testing.T, *Searcher)
		edit  func(*testing.T, *Searcher)
		query string
	}{
		{"message", func(t *testing.T, d *Searcher) {
			t.Helper()
			coretest.InsertMessages(t, d.DB, db.Message{SessionID: "session", Role: "user", Content: "needle first"})
		}, func(t *testing.T, d *Searcher) {
			t.Helper()
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "session", []db.Message{{SessionID: "session", Role: "user", Content: "other"}}))
		}, ""},
		{"dialogue full content replacement", dialogue("raw words", new("needle"), false), dialogue("raw words", new("different"), false), `"raw" AND content:needle`},
		{"dialogue full message replacement", dialogue("raw words", new("needle"), true), dialogue("raw words", new("different"), true), `"raw" AND content:needle`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			coretest.InsertSession(t, d.DB, "session", "project")
			tc.seed(t, d)
			query := tc.query
			if query == "" {
				query = "needle"
			}
			filter := db.SearchFilter{Query: query}
			page, err := d.Search(t.Context(), filter)
			require.NoError(t, err)
			require.Len(t, page.Results, 1)
			tc.edit(t, d)
			page, err = d.Search(t.Context(), filter)
			require.NoError(t, err)
			require.Empty(t, page.Results)
		})
	}
}

func openSearchArchive(t *testing.T, path string) *Searcher {
	t.Helper()
	d, err := db.Open(t.Context(), path)
	require.NoError(t, err)
	return New(d)
}

func TestSearchKeptDiskPages(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := openSearchArchive(t, path)
	coretest.InsertSession(t, d.DB, "session", "project")
	require.NoError(t, d.Close())
	emptyBackup, err := os.ReadFile(path)
	require.NoError(t, err)
	d = openSearchArchive(t, path)
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "session", Role: "user", Content: "needle"})
	filter := db.SearchFilter{Query: "needle"}
	page, err := d.Search(ctx, filter)
	require.NoError(t, err)
	require.Len(t, page.Results, 1)
	require.NoError(t, d.Close())
	d = openSearchArchive(t, path)
	loads := 0
	d.afterSearchRead = func() { loads++ }
	repeat, err := d.Search(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, page, repeat)
	require.Zero(t, loads)
	var id, token string
	require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT
		(SELECT value FROM archive_metadata WHERE key = ?),
		(SELECT value FROM archive_metadata WHERE key = 'search_history_token')`, db.ArchiveMetadataDatabaseIDKey).Scan(&id, &token))
	oldPage, err := json.Marshal(SearchPage{Results: []SearchResult{{SessionID: "old"}}})
	require.NoError(t, err)
	normalized := filter
	normalized.Limit = DefaultSearchLimit
	require.True(t, d.TrendsDisk.Put("search|"+normalized.Slot()+"|false", fmt.Sprintf("%s|%s|", id, token), oldPage))
	require.NoError(t, d.Close())
	d = openSearchArchive(t, path)
	loads = 0
	d.afterSearchRead = func() { loads++ }
	repeat, err = d.Search(ctx, filter)
	require.NoError(t, err)
	require.Equal(t, page, repeat)
	require.Equal(t, 1, loads)
	require.NoError(t, d.Close())

	// Restoring the archive can repeat revision counts from the saved page.
	require.NoError(t, os.WriteFile(path, emptyBackup, 0o600))
	d = openSearchArchive(t, path)
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "session", Role: "user", Content: "other"})
	page, err = d.Search(ctx, filter)
	require.NoError(t, err)
	require.Empty(t, page.Results)
	require.NoError(t, d.Close())
	otherBackup, err := os.ReadFile(path)
	require.NoError(t, err)

	d = openSearchArchive(t, path)
	version := d.searchVersion(ctx, false)
	var hookErr error
	d.afterSearchRead = func() {
		_, hookErr = d.Writer().ExecContext(ctx, `UPDATE sessions SET first_message = 'target' WHERE id = 'session'`)
	}
	filter = db.SearchFilter{Query: "target"}
	page, err = d.Search(ctx, filter)
	require.NoError(t, err)
	require.NoError(t, hookErr)
	require.Len(t, page.Results, 1)
	normalized = filter
	normalized.Limit = DefaultSearchLimit
	_, ok := d.searchKept.Get(normalized.Slot()+"|false", version)
	require.False(t, ok)
	require.NoError(t, d.Close())
	require.NoError(t, os.WriteFile(path, otherBackup, 0o600))
	d = openSearchArchive(t, path)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	loads = 0
	d.afterSearchRead = func() { loads++ }
	page, err = d.Search(ctx, filter)
	require.NoError(t, err)
	require.Empty(t, page.Results)
	require.Equal(t, 1, loads)
}

func TestSearchRejectsOldRankDiskPage(t *testing.T) {
	t.Setenv("CACHE_DIRECTORY", t.TempDir())
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d := openSearchArchive(t, path)
	coretest.InsertSession(t, d.DB, "session", "project")
	coretest.InsertMessages(t, d.DB, db.Message{SessionID: "session", Role: "user", Content: "needle"})
	f := db.SearchFilter{Query: "needle", Limit: DefaultSearchLimit}
	_, err := d.Search(ctx, f)
	require.NoError(t, err)
	old, err := json.Marshal(SearchPage{Results: []SearchResult{{SessionID: "old"}}})
	require.NoError(t, err)
	require.True(t, d.TrendsDisk.Put("search|"+f.Slot()+"|false", strings.Replace(d.searchVersion(ctx, false), "rank-v4|", "rank-v3|", 1), old))
	require.NoError(t, d.Close())
	d = openSearchArchive(t, path)
	page, err := d.Search(ctx, f)
	require.NoError(t, err)
	require.Equal(t, "session", page.Results[0].SessionID)
	require.NoError(t, d.Close())
}
