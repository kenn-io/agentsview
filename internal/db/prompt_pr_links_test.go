package db_test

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

func TestPromptPRLinksStoredMessages(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	s := db.Session{ID: "session", Project: "project", Machine: "local", Agent: "claude"}
	link, ok := parser.NewPRLink("https://github.com/o/r/pull/1", "o/r", 1)
	require.True(t, ok)
	s.PRLinks = []db.PRLink{link}
	require.NoError(t, d.UpsertSession(t.Context(), s))
	msgs := []db.Message{
		{SessionID: s.ID, Ordinal: 1, Role: "user", IsSystem: true, Content: "https://github.com/o/r/pull/3"},
		{SessionID: s.ID, Ordinal: 2, Role: "user", SourceSubtype: "tool_result", Content: "https://github.com/o/r/pull/4"},
		{SessionID: s.ID, Ordinal: 3, Role: "user", IsCompactBoundary: true, Content: "https://github.com/o/r/pull/5"},
		{SessionID: s.ID, Ordinal: 4, Role: "user", Content: "<task-notification>https://github.com/o/r/pull/6</task-notification>"},
		{SessionID: s.ID, Ordinal: 5, Role: "user", Content: "<bash-stdout>https://github.com/o/r/pull/7</bash-stdout>"},
		{SessionID: s.ID, Ordinal: 6, Role: "user", Content: "review https://github.com/o/r/pull/8"},
		{SessionID: s.ID, Ordinal: 7, Role: "user", Content: "https://github.com/o/r/pull/11 <system-reminder>https://github.com/o/r/pull/10</system-reminder> <system-reminder source=\"workbuddy\">https://github.com/o/r/pull/12</system-reminder> https://github.com/o/r/pull/13"},
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), s.ID, msgs))
	got, err := d.GetSession(t.Context(), s.ID)
	require.NoError(t, err)
	require.Len(t, got.PRLinks, 4)
	assert.Equal(t, "https://github.com/o/r/pull/1", got.PRLinks[0].URL)
	assert.Equal(t, "https://github.com/o/r/pull/8", got.PRLinks[1].URL)
	assert.Equal(t, "https://github.com/o/r/pull/11", got.PRLinks[2].URL)
	assert.Equal(t, "https://github.com/o/r/pull/13", got.PRLinks[3].URL)
}

func TestPromptPRLinksUsagePolicyWithRetainedHistory(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	s := db.Session{ID: "history", Project: "project", Machine: "local", Agent: "claude"}
	require.NoError(t, d.UpsertSession(t.Context(), s))
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{{SessionID: s.ID, Role: "user", Content: "https://github.com/o/r/pull/42"}}))
	d.SetArchiveContent(config.ArchiveContentUsage)
	require.NoError(t, d.UpsertSession(t.Context(), s))
	got, err := d.GetSession(t.Context(), s.ID)
	require.NoError(t, err)
	assert.Empty(t, got.PRLinks)
}

func TestPromptPRLinksBatchAndStagedDialogueReplacement(t *testing.T) {
	for _, method := range []string{"single", "batch", "staged", "content"} {
		t.Run(method, func(t *testing.T) {
			d := coretest.Open(t)
			s := db.Session{ID: "dialogue", Project: "project", Machine: "local", Agent: "claude"}
			require.NoError(t, d.UpsertSession(t.Context(), s))
			first, second := "https://github.com/o/r/pull/1", "https://github.com/o/r/pull/2"
			msg := db.Message{SessionID: s.ID, Role: "user", Content: first + " non-dialogue " + second, DialogueText: &first}
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), s.ID, []db.Message{msg}))
			got, err := d.GetSession(t.Context(), s.ID)
			require.NoError(t, err)
			require.Len(t, got.PRLinks, 1)
			assert.Equal(t, "https://github.com/o/r/pull/1", got.PRLinks[0].URL)
			msg.DialogueText = &second
			switch method {
			case "single":
				require.NoError(t, d.ReplaceSessionMessages(t.Context(), s.ID, []db.Message{msg}))
			case "batch":
				_, err := d.WriteSessionBatchContext(t.Context(), []db.SessionBatchWrite{{Session: s, Messages: []db.Message{msg}, ReplaceMessages: true}})
				require.NoError(t, err)
			case "staged":
				require.NoError(t, d.WriteSessionBatchStaged(t.Context(), db.SessionBatchWrite{Session: s, Messages: []db.Message{msg}, ReplaceMessages: true}, coretest.NewScratchStagedResults(t), nil, nil))
			default:
				require.NoError(t, d.ReplaceSessionContent(t.Context(), s.ID, []db.Message{msg}, db.SessionSignalUpdate{}, nil))
			}
			got, err = d.GetSession(t.Context(), s.ID)
			require.NoError(t, err)
			require.Len(t, got.PRLinks, 1)
			assert.Equal(t, "https://github.com/o/r/pull/2", got.PRLinks[0].URL)
		})
	}
}

func TestPromptPRLinksStructuredChanges(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	first, ok := parser.NewPRLink("https://github.com/o/r/pull/1", "o/r", 1)
	require.True(t, ok)
	second, ok := parser.NewPRLink("https://github.com/o/r/pull/2", "o/r", 2)
	require.True(t, ok)
	s := db.Session{ID: "structured", Project: "project", Machine: "local", Agent: "claude", PRLinks: []db.PRLink{first, second}}
	require.NoError(t, d.UpsertSession(t.Context(), s))
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), s.ID, []db.Message{{SessionID: s.ID, Role: "user", Content: "https://github.com/o/r/pull/3"}}))
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), s.ID, []db.Message{{SessionID: s.ID, Role: "user", Content: "Different prompt"}}))
	got, err := d.GetSession(t.Context(), s.ID)
	require.NoError(t, err)
	assert.Equal(t, []db.PRLink{first, second}, got.PRLinks)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), s.ID, []db.Message{{SessionID: s.ID, Role: "user", Content: first.URL}}))
	s.PRLinks = nil
	require.NoError(t, d.UpsertSession(t.Context(), s))
	got, err = d.GetSession(t.Context(), s.ID)
	require.NoError(t, err)
	assert.Equal(t, []db.PRLink{first}, got.PRLinks)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), s.ID, nil))
	got, err = d.GetSession(t.Context(), s.ID)
	require.NoError(t, err)
	assert.Empty(t, got.PRLinks)
}

func TestToolPRLinksArchiveUpgrade(t *testing.T) {
	for _, tc := range []struct {
		name, category, field string
		prompt, command       string
		want                  []string
	}{
		{"tool upgrade", "Bash", "command", "review https://github.com/example/repo/pull/41", "gh pr view 42 -R github.com/example/repo", []string{"https://github.com/example/repo/pull/41", "https://github.com/example/repo/pull/42"}},
		{"task pull", "Task", "prompt", "", "https://github.com/example/repo/pull/44", []string{"https://github.com/example/repo/pull/44"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "archive.db")
			d, err := db.OpenIsolated(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() {
				if d != nil {
					_ = d.Close()
				}
			})
			s := db.Session{ID: "tool-upgrade", Project: "project", Machine: "local", Agent: "claude"}
			require.NoError(t, d.UpsertSession(t.Context(), s))
			messages := []db.Message{{SessionID: s.ID, Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: tc.category, Category: tc.category, InputJSON: `{"` + tc.field + `":"` + tc.command + `"}`}}}}
			if tc.prompt != "" {
				messages = append(messages, db.Message{SessionID: s.ID, Ordinal: 0, Role: "user", Content: tc.prompt})
			}
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), s.ID, messages))
			require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
				promptLinks := ""
				if tc.prompt != "" {
					promptLinks = db.EncodePRLinks(db.PromptPRLinks(messages))
				}
				if _, err := tx.ExecContext(t.Context(), `UPDATE sessions SET pr_links=? WHERE id=?`, promptLinks, s.ID); err != nil {
					return err
				}
				return db.WriteUserVersion(t.Context(), tx, db.ToolPRLinksDataVersionForTest-1)
			}))
			require.NoError(t, d.Close())
			d, err = db.OpenIsolatedWithArchiveContent(t.Context(), path, config.ArchiveContentFull)
			require.NoError(t, err)
			got, err := d.GetSession(t.Context(), s.ID)
			require.NoError(t, err)
			var urls []string
			for _, link := range got.PRLinks {
				urls = append(urls, link.URL)
			}
			assert.Equal(t, tc.want, urls)
		})
	}
}

func TestToolPRLinksStoredMessages(t *testing.T) {
	t.Parallel()
	d := coretest.Open(t)
	s := db.Session{ID: "tool-links", Project: "project", Machine: "local", Agent: "claude"}
	require.NoError(t, d.UpsertSession(t.Context(), s))
	message := func(ordinal int, category, input string) db.Message {
		return db.Message{SessionID: s.ID, Ordinal: ordinal, Role: "assistant", ToolCalls: []db.ToolCall{{ToolName: category, Category: category, InputJSON: input}}}
	}
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), s.ID, []db.Message{message(0, "Bash", `{"command":"gh pr view 42 -R example/repo"}`)}))
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{message(1, "Task", `{"prompt":"Review https://github.com/example/repo/pull/43"}`)}))
	got, err := d.GetSession(t.Context(), s.ID)
	require.NoError(t, err)
	require.Len(t, got.PRLinks, 2)
	assert.Equal(t, 42, got.PRLinks[0].Number)
	assert.Equal(t, 43, got.PRLinks[1].Number)
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), s.ID, []db.Message{message(0, "Bash", `{"command":"gh pr view 44 -R example/repo"}`)}))
	got, err = d.GetSession(t.Context(), s.ID)
	require.NoError(t, err)
	require.Len(t, got.PRLinks, 1)
	assert.Equal(t, 44, got.PRLinks[0].Number)
}

func TestPRLinksDeferredDaemonBackfill(t *testing.T) {
	structuredLink, ok := parser.NewPRLink("https://github.com/example/repo/pull/1", "example/repo", 1)
	require.True(t, ok)

	for _, tc := range []struct {
		name        string
		fromVersion int
	}{
		{name: "from pre-prompt version", fromVersion: db.PromptPRLinksDataVersion - 1},
		{name: "from pre-tool version", fromVersion: db.ToolPRLinksDataVersionForTest - 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "archive.db")
			d, err := db.OpenIsolated(t.Context(), path)
			require.NoError(t, err)
			t.Cleanup(func() {
				if d != nil {
					_ = d.Close()
				}
			})

			promptSession := db.Session{ID: "s-prompt", Project: "project", Machine: "local", Agent: "claude", PRLinks: []db.PRLink{structuredLink}}
			bashSession := db.Session{ID: "s-bash", Project: "project", Machine: "local", Agent: "claude"}
			taskSession := db.Session{ID: "s-task", Project: "project", Machine: "local", Agent: "claude"}
			plainSession := db.Session{ID: "s-plain", Project: "project", Machine: "local", Agent: "claude"}
			for _, s := range []db.Session{promptSession, bashSession, taskSession, plainSession} {
				require.NoError(t, d.UpsertSession(t.Context(), s))
			}

			require.NoError(t, d.ReplaceSessionMessages(t.Context(), promptSession.ID, []db.Message{
				{SessionID: promptSession.ID, Ordinal: 0, Role: "user", Content: "review https://github.com/example/repo/pull/2"},
			}))
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), bashSession.ID, []db.Message{
				{SessionID: bashSession.ID, Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{
					{ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"gh pr view 3 -R example/repo"}`},
				}},
			}))
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), taskSession.ID, []db.Message{
				{SessionID: taskSession.ID, Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{
					{ToolName: "Task", Category: "Task", InputJSON: `{"prompt":"check https://github.com/example/repo/pull/4"}`},
				}},
			}))
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), plainSession.ID, []db.Message{
				{SessionID: plainSession.ID, Ordinal: 0, Role: "user", Content: "just a normal prompt"},
				{SessionID: plainSession.ID, Ordinal: 1, Role: "assistant", ToolCalls: []db.ToolCall{
					{ToolName: "Bash", Category: "Bash", InputJSON: `{"command":"git status"}`},
				}},
			}))

			const sentinelModified = "2020-01-01T00:00:00.000Z"
			require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
				if tc.fromVersion < db.PromptPRLinksDataVersion {
					if _, err := tx.ExecContext(t.Context(), `UPDATE sessions SET structured_pr_links='', pr_links=? WHERE id=?`, db.EncodePRLinks([]db.PRLink{structuredLink}), promptSession.ID); err != nil {
						return err
					}
				} else if _, err := tx.ExecContext(t.Context(), `UPDATE sessions SET pr_links=? WHERE id=?`, db.EncodePRLinks([]db.PRLink{structuredLink}), promptSession.ID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(t.Context(), `UPDATE sessions SET pr_links='' WHERE id IN (?,?,?)`, bashSession.ID, taskSession.ID, plainSession.ID); err != nil {
					return err
				}
				if _, err := tx.ExecContext(t.Context(), `UPDATE sessions SET local_modified_at=? WHERE id=?`, sentinelModified, plainSession.ID); err != nil {
					return err
				}
				return db.WriteUserVersion(t.Context(), tx, tc.fromVersion)
			}))
			require.NoError(t, d.Close())
			d = nil

			// Daemon open advances user_version and copies legacy structured links
			// without blocking on prompt/tool derivation.
			d, err = db.OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
			require.NoError(t, err)
			assert.True(t, d.PRLinksBackfillPending.Load())

			gotBash, err := d.GetSession(t.Context(), bashSession.ID)
			require.NoError(t, err)
			assert.Empty(t, gotBash.PRLinks, "daemon open should defer PR link derivation")

			// A second daemon open (e.g. startup worker handoff or restart before
			// backfill completes) keeps the durable pending state intact.
			require.NoError(t, d.Close())
			d = nil
			d, err = db.OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
			require.NoError(t, err)
			assert.True(t, d.PRLinksBackfillPending.Load())

			require.NoError(t, d.BackfillPRLinks(t.Context()))
			assert.False(t, d.PRLinksBackfillPending.Load())
			gotBash, err = d.GetSession(t.Context(), bashSession.ID)
			require.NoError(t, err)
			assert.Equal(t, []string{"https://github.com/example/repo/pull/3"}, coretest.PrLinkURLs(gotBash.PRLinks))
			gotTask, err := d.GetSession(t.Context(), taskSession.ID)
			require.NoError(t, err)
			assert.Equal(t, []string{"https://github.com/example/repo/pull/4"}, coretest.PrLinkURLs(gotTask.PRLinks))
			gotPrompt, err := d.GetSession(t.Context(), promptSession.ID)
			require.NoError(t, err)
			wantPrompt := []string{structuredLink.URL}
			if tc.fromVersion < db.PromptPRLinksDataVersion {
				wantPrompt = append(wantPrompt, "https://github.com/example/repo/pull/2")
			}
			assert.Equal(t, wantPrompt, coretest.PrLinkURLs(gotPrompt.PRLinks))

			gotPlain, err := d.GetSession(t.Context(), plainSession.ID)
			require.NoError(t, err)
			assert.Empty(t, gotPlain.PRLinks)

			var plainModified string
			require.NoError(t, d.Reader().QueryRowContext(t.Context(), `SELECT local_modified_at FROM sessions WHERE id=?`, plainSession.ID).Scan(&plainModified))
			assert.Equal(t, sentinelModified, plainModified, "unchanged session must not be rewritten")

			var markerCount int
			require.NoError(t, d.Reader().QueryRowContext(t.Context(), `SELECT count(*) FROM stats WHERE key=?`, db.PRLinksBackfillStateKey).Scan(&markerCount))
			assert.Zero(t, markerCount)
		})
	}
}

func TestPRLinksDeferredBackfillResumesAcrossBatches(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	d, err := db.OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() {
		if d != nil {
			_ = d.Close()
		}
	})

	total := db.PRLinksBackfillBatchSizeForTest() + 10
	firstID := "codex:0000:first"
	boundaryID := fmt.Sprintf("codex:%04d:with:colons", db.PRLinksBackfillBatchSizeForTest()-1)
	lastID := fmt.Sprintf("codex:%04d:last", total-1)

	for i := range total {
		id := fmt.Sprintf("codex:%04d:item", i)
		switch i {
		case 0:
			id = firstID
		case db.PRLinksBackfillBatchSizeForTest() - 1:
			id = boundaryID
		case total - 1:
			id = lastID
		}
		require.NoError(t, d.UpsertSession(t.Context(), db.Session{ID: id, Project: "project", Machine: "local", Agent: "codex"}))
		require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, []db.Message{
			{SessionID: id, Ordinal: 0, Role: "assistant", ToolCalls: []db.ToolCall{
				{ToolName: "Bash", Category: "Bash", InputJSON: fmt.Sprintf(`{"command":"gh pr view %d -R example/repo"}`, i+1)},
			}},
		}))
	}
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `UPDATE sessions SET pr_links=''`); err != nil {
			return err
		}
		return db.WriteUserVersion(t.Context(), tx, db.ToolPRLinksDataVersionForTest-1)
	}))
	require.NoError(t, d.Close())
	d = nil

	d, err = db.OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	require.True(t, d.PRLinksBackfillPending.Load())

	// Commit only the first batch, stopping before the tail batch.
	done, err := db.BackfillPRLinksBatchForTest(d, t.Context())
	require.NoError(t, err)
	assert.False(t, done)
	assert.True(t, d.PRLinksBackfillPending.Load())

	gotFirst, err := d.GetSession(t.Context(), firstID)
	require.NoError(t, err)
	assert.Equal(t, []string{"https://github.com/example/repo/pull/1"}, coretest.PrLinkURLs(gotFirst.PRLinks))

	gotBoundary, err := d.GetSession(t.Context(), boundaryID)
	require.NoError(t, err)
	assert.Equal(t, []string{fmt.Sprintf("https://github.com/example/repo/pull/%d", db.PRLinksBackfillBatchSizeForTest())}, coretest.PrLinkURLs(gotBoundary.PRLinks))

	gotLast, err := d.GetSession(t.Context(), lastID)
	require.NoError(t, err)
	assert.Empty(t, gotLast.PRLinks, "second batch should not have run yet")

	var cursor string
	require.NoError(t, d.Reader().QueryRowContext(t.Context(), `SELECT value FROM stats WHERE key=?`, db.PRLinksBackfillStateKey).Scan(&cursor))
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `CREATE TRIGGER fail_pr_backfill BEFORE UPDATE OF pr_links ON sessions BEGIN SELECT RAISE(ABORT, 'pr backfill failed'); END`)
		return err
	}))
	require.Error(t, d.BackfillPRLinks(t.Context()))
	assert.True(t, d.PRLinksBackfillPending.Load())
	var failedCursor string
	require.NoError(t, d.Reader().QueryRowContext(t.Context(), `SELECT value FROM stats WHERE key=?`, db.PRLinksBackfillStateKey).Scan(&failedCursor))
	assert.Equal(t, cursor, failedCursor)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `DROP TRIGGER fail_pr_backfill`)
		return err
	}))

	// A non-daemon open resumes from the persisted cursor (including colons in
	// the session ID) and finishes the remaining batch synchronously.
	require.NoError(t, d.Close())
	d = nil
	d, err = db.OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	assert.False(t, d.PRLinksBackfillPending.Load())

	gotLast, err = d.GetSession(t.Context(), lastID)
	require.NoError(t, err)
	assert.Equal(t, []string{fmt.Sprintf("https://github.com/example/repo/pull/%d", total)}, coretest.PrLinkURLs(gotLast.PRLinks))
}

func TestPRLinksBackfillUnknownState(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "archive.db")
	d, err := db.OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO stats(key, value) VALUES (?, ?)`, db.PRLinksBackfillStateKey, "2:all:cursor")
		return err
	}))
	require.NoError(t, d.Close())

	d, err = db.OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
	if d != nil {
		defer d.Close()
	}
	require.ErrorContains(t, err, "PR link backfill state")
}

func TestPRLinksBackfillFreshArchive(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "fresh.db")
	d, err := db.OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	assert.False(t, d.PRLinksBackfillPending.Load())
}

func TestPRLinksBackfillUsageOnly(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "usage.db")
	d, err := db.OpenIsolated(t.Context(), path)
	require.NoError(t, err)
	s := db.Session{ID: "usage-s", Project: "project", Machine: "local", Agent: "claude"}
	require.NoError(t, d.UpsertSession(t.Context(), s))
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), s.ID, []db.Message{
		{SessionID: s.ID, Ordinal: 0, Role: "user", Content: "review https://github.com/example/repo/pull/50"},
	}))
	require.NoError(t, d.Update(t.Context(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(t.Context(), `UPDATE sessions SET pr_links=''`); err != nil {
			return err
		}
		return db.WriteUserVersion(t.Context(), tx, db.PromptPRLinksDataVersion-1)
	}))
	require.NoError(t, d.Close())

	// Queue via full daemon open, then reopen under usage-only policy.
	d, err = db.OpenDaemonWithProgress(t.Context(), path, config.ArchiveContentFull, nil)
	require.NoError(t, err)
	require.True(t, d.PRLinksBackfillPending.Load())
	require.NoError(t, d.Close())

	d, err = db.OpenIsolatedWithArchiveContent(t.Context(), path, config.ArchiveContentUsage)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, d.Close()) })
	assert.False(t, d.PRLinksBackfillPending.Load())
	got, err := d.GetSession(t.Context(), s.ID)
	require.NoError(t, err)
	assert.Empty(t, got.PRLinks)
}
