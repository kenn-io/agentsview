package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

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

func TestRecallFallbackRanksExactWordsBeforeLookalikes(t *testing.T) {
	for _, index := range []string{"entries", "evidence"} {
		for _, openMode := range []string{"read-only missing index", "daemon with unfilled index"} {
			t.Run(index+"/"+openMode, func(t *testing.T) {
				ctx := t.Context()
				path := filepath.Join(t.TempDir(), "archive.db")
				d, err := OpenIsolated(ctx, path)
				require.NoError(t, err)
				require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Project: "p", Machine: "m", Agent: "claude"}))
				seedRecallCrowdingEntries(t, d, index)
				if openMode == "read-only missing index" {
					dropRecallFTS(t, d, index)
				} else {
					leaveRecallFTSUnfilled(t, d, index)
				}
				require.NoError(t, d.Close())

				var searcher *DB
				if openMode == "read-only missing index" {
					searcher, err = OpenReadOnly(ctx, path)
				} else {
					searcher, err = OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
					require.NoError(t, err)
					assert.True(t, searcher.SearchRepairPending())
				}
				require.NoError(t, err)
				t.Cleanup(func() { assert.NoError(t, searcher.Close()) })
				q := NormalizeRecallQuery(RecallQuery{Text: "dragon", Limit: MaxRecallEntryLimit})
				terms := recallQueryTerms(q.Text)
				var candidates []RecallEntry
				if index == "entries" {
					candidates, err = searcher.listRecallEntryLikeCandidates(ctx, q, terms)
				} else {
					candidates, err = searcher.listRecallEvidenceLikeCandidates(ctx, q, terms)
				}
				require.NoError(t, err)
				require.NotEmpty(t, candidates)
				require.LessOrEqual(t, len(candidates), RecallLimit(q.Limit))
				assert.Equal(t, "exact", candidates[0].ID)
				page, err := searcher.QueryRecallEntries(ctx, q)
				require.NoError(t, err)
				require.NotEmpty(t, page.RecallEntries)
				assert.Equal(t, "exact", page.RecallEntries[0].ID)
			})
		}
	}
}

func TestRecallFTSCoverageCheckKeepsHealthyAndEmptyIndexes(t *testing.T) {
	for _, populated := range []bool{false, true} {
		t.Run(fmt.Sprintf("populated=%v", populated), func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "archive.db")
			d, err := OpenIsolated(ctx, path)
			require.NoError(t, err)
			if populated {
				require.NoError(t, d.UpsertSession(ctx, Session{ID: "s", Project: "p", Machine: "m", Agent: "claude"}))
				insertRecallSearchEntry(t, d, "entry", true, true)
			}
			require.NoError(t, d.Close())

			daemon, err := OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
			require.NoError(t, err)
			assert.False(t, daemon.SearchRepairPending())
			require.NoError(t, daemon.Close())
		})
	}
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

func seedRecallCrowdingEntries(t *testing.T, d *DB, index string) {
	t.Helper()
	ctx := t.Context()
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		entry, err := tx.PrepareContext(ctx, `INSERT INTO recall_entries (
			id, type, scope, status, review_state, title, body, source_session_id
		) VALUES (?, 'fact', 'project', 'accepted', 'unreviewed_auto', ?, '', 's')`)
		if err != nil {
			return err
		}
		defer entry.Close()
		var evidence *sql.Stmt
		if index == "evidence" {
			evidence, err = tx.PrepareContext(ctx, `INSERT INTO recall_evidence (entry_id, session_id, message_start_ordinal, message_end_ordinal, snippet) VALUES (?, 's', 0, 0, ?)`)
			if err != nil {
				return err
			}
			defer evidence.Close()
		}
		for i := range 501 {
			text := "dragonfly lookalike"
			if i%2 == 1 {
				text = "Kdragon lookalike"
			}
			id := fmt.Sprintf("decoy-%03d", i)
			if index == "entries" {
				if _, err := entry.ExecContext(ctx, id, text); err != nil {
					return err
				}
			} else {
				if _, err := entry.ExecContext(ctx, id, "Ordinary note"); err != nil {
					return err
				}
				if _, err := evidence.ExecContext(ctx, id, text); err != nil {
					return err
				}
			}
		}
		if index == "entries" {
			_, err = entry.ExecContext(ctx, "exact", "dragon")
			return err
		}
		if _, err := entry.ExecContext(ctx, "exact", "Ordinary note"); err != nil {
			return err
		}
		_, err = evidence.ExecContext(ctx, "exact", "dragon")
		return err
	}))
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
