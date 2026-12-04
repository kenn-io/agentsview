package db

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	corerecall "go.kenn.io/agentsview/internal/recall"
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

func TestRecallFallbackMatchesRankerTokens(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	conn, err := d.getReader().Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	calls := 0
	require.NoError(t, conn.Raw(func(raw any) error {
		return raw.(interface{ RegisterFunc(string, any, bool) error }).RegisterFunc("agentsview_recall_has_token", func(text, term string) bool {
			calls++
			return corerecall.HasToken(text, term)
		}, false)
	}))
	defer func() {
		require.NoError(t, conn.Raw(func(raw any) error {
			return raw.(interface{ RegisterFunc(string, any, bool) error }).RegisterFunc("agentsview_recall_has_token", corerecall.HasToken, true)
		}))
	}()
	where, args := buildRecallTextWhere([]string{"kdragon"}, "coalesce(title, '') || ' ' || coalesce(body, '') || ' ' || coalesce(trigger, '')")
	query := `WITH recall_evidence(title, body, trigger) AS (
		VALUES ('ordinary text', '', ''), ('Kdragon', '', ''), ('Kdragon', '', ''),
		(char(0) || 'Kdragon', '', '')
	) SELECT count(*) FROM recall_evidence WHERE ` + where
	var matches int
	require.NoError(t, conn.QueryRowContext(ctx, query, args...).Scan(&matches))
	assert.Equal(t, 3, matches)
	assert.Equal(t, 4, calls, "each text row uses the ranker's exact-token check")
}

func TestRecallFTSRepairRollsBackIndexAndTriggersTogether(t *testing.T) {
	ctx := t.Context()
	d := testDB(t)
	_, err := d.getWriter().ExecContext(ctx, `CREATE TABLE broken_recall_entries(title TEXT);
		INSERT INTO broken_recall_entries(title) VALUES ('saved')`)
	require.NoError(t, err)
	spec := recallFTSSpec{
		label:    "broken test entries",
		table:    "broken_recall_entries",
		ftsTable: "broken_recall_entries_fts",
		ddl: `CREATE VIRTUAL TABLE IF NOT EXISTS broken_recall_entries_fts USING fts5(
			title, body, content='broken_recall_entries', content_rowid='rowid'
		);
		CREATE TRIGGER IF NOT EXISTS broken_recall_entries_ai AFTER INSERT ON broken_recall_entries BEGIN
			INSERT INTO broken_recall_entries_fts(rowid, title, body) VALUES (new.rowid, new.title, '');
		END;`,
	}
	_, err = ensureRecallFTSSpecLocked(ctx, d.getWriter(), spec, false)
	require.Error(t, err)
	var index, trigger bool
	require.NoError(t, d.getReader().QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='broken_recall_entries_fts'),
		 EXISTS(SELECT 1 FROM sqlite_master WHERE type='trigger' AND name='broken_recall_entries_ai')`,
	).Scan(&index, &trigger))
	assert.False(t, index)
	assert.False(t, trigger)
}

func TestRecallFallbackExcludesLookalikesFromBoundedCandidates(t *testing.T) {
	for _, state := range []string{"read-only", "pending repair"} {
		for _, index := range []string{"entries", "evidence"} {
			t.Run(state+"/"+index, func(t *testing.T) {
				ctx := t.Context()
				searcher := openRecallFallbackSearcherInState(t, index, state == "pending repair", func(d *DB) {
					seedRecallCrowdingEntries(t, d, index)
				})
				q := NormalizeRecallQuery(RecallQuery{Text: "dragon", Limit: MaxRecallEntryLimit})
				terms := recallQueryTerms(q.Text)
				var candidates []RecallEntry
				var err error
				if index == "entries" {
					candidates, err = searcher.listRecallEntryLikeCandidates(ctx, q, terms)
				} else {
					candidates, err = searcher.listRecallEvidenceLikeCandidates(ctx, q, terms)
				}
				require.NoError(t, err)
				require.LessOrEqual(t, len(candidates), RecallLimit(q.Limit))
				require.Len(t, candidates, 1)
				assert.Equal(t, "exact", candidates[0].ID)
			})
		}
	}
}

func TestRecallFallbackMatchesUnicodeRankerTokens(t *testing.T) {
	for _, state := range []string{"read-only", "pending repair"} {
		for _, index := range []string{"entries", "evidence"} {
			t.Run(state+"/"+index, func(t *testing.T) {
				searcher := openRecallFallbackSearcherInState(t, index, state == "pending repair", func(d *DB) {
					entry := RecallEntry{ID: "unicode", Type: "fact", Scope: "project", Status: "accepted", Title: "Ordinary note", SourceSessionID: "s"}
					if index == "entries" {
						entry.Title = "Kdragon"
					} else {
						entry.Evidence = []RecallEvidence{{SessionID: "s", Snippet: "Kdragon"}}
					}
					_, err := d.InsertRecallEntry(t.Context(), entry)
					require.NoError(t, err)
				})
				page, err := searcher.QueryRecallEntries(t.Context(), RecallQuery{Text: "kdragon"})
				require.NoError(t, err)
				require.Len(t, page.RecallEntries, 1)
				assert.Equal(t, "unicode", page.RecallEntries[0].ID)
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
		exact := "dragon"
		if index == "entries" {
			_, err = entry.ExecContext(ctx, "exact", exact)
			return err
		}
		if _, err := entry.ExecContext(ctx, "exact", "Ordinary note"); err != nil {
			return err
		}
		_, err = evidence.ExecContext(ctx, "exact", exact)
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
