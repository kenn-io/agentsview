package recalldb

import (
	"context"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	corerecall "go.kenn.io/agentsview/internal/recall"
)

func TestOpenLegacyRecallFTS4WithoutReviewConstraint(t *testing.T) {
	for _, readOnly := range []bool{true, false} {
		name := "writable"
		if readOnly {
			name = "read_only"
		}
		t.Run(name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			path := d.Path()
			coretest.InsertSession(t, d.DB, "legacy-session", "project-a")
			_, err := d.InsertRecallEntry(ctx, RecallEntry{
				ID: "legacy-entry", Type: "fact", Scope: "project",
				Title: "orchid marker", Body: "Preserved archive content.",
				SourceSessionID: "legacy-session", ProvenanceOK: true,
				Evidence: []RecallEvidence{{
					SessionID: "legacy-session", MessageStartOrdinal: 1,
					MessageEndOrdinal: 1, Snippet: "heliotrope evidence",
				}},
			})
			require.NoError(t, err)
			// Older builds could create FTS4 indexes without a review-state CHECK.
			// Keep the current entry schema and reproduce their indexes and triggers.
			_, err = d.Writer().ExecContext(ctx, `
				DROP TRIGGER recall_entries_ai;
				DROP TRIGGER recall_entries_ad;
				DROP TRIGGER recall_entries_au;
				DROP TABLE recall_entries_fts;
				CREATE VIRTUAL TABLE recall_entries_fts USING fts4(
					title, body, trigger, tokenize=porter
				);
				INSERT INTO recall_entries_fts(rowid, title, body, trigger)
					SELECT rowid, title, body, trigger FROM recall_entries;
				CREATE TRIGGER recall_entries_ai AFTER INSERT ON recall_entries BEGIN
					INSERT INTO recall_entries_fts(rowid, title, body, trigger)
						VALUES (new.rowid, new.title, new.body, new.trigger);
				END;
				CREATE TRIGGER recall_entries_ad AFTER DELETE ON recall_entries BEGIN
					DELETE FROM recall_entries_fts WHERE rowid = old.rowid;
				END;
				CREATE TRIGGER recall_entries_au AFTER UPDATE ON recall_entries BEGIN
					DELETE FROM recall_entries_fts WHERE rowid = old.rowid;
					INSERT INTO recall_entries_fts(rowid, title, body, trigger)
						VALUES (new.rowid, new.title, new.body, new.trigger);
				END;
				DROP TRIGGER recall_evidence_ai;
				DROP TRIGGER recall_evidence_ad;
				DROP TRIGGER recall_evidence_au;
				DROP TABLE recall_evidence_fts;
				CREATE VIRTUAL TABLE recall_evidence_fts USING fts4(snippet, tokenize=porter);
				INSERT INTO recall_evidence_fts(rowid, snippet)
					SELECT id, snippet FROM recall_evidence;
				CREATE TRIGGER recall_evidence_ai AFTER INSERT ON recall_evidence BEGIN
					INSERT INTO recall_evidence_fts(rowid, snippet) VALUES (new.id, new.snippet);
				END;
				CREATE TRIGGER recall_evidence_ad AFTER DELETE ON recall_evidence BEGIN
					DELETE FROM recall_evidence_fts WHERE rowid = old.id;
				END;
				CREATE TRIGGER recall_evidence_au AFTER UPDATE ON recall_evidence BEGIN
					DELETE FROM recall_evidence_fts WHERE rowid = old.id;
					INSERT INTO recall_evidence_fts(rowid, snippet) VALUES (new.id, new.snippet);
				END;
			`)
			require.NoError(t, err)
			require.NoError(t, d.Close())

			// A second open must preserve the entries and working search indexes.
			for pass := range 2 {
				open := db.Open
				wantModule := "using fts5"
				if readOnly {
					open = db.OpenReadOnly
					wantModule = "using fts4"
				}
				reopenedCore, err := open(ctx, path)
				require.NoError(t, err)
				reopened := New(reopenedCore)
				t.Cleanup(func() { require.NoError(t, reopened.Close()) })
				if !readOnly && pass == 0 {
					reviewed, err := reopened.ReviewRecallEntry(ctx, "legacy-entry", RecallReviewApprove)
					require.NoError(t, err)
					assert.Equal(t, corerecall.ReviewStateHumanReviewed, reviewed.ReviewState)
				}
				for _, table := range []string{"recall_entries_fts", "recall_evidence_fts"} {
					var ddl string
					require.NoError(t, reopened.Reader().QueryRowContext(ctx,
						`SELECT sql FROM sqlite_master WHERE name = ?`, table,
					).Scan(&ddl))
					assert.Contains(t, strings.ToLower(ddl), wantModule)
				}
				for _, text := range []string{"orchid", "heliotrope"} {
					matches, err := reopened.ListRecallEntryTextCandidates(ctx, RecallQuery{
						Text: text, Limit: 10,
					})
					require.NoError(t, err)
					require.Len(t, matches, 1)
					assert.Equal(t, "legacy-entry", matches[0].ID)
					require.Len(t, matches[0].Evidence, 1)
					assert.Equal(t, "heliotrope evidence", matches[0].Evidence[0].Snippet)
				}
				require.NoError(t, reopened.Close())
			}
		})
	}
}

func TestOpenMigratesLegacyRecallReviewConstraint(t *testing.T) {
	for _, tc := range []struct {
		ftsModule, cancelTable string
		cancelOp               int
	}{
		{"fts5", "recall_entries_review_state_v2", sqlite3.SQLITE_INSERT},
		{"fts4", "recall_entries_review_state_v2", sqlite3.SQLITE_INSERT},
		{"fts5", "pragma_foreign_key_check", sqlite3.SQLITE_READ},
		{"fts4", "pragma_foreign_key_check", sqlite3.SQLITE_READ},
	} {
		t.Run(tc.ftsModule+"/"+tc.cancelTable, func(t *testing.T) {
			d := testDB(t)
			path := d.Path()
			coretest.InsertSession(t, d.DB, "review-migration-session", "agentsview")

			_, err := d.InsertRecallEntry(t.Context(), RecallEntry{
				ID: "legacy-old", Type: "fact", Scope: "project",
				Status:      corerecall.StatusArchived,
				ReviewState: corerecall.ReviewStateHumanReviewed,
				Title:       "Old preserved entry", Body: "Preserved before replacement.",
				SourceSessionID:     "review-migration-session",
				SupersededByEntryID: "legacy-new",
			})
			require.NoError(t, err)
			_, err = d.InsertRecallEntry(t.Context(), RecallEntry{
				ID: "legacy-new", Type: "fact", Scope: "project",
				Status:      corerecall.StatusAccepted,
				ReviewState: corerecall.ReviewStateUnreviewedAuto,
				Title:       "Migration marker", Body: "preservedmarker remains searchable",
				SourceSessionID:   "review-migration-session",
				SupersedesEntryID: "legacy-old",
				ProvenanceOK:      true,
				Evidence: []RecallEvidence{{
					SessionID:           "review-migration-session",
					MessageStartOrdinal: 2,
					MessageEndOrdinal:   4,
					Snippet:             "preserved migration evidence",
				}},
			})
			require.NoError(t, err)

			wantRowIDs := make(map[string]int64, 2)
			for _, id := range []string{"legacy-old", "legacy-new"} {
				var rowID int64
				require.NoError(t, d.Reader().QueryRow(t.Context(),
					`SELECT rowid FROM recall_entries WHERE id = ?`, id,
				).Scan(&rowID))
				wantRowIDs[id] = rowID
			}

			conn, err := d.Writer().Conn(t.Context())
			require.NoError(t, err)
			_, err = conn.ExecContext(t.Context(), `PRAGMA foreign_keys = OFF`)
			require.NoError(t, err)
			tx, err := conn.BeginTx(t.Context(), nil)
			require.NoError(t, err)
			_, err = tx.ExecContext(t.Context(), `
		CREATE TABLE recall_entries_legacy_review_check (
			id TEXT PRIMARY KEY,
			type TEXT NOT NULL,
			scope TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'accepted',
			review_state TEXT NOT NULL DEFAULT 'unreviewed_auto'
				CHECK (review_state IN (
					'human_reviewed', 'unreviewed_auto',
					'calibrated_auto', 'eval_raw'
				)),
			title TEXT NOT NULL,
			body TEXT NOT NULL,
			trigger TEXT NOT NULL DEFAULT '',
			confidence REAL,
			uncertainty TEXT NOT NULL DEFAULT '',
			project TEXT NOT NULL DEFAULT '',
			cwd TEXT NOT NULL DEFAULT '',
			git_branch TEXT NOT NULL DEFAULT '',
			agent TEXT NOT NULL DEFAULT '',
			source_session_id TEXT NOT NULL
				REFERENCES sessions(id) ON DELETE CASCADE,
			source_episode_id TEXT NOT NULL DEFAULT '',
			source_run_id TEXT NOT NULL DEFAULT '',
			extractor_method TEXT NOT NULL DEFAULT '',
			model TEXT NOT NULL DEFAULT '',
			transferable INTEGER NOT NULL DEFAULT 0,
			provenance_ok INTEGER NOT NULL DEFAULT 0,
			supersedes_entry_id TEXT NOT NULL DEFAULT '',
			superseded_by_entry_id TEXT NOT NULL DEFAULT '',
			created_at TEXT NOT NULL
				DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now')),
			updated_at TEXT NOT NULL
				DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ','now'))
		);
		INSERT INTO recall_entries_legacy_review_check (
			rowid, `+recallBaseCols+`
		) SELECT rowid, `+recallBaseCols+` FROM recall_entries;
		DROP TABLE recall_entries;
		ALTER TABLE recall_entries_legacy_review_check RENAME TO recall_entries;
	`)
			require.NoError(t, err)
			if tc.ftsModule == "fts4" {
				_, err = tx.ExecContext(t.Context(), `
			DROP TRIGGER recall_evidence_ai;
			DROP TRIGGER recall_evidence_ad;
			DROP TRIGGER recall_evidence_au;
			DROP TABLE recall_entries_fts;
			DROP TABLE recall_evidence_fts;
			CREATE VIRTUAL TABLE recall_entries_fts USING fts4(
				title, body, trigger, tokenize=porter
			);
			INSERT INTO recall_entries_fts(rowid, title, body, trigger)
				SELECT rowid, title, body, trigger FROM recall_entries;
			CREATE VIRTUAL TABLE recall_evidence_fts USING fts4(
				snippet, tokenize=porter
			);
			INSERT INTO recall_evidence_fts(rowid, snippet)
				SELECT id, snippet FROM recall_evidence;
			CREATE TRIGGER recall_evidence_au AFTER UPDATE ON recall_evidence BEGIN
				DELETE FROM recall_evidence_fts WHERE rowid = old.id;
				INSERT INTO recall_evidence_fts(rowid, snippet)
					VALUES (new.id, new.snippet);
			END;
		`)
				require.NoError(t, err)
			}
			require.NoError(t, tx.Commit())
			_, err = conn.ExecContext(t.Context(), `PRAGMA foreign_keys = ON`)
			require.NoError(t, err)

			var beforeFK int
			require.NoError(t, conn.QueryRowContext(t.Context(), `PRAGMA foreign_keys`).Scan(&beforeFK))
			require.Equal(t, 1, beforeFK)

			// Cancel during the entry copy or final foreign-key check. A later
			// open must still be able to migrate the intact original table.
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			require.NoError(t, conn.Raw(func(raw any) error {
				raw.(*sqlite3.SQLiteConn).RegisterAuthorizer(func(op int, table, _, _ string) int {
					if op == tc.cancelOp && table == tc.cancelTable {
						cancel()
					}
					return sqlite3.SQLITE_OK
				})
				return nil
			}))
			require.NoError(t, conn.Close())
			d.Mu.Lock()
			err = db.MigrateRecallReviewStateConstraintLocked(ctx, d.Writer())
			d.Mu.Unlock()
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			require.ErrorIs(t, err, context.Canceled)

			conn, err = d.Writer().Conn(t.Context())
			require.NoError(t, err)
			require.NoError(t, conn.Raw(func(raw any) error {
				raw.(*sqlite3.SQLiteConn).RegisterAuthorizer(nil)
				return nil
			}))
			var foreignKeys int
			require.NoError(t, conn.QueryRowContext(t.Context(), `PRAGMA foreign_keys`).Scan(&foreignKeys))
			assert.Equal(t, 1, foreignKeys)
			require.NoError(t, conn.Close())
			var legacySQL string
			require.NoError(t, d.Reader().QueryRowContext(t.Context(), `
		SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'recall_entries'
	`).Scan(&legacySQL))
			assert.Contains(t, legacySQL, "CHECK (review_state IN")
			require.NoError(t, d.Close())

			for pass := range 2 {
				reopenedCore, err := db.Open(t.Context(), path)
				require.NoError(t, err)
				reopened := New(reopenedCore)

				for id, wantRowID := range wantRowIDs {
					var gotRowID int64
					require.NoError(t, reopened.Reader().QueryRow(t.Context(),
						`SELECT rowid FROM recall_entries WHERE id = ?`, id,
					).Scan(&gotRowID))
					assert.Equal(t, wantRowID, gotRowID)
				}

				got, err := reopened.GetRecallEntry(t.Context(), "legacy-new")
				require.NoError(t, err)
				require.NotNil(t, got)
				require.Len(t, got.Evidence, 1)
				assert.Equal(t, "legacy-old", got.SupersedesEntryID)
				assert.Equal(t, "preserved migration evidence", got.Evidence[0].Snippet)

				matches, err := reopened.QueryRecallEntries(t.Context(), RecallQuery{
					Text:  "preservedmarker",
					Limit: 10,
				})
				require.NoError(t, err)
				require.Len(t, matches.RecallEntries, 1)
				assert.Equal(t, "legacy-new", matches.RecallEntries[0].ID)

				for _, table := range []string{"recall_entries_fts", "recall_evidence_fts"} {
					var ddl string
					require.NoError(t, reopened.Reader().QueryRow(t.Context(),
						`SELECT sql FROM sqlite_master WHERE name = ?`, table,
					).Scan(&ddl))
					assert.Contains(t, strings.ToLower(ddl), "using fts5")
				}
				direct, err := reopened.ListRecallFTSCandidates(t.Context(), RecallQuery{}, []string{"preservedmarker"})
				require.NoError(t, err)
				require.Len(t, direct, 1)
				assert.Equal(t, "legacy-new", direct[0].ID)
				evidence, err := reopened.listRecallEvidenceFTSCandidates(t.Context(), RecallQuery{}, []string{"migration"})
				require.NoError(t, err)
				require.Len(t, evidence, 1)
				assert.Equal(t, "legacy-new", evidence[0].ID)

				var tableSQL string
				require.NoError(t, reopened.Reader().QueryRow(t.Context(), `
			SELECT sql FROM sqlite_master
			WHERE type = 'table' AND name = 'recall_entries'
		`).Scan(&tableSQL))
				assert.NotContains(t, tableSQL, "CHECK (review_state IN")

				var broken int
				require.NoError(t, reopened.Reader().QueryRow(t.Context(),
					`SELECT count(*) FROM pragma_foreign_key_check`,
				).Scan(&broken))
				assert.Zero(t, broken)

				if pass == 0 {
					approved, err := reopened.ReviewRecallEntry(t.Context(), "legacy-new", RecallReviewApprove)
					require.NoError(t, err)
					assert.Equal(t, corerecall.ReviewStateHumanReviewed, approved.ReviewState)
					_, err = reopened.InsertRecallEntry(t.Context(), RecallEntry{
						ID: "rejected", Type: "fact", Scope: "project",
						Status:      corerecall.StatusAccepted,
						ReviewState: corerecall.ReviewStateUnreviewedAuto,
						Title:       "Rejected", Body: "Rejected after review.",
						SourceSessionID: "review-migration-session",
					})
					require.NoError(t, err)
					rejected, err := reopened.ReviewRecallEntry(t.Context(), "rejected", RecallReviewArchive)
					require.NoError(t, err)
					assert.Equal(t, corerecall.ReviewStateHumanRejected, rejected.ReviewState)
				}
				require.NoError(t, reopened.Close())
			}

			reopenedCore, err := db.Open(t.Context(), path)
			require.NoError(t, err)
			reopened := New(reopenedCore)
			t.Cleanup(func() { require.NoError(t, reopened.Close()) })
			got, err := reopened.GetRecallEntry(t.Context(), "rejected")
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, corerecall.ReviewStateHumanRejected, got.ReviewState)
			assert.Contains(t, got.Body, "Rejected")
		})
	}
}
