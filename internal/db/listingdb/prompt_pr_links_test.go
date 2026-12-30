package listingdb

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/parser"
)

func TestPromptPRLinksGitHubDiffAndPatchFilter(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	for _, tt := range []struct{ id, suffix string }{
		{"plain", ""}, {"files", "/files"}, {"diff", ".diff"}, {"patch", ".patch"}, {"invalid", "a"},
	} {
		coretest.InsertSession(t, d.DB, tt.id, "project")
		msg := coretest.UserMsg(tt.id, 0, "Review https://github.com/owner/repo/pull/42"+tt.suffix)
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), tt.id, []db.Message{msg}))
	}

	pr, err := db.ParsePRFilter("owner/repo#42")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"plain", "files", "diff", "patch"}, listSortedIDs(t, d, db.SessionFilter{PR: pr}))
}

func TestPromptPRLinksArchiveUpgrade(t *testing.T) {
	t.Run("missing column", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "archive.db")
		d, err := db.OpenIsolated(t.Context(), path)
		require.NoError(t, err)
		t.Cleanup(func() {
			if d != nil {
				_ = d.Close()
			}
		})
		link, ok := parser.NewPRLink("https://github.com/o/r/pull/1", "o/r", 1)
		require.True(t, ok)
		s := db.Session{ID: "archived", Project: "project", Machine: "local", Agent: "chatgpt", PRLinks: []db.PRLink{link}}
		require.NoError(t, d.UpsertSession(t.Context(), s))
		require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(t.Context(), db.ArtifactSessionQueueTriggerDropsSQL); err != nil {
				return err
			}
			if _, err := tx.ExecContext(t.Context(), `ALTER TABLE sessions DROP COLUMN structured_pr_links`); err != nil {
				return err
			}
			return db.WriteUserVersion(t.Context(), tx, db.PromptPRLinksDataVersion-1)
		}))
		require.NoError(t, d.Close())
		d, err = db.OpenIsolated(t.Context(), path)
		require.NoError(t, err)
		structured, err := d.GetSessionStructuredPRLinks(t.Context(), s.ID)
		require.NoError(t, err)
		assert.Equal(t, []db.PRLink{link}, structured)
	})
	// An interrupted open can leave the archive at the old version after adding the column.
	t.Run("interrupted upgrade", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "archive.db")
		d, err := db.OpenIsolated(t.Context(), path)
		require.NoError(t, err)
		t.Cleanup(func() {
			if d != nil {
				_ = d.Close()
			}
		})
		first, ok := parser.NewPRLink("https://github.com/o/r/pull/1", "o/r", 1)
		require.True(t, ok)
		second, ok := parser.NewPRLink("https://github.com/o/r/pull/2", "o/r", 2)
		require.True(t, ok)
		prompt, ok := parser.NewPRLink("https://github.com/o/r/pull/42", "o/r", 42)
		require.True(t, ok)
		s := db.Session{ID: "interrupted", Project: "project", Machine: "local", Agent: "claude", PRLinks: []db.PRLink{first}}
		require.NoError(t, d.UpsertSession(t.Context(), s))
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), s.ID, []db.Message{{SessionID: s.ID, Role: "user", Content: "review " + prompt.URL}}))
		require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
			if err := db.WriteUserVersion(t.Context(), tx, db.PromptPRLinksDataVersion-1); err != nil {
				return err
			}
			// A version 183 binary writes pr_links and knows no structured column.
			_, err := tx.ExecContext(t.Context(), `UPDATE sessions SET pr_links=? WHERE id=?`, db.EncodePRLinks([]db.PRLink{first, second}), s.ID)
			return err
		}))
		require.NoError(t, d.Close())

		d, err = db.OpenIsolated(t.Context(), path)
		require.NoError(t, err)
		got, err := d.GetSession(t.Context(), s.ID)
		require.NoError(t, err)
		assert.Equal(t, []db.PRLink{first, second, prompt}, got.PRLinks)
		structured, err := d.GetSessionStructuredPRLinks(t.Context(), s.ID)
		require.NoError(t, err)
		assert.Equal(t, []db.PRLink{first, second}, structured)
	})
	t.Run("GitHub diff and patch links with missing source", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			archiveOnly bool
		}{{"source-backed", false}, {"archive-only", true}} {
			t.Run(tc.name, func(t *testing.T) {
				ctx := t.Context()
				root := t.TempDir()
				path := filepath.Join(root, "archive.db")
				missing := filepath.Join(root, "missing.jsonl")
				d, err := db.OpenIsolated(ctx, path)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, d.Close()) })

				const id = "stored-session"
				const promptID = "stored-prompt-only"
				const pr = "https://github.com/owner/repo/pull/"
				structured, ok := parser.NewPRLink(pr+"1", "owner/repo", 1)
				require.True(t, ok)
				bash, ok := parser.NewPRLink(pr+"2", "owner/repo", 2)
				require.True(t, ok)
				push, ok := parser.NewPRLink(pr+"3", "owner/repo", 3)
				require.True(t, ok)
				require.NoError(t, d.UpsertSession(ctx, db.Session{
					ID: id, Project: "project", Machine: "local", Agent: "claude", FilePath: &missing,
					MessageCount: 2, UserMessageCount: 1,
					PRLinks: []db.PRLink{structured},
				}))
				require.NoError(t, d.ReplaceSessionMessages(ctx, id, []db.Message{
					coretest.UserMsg(id, 0, "Review "+pr+"4.diff and "+pr+"5.patch"),
					{SessionID: id, Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{
						{ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"gh pr view 2 -R owner/repo"}`},
						{ToolName: "Task", Category: "Task", InputJSON: `{"prompt":"Review https://github.com/owner/repo/pull/6.patch"}`},
					}},
				}))
				require.NoError(t, d.UpsertSession(ctx, db.Session{
					ID: promptID, Project: "project", Machine: "local", Agent: "claude", FilePath: &missing,
					MessageCount: 1, UserMessageCount: 1,
				}))
				require.NoError(t, d.ReplaceSessionMessages(ctx, promptID, []db.Message{
					coretest.UserMsg(promptID, 0, "Also review "+pr+"5.patch"),
				}))
				if tc.archiveOnly {
					require.NoError(t, d.EnableArchiveOnly(ctx))
				}

				// Model the previous writer: a current schema, retained messages
				// and tool inputs, but no derivation marker or diff/patch links.
				legacyLinks := []db.PRLink{structured, bash, push}
				require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
					if _, err := tx.ExecContext(ctx, `UPDATE sessions SET pr_links=? WHERE id=?`, db.EncodePRLinks(legacyLinks), id); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `UPDATE sessions SET pr_links='' WHERE id=?`, promptID); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `INSERT INTO branch_pushes(session_id, repo, branch, call_at, pr_links)
						VALUES (?, 'owner/repo', 'feature', '2026-01-01T00:00:00Z', ?)`, id, db.EncodePRLinks([]db.PRLink{push})); err != nil {
						return err
					}
					if _, err := tx.ExecContext(ctx, `DELETE FROM stats WHERE key=?`, db.PRLinksDerivationVersionKey); err != nil {
						return err
					}
					// The older tool-only cursor already passed this session.
					if _, err := tx.ExecContext(ctx, `INSERT INTO stats(key, value) VALUES (?, ?)`,
						db.PRLinksBackfillStateKey, db.FormatPRLinksBackfillState(db.PRLinksBackfillScopeTools, "zz"),
					); err != nil {
						return err
					}
					return db.WriteUserVersion(ctx, tx, db.DataVersion)
				}))

				existingFilter, err := db.ParsePRFilter("owner/repo#2")
				require.NoError(t, err)
				require.Equal(t, []string{id}, listSortedIDs(t, New(d), db.SessionFilter{PR: existingFilter}))
				filter, err := db.ParsePRFilter("owner/repo#5")
				require.NoError(t, err)
				require.Empty(t, listSortedIDs(t, New(d), db.SessionFilter{PR: filter}))
				require.NoFileExists(t, missing)

				reopen := func() {
					t.Helper()
					require.NoError(t, d.Close())
					d, err = db.OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
					require.NoError(t, err)
					assert.False(t, d.NeedsResync())
					version, archiveOnly, err := db.ReadUserVersion(ctx, d.Reader())
					require.NoError(t, err)
					assert.Equal(t, db.DataVersion, version)
					assert.Equal(t, tc.archiveOnly, archiveOnly)
				}
				cursor := func() string {
					t.Helper()
					var value string
					require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT value FROM stats WHERE key=?`, db.PRLinksBackfillStateKey).Scan(&value))
					return value
				}
				reopen()
				assert.True(t, d.PRLinksBackfillPending.Load())
				require.Equal(t, db.FormatPRLinksBackfillState(db.PRLinksBackfillScopeAll, ""), cursor())
				stored, err := d.GetSession(ctx, id)
				require.NoError(t, err)
				assert.Equal(t, legacyLinks, stored.PRLinks, "daemon open should only queue recomputation")

				// An interrupted new run resumes its existing cursor, rather than
				// requeueing on every open or restoring the old tool-only cursor.
				resume := db.FormatPRLinksBackfillState(db.PRLinksBackfillScopeAll, "resume-before-session")
				require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `UPDATE stats SET value=? WHERE key=?`, resume, db.PRLinksBackfillStateKey)
					return err
				}))
				reopen()
				assert.Equal(t, resume, cursor())
				require.NoError(t, d.BackfillPRLinks(ctx))
				assert.False(t, d.PRLinksBackfillPending.Load())

				reopen()
				assert.False(t, d.PRLinksBackfillPending.Load())
				stored, err = d.GetSessionFull(ctx, id)
				require.NoError(t, err)
				assert.ElementsMatch(t, []string{pr + "1", pr + "2", pr + "3", pr + "4", pr + "5", pr + "6"}, coretest.PrLinkURLs(stored.PRLinks))
				assert.Equal(t, &missing, stored.FilePath)
				links, err := d.GetSessionStructuredPRLinks(ctx, id)
				require.NoError(t, err)
				assert.Equal(t, []db.PRLink{structured}, links)
				links, err = d.SessionBranchPushPRLinks(ctx, id)
				require.NoError(t, err)
				assert.Equal(t, []db.PRLink{push}, links)
				for number := 4; number <= 6; number++ {
					filter, err := db.ParsePRFilter(fmt.Sprintf("owner/repo#%d", number))
					require.NoError(t, err)
					want := []string{id}
					if number == 5 {
						want = append(want, promptID)
					}
					assert.ElementsMatch(t, want, listSortedIDs(t, New(d), db.SessionFilter{PR: filter}))
				}
				assert.NoFileExists(t, missing)
			})
		}
	})
}

func TestPRLinksBackfillRecomputesCombinedShortFlagCommands(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "v1.db")
	missing := filepath.Join(t.TempDir(), "missing.jsonl")
	d, err := db.OpenIsolated(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() {
		if d != nil {
			require.NoError(t, d.Close())
		}
	})

	const id = "short-flags-backfill"
	require.NoError(t, d.UpsertSession(ctx, db.Session{
		ID: id, Project: "project", Machine: "local", Agent: "claude", FilePath: &missing,
		MessageCount: 2, UserMessageCount: 1,
	}))
	require.NoError(t, d.ReplaceSessionMessages(ctx, id, []db.Message{
		coretest.UserMsg(id, 0, "merge it"),
		{SessionID: id, Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{
			{ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"gh pr merge 12 -R owner/repo -sd"}`},
			{ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"gh pr view -R owner/repo -- 13"}`},
		}},
	}))

	// Simulate an archive that already finished derivation version 1 without
	// extracting combined-flag or post-terminator gh pr commands.
	require.NoError(t, d.Update(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE sessions SET pr_links='' WHERE id=?`, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO stats(key, value) VALUES (?, 1)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			db.PRLinksDerivationVersionKey,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM stats WHERE key=?`, db.PRLinksBackfillStateKey); err != nil {
			return err
		}
		return db.WriteUserVersion(ctx, tx, db.DataVersion)
	}))

	require.NoError(t, d.Close())
	d, err = db.OpenDaemonWithProgress(ctx, path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	assert.True(t, d.PRLinksBackfillPending.Load())
	require.NoError(t, d.BackfillPRLinks(ctx))
	assert.False(t, d.PRLinksBackfillPending.Load())

	stored, err := d.GetSessionFull(ctx, id)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		"https://github.com/owner/repo/pull/12",
		"https://github.com/owner/repo/pull/13",
	}, coretest.PrLinkURLs(stored.PRLinks))

	filter, err := db.ParsePRFilter("owner/repo#12")
	require.NoError(t, err)
	assert.Equal(t, []string{id}, listSortedIDs(t, New(d), db.SessionFilter{PR: filter}))
}
