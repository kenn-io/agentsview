package db

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
)

func TestRecallFTSRepairsCreatedButUnfilledIndex(t *testing.T) {
	for _, index := range []string{"entries", "evidence"} {
		t.Run(index, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "archive.db")
			d, err := OpenIsolated(ctx, path)
			require.NoError(t, err)
			require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Project: "p", Machine: "m", Agent: "claude"}))
			for i := range 3 {
				insertRecallSearchEntry(t, d, fmt.Sprintf("entry-%d", i), index == "entries", index == "evidence")
			}
			leaveRecallFTSUnfilled(t, d, index)
			require.NoError(t, d.Close())

			daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, daemon.Close()) })
			assert.True(t, daemon.SearchRepairPending())
			page, err := daemon.QueryRecallEntries(ctx, RecallQuery{Text: "heliotrope"})
			require.NoError(t, err)
			require.Len(t, page.RecallEntries, 3)

			require.NoError(t, daemon.RepairMessageFTS(ctx))
			insertRecallSearchEntry(t, daemon, "entry-3", index == "entries", index == "evidence")
			page, err = daemon.QueryRecallEntries(ctx, RecallQuery{Text: "heliotrope"})
			require.NoError(t, err)
			require.Len(t, page.RecallEntries, 4)
			require.NoError(t, daemon.Close())

			reopened, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
			require.NoError(t, err)
			assert.False(t, reopened.SearchRepairPending())
			require.NoError(t, reopened.Close())
		})
	}
}

func TestRecallFTSRepairRollsBackIndexAndTriggersTogether(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Project: "p", Machine: "m", Agent: "claude"}))
	insertRecallSearchEntry(t, d, "saved", true, false)
	dropRecallFTS(t, d, "entries")
	conn, err := d.getWriter().Conn(ctx)
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		raw.(*sqlite3.SQLiteConn).RegisterAuthorizer(func(op int, table, column, _ string) int {
			if op == sqlite3.SQLITE_READ && table == "recall_entries" && column == "body" {
				return sqlite3.SQLITE_DENY
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}))
	require.NoError(t, conn.Close())
	_, err = ensureRecallFTSLocked(ctx, d.getWriter(), false)
	require.ErrorContains(t, err, "backfilling recall entries FTS")
	conn, err = d.getWriter().Conn(ctx)
	require.NoError(t, err)
	require.NoError(t, conn.Raw(func(raw any) error {
		raw.(*sqlite3.SQLiteConn).RegisterAuthorizer(nil)
		return nil
	}))
	require.NoError(t, conn.Close())
	var index, triggers int
	require.NoError(t, d.getReader().QueryRowContext(ctx,
		`SELECT count(*) FILTER (WHERE type='table' AND name='recall_entries_fts'),
		 count(*) FILTER (WHERE type='trigger' AND name IN ('recall_entries_ai', 'recall_entries_ad', 'recall_entries_au')) FROM sqlite_master`,
	).Scan(&index, &triggers))
	assert.Zero(t, index)
	assert.Zero(t, triggers)
}

func TestRecallFallbackExcludesLookalikesFromBoundedCandidates(t *testing.T) {
	for _, state := range []string{"read-only", "pending repair"} {
		for _, index := range []string{"entries", "evidence"} {
			t.Run(state+"/"+index, func(t *testing.T) {
				searcher := openRecallFallbackSearcherInState(t, index, state == "pending repair", func(d *DB) {
					for _, item := range []struct{ id, text, updatedAt string }{
						{"a-lookalike", "Kdragon", "2026-02-07T00:00:00Z"},
						{"b-lookalike", "dragonfly", "2026-02-06T00:00:00Z"},
						{"c-nul", "\x00Kdragon", "2026-02-05T00:00:00Z"},
						{"d-ascii", "Kdragon", "2026-02-04T00:00:00Z"},
						{"exact-1", "dragon", "2026-02-03T00:00:00Z"},
						{"exact-2", "dragon", "2026-02-02T00:00:00Z"},
						{"exact-3", "dragon", "2026-02-01T00:00:00Z"},
					} {
						entry := RecallEntry{ID: item.id, Type: "fact", Scope: "project", Status: "accepted", Title: "Ordinary note", SourceSessionID: "s"}
						if index == "entries" {
							entry.Title = item.text
						} else {
							entry.Evidence = []RecallEvidence{{SessionID: "s", Snippet: item.text}}
						}
						_, err := d.InsertRecallEntry(t.Context(), entry)
						require.NoError(t, err)
						_, err = d.getWriter().ExecContext(t.Context(),
							"UPDATE recall_entries SET updated_at = ? WHERE id = ?",
							item.updatedAt, item.id)
						require.NoError(t, err)
					}
				})
				candidates, err := searcher.ListRecallEntryTextCandidates(t.Context(), RecallQuery{Text: "dragon", Limit: 2})
				require.NoError(t, err)
				require.Len(t, candidates, 2)
				for _, candidate := range candidates {
					assert.Contains(t, []string{"exact-1", "exact-2", "exact-3"}, candidate.ID)
				}
				candidates, err = searcher.ListRecallEntryTextCandidates(t.Context(), RecallQuery{Text: "kdragon", Limit: 10})
				require.NoError(t, err)
				var ids []string
				for _, candidate := range candidates {
					ids = append(ids, candidate.ID)
				}
				assert.ElementsMatch(t, []string{"a-lookalike", "c-nul", "d-ascii"}, ids)
			})
		}
	}
}

func openRecallFallbackSearcherInState(t *testing.T, index string, pending bool, seed func(*DB)) *DB {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "archive.db")
	d, err := OpenIsolated(ctx, path)
	require.NoError(t, err)
	require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Project: "p", Machine: "m", Agent: "claude"}))
	seed(d)
	dropRecallFTS(t, d, index)
	require.NoError(t, d.Close())

	if pending {
		searcher, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
		require.NoError(t, err)
		require.True(t, searcher.SearchRepairPending())
		t.Cleanup(func() { assert.NoError(t, searcher.Close()) })
		return searcher
	}
	searcher, err := OpenReadOnly(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, searcher.Close()) })
	return searcher
}

func insertRecallSearchEntry(t *testing.T, d *DB, id string, entryText, evidenceText bool) {
	t.Helper()
	entry := RecallEntry{
		ID: id, Type: "fact", Scope: "project", Status: "accepted",
		Title: "A heliotrope note", Body: "saved detail", SourceSessionID: "s",
	}
	if !entryText {
		entry.Title = "An ordinary note"
		entry.Body = "saved detail"
	}
	if evidenceText {
		entry.Evidence = []RecallEvidence{{SessionID: "s", Snippet: "The heliotrope clue."}}
	}
	_, err := d.InsertRecallEntry(t.Context(), entry)
	require.NoError(t, err)
}

func dropRecallFTS(t *testing.T, d *DB, index string) {
	t.Helper()
	table := "recall_entries_fts"
	triggerPrefix := "recall_entries"
	if index == "evidence" {
		table = "recall_evidence_fts"
		triggerPrefix = "recall_evidence"
	}
	for _, suffix := range []string{"ai", "ad", "au"} {
		_, err := d.getWriter().ExecContext(t.Context(), "DROP TRIGGER IF EXISTS "+triggerPrefix+"_"+suffix)
		require.NoError(t, err)
	}
	_, err := d.getWriter().ExecContext(t.Context(), "DROP TABLE IF EXISTS "+table)
	require.NoError(t, err)
}

func leaveRecallFTSUnfilled(t *testing.T, d *DB, index string) {
	t.Helper()
	dropRecallFTS(t, d, index)
	ddl := recallEntriesFTS
	if index == "evidence" {
		ddl = recallEvidenceFTS
	}
	_, err := d.getWriter().ExecContext(t.Context(), ddl)
	require.NoError(t, err)
}
