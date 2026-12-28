//go:build fts5

package usagedb

import (
	"context"
	"database/sql"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/ocr"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/db/projectdb"
)

func TestAnalyticsAndSearchChangesKeepUsageRevision(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "session", "project")
	require.NoError(t, d.BackfillImageTextOccurrences(ctx))
	analyticsBefore, err := d.ArchiveJournalRevision(ctx, db.ArchiveMetadataAnalyticsChangeRevisionKey, "analytics change")
	require.NoError(t, err)
	message := coretest.AsstMsgAt("session", 0, "read", "2024-06-01T09:00:00Z")
	content := coretest.TestInlineImageContent()
	message.ToolCalls = []db.ToolCall{{SessionID: "session", ToolName: "Read", Category: "Read", ResultContent: content}}
	coretest.InsertMessages(t, d.DB, message)
	analyticsAfter, err := d.ArchiveJournalRevision(ctx, db.ArchiveMetadataAnalyticsChangeRevisionKey, "analytics change")
	require.NoError(t, err)
	require.Equal(t, analyticsBefore, analyticsAfter)
	before, err := d.UsageChangeRevision(ctx)
	require.NoError(t, err)
	for _, query := range []string{
		`UPDATE messages SET content_length = 123 WHERE session_id = 'session'`,
		`UPDATE tool_calls SET observed_outcome = 'empty' WHERE session_id = 'session'`,
		`UPDATE sessions SET tool_retry_count = 3 WHERE id = 'session'`,
	} {
		_, err = d.Writer().ExecContext(ctx, query)
		require.NoError(t, err)
		after, err := d.UsageChangeRevision(ctx)
		require.NoError(t, err)
		assert.Equal(t, before, after)
		analyticsAfter, err := d.ArchiveJournalRevision(ctx, db.ArchiveMetadataAnalyticsChangeRevisionKey, "analytics change")
		require.NoError(t, err)
		analyticsBefore++
		assert.Equal(t, analyticsBefore, analyticsAfter)
	}
	identity, err := ocr.NewIdentity("test", "model", "revision")
	require.NoError(t, err)
	searchBefore, err := d.ArchiveJournalRevision(ctx, db.ArchiveMetadataSearchChangeRevisionKey, "search change")
	require.NoError(t, err)
	for _, tc := range []struct {
		write                       func() error
		analyticsDelta, searchDelta int64
	}{
		{func() error {
			_, err := d.Writer().ExecContext(ctx, `UPDATE messages SET dialogue_text = 'repaired' WHERE session_id = 'session'`)
			return err
		}, 0, 1},
		{func() error {
			_, err := d.Writer().ExecContext(ctx, `UPDATE sessions SET first_message = 'repaired' WHERE id = 'session'`)
			return err
		}, 1, 1},
		{func() error {
			return d.SaveImageText(ctx, db.RetainedToolResultImages(content)[0].SHA256, identity, "invoice", false)
		}, 0, 1},
		{func() error {
			return d.SaveImageText(ctx, db.RetainedToolResultImages(content)[0].SHA256, identity, "receipt", false)
		}, 0, 1},
		{func() error { return d.ClearImageText(ctx) }, 0, 2},
		{func() error { return d.BackfillImageTextOccurrences(ctx) }, 0, 1},
	} {
		require.NoError(t, tc.write())
		analyticsAfter, err := d.ArchiveJournalRevision(ctx, db.ArchiveMetadataAnalyticsChangeRevisionKey, "analytics change")
		require.NoError(t, err)
		analyticsBefore += tc.analyticsDelta
		assert.Equal(t, analyticsBefore, analyticsAfter)
		after, err := d.UsageChangeRevision(ctx)
		require.NoError(t, err)
		assert.Equal(t, before, after)
		searchAfter, err := d.ArchiveJournalRevision(ctx, db.ArchiveMetadataSearchChangeRevisionKey, "search change")
		require.NoError(t, err)
		assert.Equal(t, searchBefore+tc.searchDelta, searchAfter)
		searchBefore = searchAfter
	}
}

func TestUsageChangeJournal(t *testing.T) {
	for _, mode := range []struct {
		name string
		open func(testing.TB) *Usage
	}{
		{"normal", testDB},
		{"fresh", func(tb testing.TB) *Usage {
			tb.Helper()
			return New(coretest.TestFreshDB(tb))
		}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			d := mode.open(t)
			ctx := t.Context()
			for _, tc := range []struct {
				name  string
				write func(*testing.T, db.Session)
			}{
				{"append", func(t *testing.T, s db.Session) {
					t.Helper()
					require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: s.ID, Ordinal: 1, Role: "assistant", Content: "More", TokenUsage: []byte(`{"output_tokens":2}`)}}))
				}},
				{"message usage", func(t *testing.T, s db.Session) {
					t.Helper()
					require.NoError(t, d.ReplaceSessionMessages(ctx, s.ID, []db.Message{{SessionID: s.ID, Ordinal: 0, Role: "assistant", Content: "Hello", TokenUsage: []byte(`{"output_tokens":3}`)}}))
				}},
				{"usage events", func(t *testing.T, s db.Session) {
					t.Helper()
					require.NoError(t, d.ReplaceSessionUsageEvents(ctx, s.ID, []db.UsageEvent{{Source: "session", Model: "model-x", OutputTokens: 5}}))
				}},
				{"clear usage events", func(t *testing.T, s db.Session) {
					t.Helper()
					require.NoError(t, d.ReplaceSessionUsageEvents(ctx, s.ID, nil))
				}},
				{"rename", func(t *testing.T, s db.Session) {
					t.Helper()
					require.NoError(t, d.RenameSession(ctx, s.ID, new("New title")))
				}},
				{"session name", func(t *testing.T, s db.Session) {
					t.Helper()
					s.SessionName = new("Agent title")
					require.NoError(t, d.UpsertSession(ctx, s))
				}},
				{"parent link", func(t *testing.T, s db.Session) {
					t.Helper()
					_, err := d.Writer().ExecContext(ctx, "UPDATE sessions SET parent_session_id = ? WHERE id = ?", "parent", s.ID)
					require.NoError(t, err)
				}},
				{"parser parent", func(t *testing.T, s db.Session) {
					t.Helper()
					_, err := d.Writer().ExecContext(ctx, "UPDATE sessions SET parser_parent_session_id = ? WHERE id = ?", "parent", s.ID)
					require.NoError(t, err)
				}},
				{"external parent insert", func(t *testing.T, s db.Session) {
					t.Helper()
					_, err := d.Writer().ExecContext(ctx, `INSERT INTO session_external_parents(session_id, parent_session_id) VALUES (?, 'parent')`, s.ID)
					require.NoError(t, err)
				}},
				{"external parent delete", func(t *testing.T, s db.Session) {
					t.Helper()
					_, err := d.Writer().ExecContext(ctx, `DELETE FROM session_external_parents WHERE session_id = ?`, s.ID)
					require.NoError(t, err)
				}},
				{"relationship", func(t *testing.T, s db.Session) {
					t.Helper()
					s.RelationshipType = "subagent"
					require.NoError(t, d.UpsertSession(ctx, s))
				}},
				{"created at", func(t *testing.T, s db.Session) {
					t.Helper()
					_, err := d.Writer().ExecContext(ctx, "UPDATE sessions SET created_at = ? WHERE id = ?", "2026-07-01T10:00:00Z", s.ID)
					require.NoError(t, err)
				}},
				{"start time", func(t *testing.T, s db.Session) {
					t.Helper()
					s.StartedAt = new("2026-07-02T10:00:00Z")
					require.NoError(t, d.UpsertSession(ctx, s))
				}},
				{"end time", func(t *testing.T, s db.Session) {
					t.Helper()
					s.EndedAt = new("2026-07-02T11:00:00Z")
					require.NoError(t, d.UpsertSession(ctx, s))
				}},
				{"termination status", func(t *testing.T, s db.Session) {
					t.Helper()
					s.TerminationStatus = new("completed")
					require.NoError(t, d.UpsertSession(ctx, s))
				}},
				{"agent", func(t *testing.T, s db.Session) {
					t.Helper()
					s.Agent = "codex"
					require.NoError(t, d.UpsertSession(ctx, s))
				}},
				{"machine", func(t *testing.T, s db.Session) {
					t.Helper()
					s.Machine = "machine-b"
					require.NoError(t, d.UpsertSession(ctx, s))
				}},
				{"branch", func(t *testing.T, s db.Session) {
					t.Helper()
					s.GitBranch = "feature"
					require.NoError(t, d.UpsertSession(ctx, s))
				}},
				{"group", func(t *testing.T, s db.Session) {
					t.Helper()
					s.GroupKey = "group-a"
					require.NoError(t, d.UpsertSession(ctx, s))
				}},
				{"user messages", func(t *testing.T, s db.Session) {
					t.Helper()
					s.UserMessageCount = 2
					require.NoError(t, d.UpsertSession(ctx, s))
				}},
				{"automation", func(t *testing.T, s db.Session) {
					t.Helper()
					s.IsAutomated = true
					require.NoError(t, d.UpsertSession(ctx, s))
				}},
				{"soft delete", func(t *testing.T, s db.Session) {
					t.Helper()
					require.NoError(t, d.SoftDeleteSession(ctx, s.ID))
				}},
				{"restore", func(t *testing.T, s db.Session) {
					t.Helper()
					_, err := d.RestoreSession(ctx, s.ID)
					require.NoError(t, err)
				}},
				{"hard delete", func(t *testing.T, s db.Session) {
					t.Helper()
					require.NoError(t, d.DeleteSession(ctx, s.ID))
				}},
				{"reinsert", func(t *testing.T, s db.Session) {
					t.Helper()
					_, err := d.Writer().ExecContext(ctx, "DELETE FROM excluded_sessions WHERE id = ?", s.ID)
					require.NoError(t, err)
					require.NoError(t, d.UpsertSession(ctx, s))
				}},
				{"project", func(t *testing.T, s db.Session) {
					t.Helper()
					_, err := projectdb.New(d.DB).AssignSessionProject(ctx, s.ID, "project-b")
					require.NoError(t, err)
				}},
				{"atomic sync insert", func(t *testing.T, s db.Session) {
					t.Helper()
					result, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{Session: s}})
					require.NoError(t, err)
					assert.Equal(t, 1, result.WrittenSessions)
				}},
				{"atomic sync events", func(t *testing.T, s db.Session) {
					t.Helper()
					result, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
						Session: s, UsageEvents: []db.UsageEvent{{Source: "session", OutputTokens: 5}},
					}})
					require.NoError(t, err)
					assert.Equal(t, 1, result.WrittenSessions)
				}},
				{"atomic sync append", func(t *testing.T, s db.Session) {
					t.Helper()
					result, err := d.WriteSessionBatchAtomic(ctx, []db.SessionBatchWrite{{
						Session:  s,
						Messages: []db.Message{{SessionID: s.ID, Ordinal: 1, Role: "assistant", Content: "More", TokenUsage: []byte(`{"output_tokens":2}`)}},
					}})
					require.NoError(t, err)
					assert.Equal(t, 1, result.WrittenSessions)
				}},
			} {
				if mode.name == "fresh" && tc.name != "machine" {
					continue
				}
				t.Run(tc.name, func(t *testing.T) {
					s := db.Session{ID: tc.name, Project: "project-a", Machine: "machine-a", Agent: "claude", StartedAt: new("2026-07-01T10:00:00Z")}
					before, err := d.UsageChangeRevision(ctx)
					require.NoError(t, err)
					if tc.name == "atomic sync insert" {
						tc.write(t, s)
					} else {
						require.NoError(t, d.UpsertSession(ctx, s))
					}
					if tc.name == "machine" || tc.name == "atomic sync insert" {
						inserted, err := d.UsageChangeRevision(ctx)
						require.NoError(t, err)
						assert.Greater(t, inserted, before)
						ids, err := d.LoadUsageChanges(ctx, before, inserted)
						require.NoError(t, err)
						assert.Equal(t, []string{s.ID}, ids)
					}
					if tc.name == "atomic sync insert" {
						return
					}
					require.NoError(t, d.InsertMessages(ctx, []db.Message{{SessionID: s.ID, Ordinal: 0, Role: "assistant", Content: "Hello", TokenUsage: []byte(`{"output_tokens":1}`)}}))
					switch tc.name {
					case "external parent delete":
						_, err := d.Writer().ExecContext(ctx, `INSERT INTO session_external_parents(session_id, parent_session_id) VALUES (?, 'parent')`, s.ID)
						require.NoError(t, err)

					case "clear usage events":
						before, err = d.UsageChangeRevision(ctx)
						require.NoError(t, err)
						require.NoError(t, d.ReplaceSessionUsageEvents(ctx, s.ID, []db.UsageEvent{
							{Source: "session", Model: "model-x", OutputTokens: 5},
							{Source: "session", Model: "model-y", OutputTokens: 7},
						}))
						written, err := d.UsageChangeRevision(ctx)
						require.NoError(t, err)
						assert.Greater(t, written, before)
						ids, err := d.LoadUsageChanges(ctx, before, written)
						require.NoError(t, err)
						assert.Equal(t, []string{s.ID}, ids)
					case "atomic sync events":
						require.NoError(t, d.ReplaceSessionUsageEvents(ctx, s.ID, []db.UsageEvent{{Source: "session", OutputTokens: 1}}))
					case "restore":
						require.NoError(t, d.SoftDeleteSession(ctx, s.ID))
					case "reinsert":
						require.NoError(t, d.DeleteSession(ctx, s.ID))
					}
					if tc.name == "external parent insert" || tc.name == "external parent delete" {
						_, err := d.Writer().ExecContext(ctx, `UPDATE sessions SET sync_marker = '2000-01-01T00:00:00.000Z' WHERE id = ?`, s.ID)
						require.NoError(t, err)
					}
					before, err = d.UsageChangeRevision(ctx)
					require.NoError(t, err)
					tc.write(t, s)
					after, err := d.UsageChangeRevision(ctx)
					require.NoError(t, err)
					assert.Greater(t, after, before)
					ids, err := d.LoadUsageChanges(ctx, before, after)
					require.NoError(t, err)
					assert.Equal(t, []string{s.ID}, ids)
					if tc.name == "external parent insert" || tc.name == "external parent delete" {
						var marker string
						require.NoError(t, d.Reader().QueryRowContext(ctx, `SELECT sync_marker FROM sessions WHERE id = ?`, s.ID).Scan(&marker))
						assert.Greater(t, marker, "2000-01-01T00:00:00.000Z")
					}
				})
			}

			if mode.name == "fresh" {
				return
			}

			t.Run("no usage change", func(t *testing.T) {
				s := db.Session{ID: "unchanged", Project: "project-a", Machine: "machine-a", Agent: "claude"}
				require.NoError(t, d.UpsertSession(ctx, s))
				before, err := d.UsageChangeRevision(ctx)
				require.NoError(t, err)
				require.NoError(t, d.UpsertSession(ctx, s))
				_, err = d.SetSessionLabels(ctx, s.ID, []string{"review"})
				require.NoError(t, err)
				_, err = d.Writer().ExecContext(ctx, `UPDATE sessions SET local_modified_at = '2100-07-03T10:00:00.000Z', file_mtime = '2100-07-03T10:00:00.000Z', usage_generation = 'generation-only' WHERE id = ?`, s.ID)
				require.NoError(t, err)
				after, err := d.UsageChangeRevision(ctx)
				require.NoError(t, err)
				assert.Equal(t, before, after)
				ids, err := d.LoadUsageChanges(ctx, before, after)
				require.NoError(t, err)
				assert.Empty(t, ids)
			})

			t.Run("revision window", func(t *testing.T) {
				require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "first", Project: "project-a", Machine: "machine-a", Agent: "claude"}))
				first, err := d.UsageChangeRevision(ctx)
				require.NoError(t, err)
				require.NoError(t, d.UpsertSession(ctx, db.Session{ID: "second", Project: "project-a", Machine: "machine-a", Agent: "claude"}))
				second, err := d.UsageChangeRevision(ctx)
				require.NoError(t, err)
				ids, err := d.LoadUsageChanges(ctx, first, second)
				require.NoError(t, err)
				assert.Equal(t, []string{"second"}, ids)
				ids, err = d.LoadUsageChanges(ctx, second, second)
				require.NoError(t, err)
				assert.Empty(t, ids)
				_, err = d.LoadUsageChanges(ctx, second, first)
				assert.Error(t, err)
			})
		})
	}
}

func TestUsageChangeJournalSpawnEdgeUpdates(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	for _, id := range []string{"owner", "child-a", "child-b"} {
		coretest.KeptActivitySession(t, d.DB, id, "project-a", "2026-06-14")
	}
	result, err := d.Writer().ExecContext(ctx, `INSERT INTO tool_calls (message_id, session_id, tool_name, category, subagent_session_id)
		SELECT id, 'owner', 'Task', 'Task', 'child-a' FROM messages WHERE session_id = 'owner' AND ordinal = 0`)
	require.NoError(t, err)
	callID, err := result.LastInsertId()
	require.NoError(t, err)
	before, err := d.UsageChangeRevision(ctx)
	require.NoError(t, err)
	_, err = d.Writer().ExecContext(ctx, `UPDATE tool_calls SET subagent_session_id = 'child-b' WHERE id = ?`, callID)
	require.NoError(t, err)
	after, err := d.UsageChangeRevision(ctx)
	require.NoError(t, err)
	changed, err := d.LoadUsageChanges(ctx, before, after)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"child-a", "child-b"}, changed)
	before = after
	_, err = d.Writer().ExecContext(ctx, `UPDATE tool_calls SET subagent_session_id = 'owner' WHERE id = ?`, callID)
	require.NoError(t, err)
	after, err = d.UsageChangeRevision(ctx)
	require.NoError(t, err)
	changed, err = d.LoadUsageChanges(ctx, before, after)
	require.NoError(t, err)
	assert.Equal(t, []string{"child-b"}, changed)
	_, err = d.Writer().ExecContext(ctx, `DELETE FROM tool_calls WHERE id = ?`, callID)
	require.NoError(t, err)
	final, err := d.UsageChangeRevision(ctx)
	require.NoError(t, err)
	assert.Equal(t, after, final)
}

func TestUsageChangeJournalUsageEventUpdates(t *testing.T) {
	for _, tc := range []struct {
		name     string
		mutation string
		wantIDs  []string
	}{
		{"token correction", `UPDATE usage_events SET input_tokens = 20 WHERE session_id = 'source'`, []string{"source"}},
		{"identical update", `UPDATE usage_events SET input_tokens = 10 WHERE session_id = 'source'`, nil},
		{"move session", `UPDATE usage_events SET session_id = 'target' WHERE session_id = 'source'`, []string{"source", "target"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := testDB(t)
			ctx := t.Context()
			coretest.InsertSession(t, d.DB, "source", "project-a")
			coretest.InsertSession(t, d.DB, "target", "project-a")
			require.NoError(t, d.ReplaceSessionUsageEvents(ctx, "source", []db.UsageEvent{{Source: "session", Model: "model-x", InputTokens: 10}}))
			before, err := d.UsageChangeRevision(ctx)
			require.NoError(t, err)

			result, err := d.Writer().ExecContext(ctx, tc.mutation)
			require.NoError(t, err)
			rows, err := result.RowsAffected()
			require.NoError(t, err)
			require.EqualValues(t, 1, rows)
			after, err := d.UsageChangeRevision(ctx)
			require.NoError(t, err)
			if len(tc.wantIDs) == 0 {
				assert.Equal(t, before, after)
			} else {
				assert.Greater(t, after, before)
			}
			ids, err := d.LoadUsageChanges(ctx, before, after)
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.wantIDs, ids)
		})
	}
}

func TestUsageChangeJournalPersistsForOtherWriters(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "external", "project-a")
	before, err := d.UsageChangeRevision(ctx)
	require.NoError(t, err)
	other, err := sql.Open("sqlite3", db.MakeDSN(d.Path(), false))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, other.Close()) })
	_, err = other.ExecContext(ctx, `UPDATE sessions SET machine = 'machine-b' WHERE id = 'external'`)
	require.NoError(t, err)
	metadata, err := d.UsageChangeRevision(ctx)
	require.NoError(t, err)
	assert.Greater(t, metadata, before)
	ids, err := d.LoadUsageChanges(ctx, before, metadata)
	require.NoError(t, err)
	assert.Equal(t, []string{"external"}, ids)
	_, err = other.ExecContext(ctx, `INSERT INTO usage_events (session_id, source, model, output_tokens) VALUES ('external', 'session', 'model-x', 7)`)
	require.NoError(t, err)
	require.NoError(t, other.Close())
	path := d.Path()
	require.NoError(t, d.Close())
	reopenedCore, err := db.OpenIsolatedContext(ctx, path)
	require.NoError(t, err)
	reopened := New(reopenedCore)
	t.Cleanup(func() { require.NoError(t, reopened.Close()) })
	after, err := reopened.UsageChangeRevision(ctx)
	require.NoError(t, err)
	assert.Greater(t, after, metadata)
	ids, err = reopened.LoadUsageChanges(ctx, metadata, after)
	require.NoError(t, err)
	assert.Equal(t, []string{"external"}, ids)
}

// An archive written before the journal existed journals its sessions when it
// opens, so a change stream replay can find sessions without messages.
func TestUsageChangeJournalUpgradeJournalsExistingSessions(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "existing", "project-a")
	path := d.Path()
	require.NoError(t, d.Close())
	old, err := sql.Open("sqlite3", db.MakeDSN(path, false))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, old.Close()) })
	_, err = old.ExecContext(ctx, db.UsageChangeJournalTriggerDropsSQL+`
		DROP TABLE usage_session_changes;
		DELETE FROM archive_metadata WHERE key = 'usage_change_revision';`)
	require.NoError(t, err)
	require.NoError(t, old.Close())
	upgradedCore, err := db.OpenIsolatedContext(ctx, path)
	require.NoError(t, err)
	upgraded := New(upgradedCore)
	t.Cleanup(func() { require.NoError(t, upgraded.Close()) })
	before, err := upgraded.UsageChangeRevision(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), before)
	ids, err := upgraded.LoadUsageChanges(ctx, 0, before)
	require.NoError(t, err)
	assert.Equal(t, []string{"existing"}, ids)
	for _, query := range []string{
		`UPDATE sessions SET machine = 'machine-b' WHERE id = 'existing'`,
		`INSERT INTO usage_events (session_id, source, model, output_tokens) VALUES ('existing', 'session', 'model-x', 7)`,
		`INSERT INTO model_pricing (model_pattern) VALUES ('model-x')`,
	} {
		_, err := upgraded.Writer().ExecContext(ctx, query)
		require.NoError(t, err)
		after, err := upgraded.UsageChangeRevision(ctx)
		require.NoError(t, err)
		assert.Greater(t, after, before, query)
		before = after
	}
	ids, err = upgraded.LoadUsageChanges(ctx, 1, before)
	require.NoError(t, err)
	assert.Equal(t, []string{"existing"}, ids)
}

func TestUsageChangeJournalSurvivesCanceledMigration(t *testing.T) {
	t.Parallel()
	d := testDB(t)
	ctx := t.Context()
	coretest.InsertSession(t, d.DB, "external", "project-a")
	other, err := sql.Open("sqlite3", db.MakeDSN(d.Path(), false))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, other.Close()) })
	// Recreate an older schema so cancellation occurs during a column migration.
	_, err = other.ExecContext(ctx, `ALTER TABLE excluded_sessions DROP COLUMN include_codex_pages`)
	require.NoError(t, err)
	before, err := d.UsageChangeRevision(ctx)
	require.NoError(t, err)
	migrationCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	err = d.MigrateColumns(migrationCtx, func(progress db.OpenProgress) {
		if progress.Detail == "Adding column excluded_sessions.include_codex_pages" {
			cancel()
		}
	}, false, false)
	require.Error(t, err)
	require.ErrorIs(t, migrationCtx.Err(), context.Canceled)
	_, err = other.ExecContext(ctx, `UPDATE sessions SET machine = 'machine-b' WHERE id = 'external'`)
	require.NoError(t, err)
	after, err := d.UsageChangeRevision(ctx)
	require.NoError(t, err)
	assert.Greater(t, after, before)
	ids, err := d.LoadUsageChanges(ctx, before, after)
	require.NoError(t, err)
	assert.Equal(t, []string{"external"}, ids)
}

func TestUsageChangeJournalPricingIgnoresMetadataAndUnchangedRows(t *testing.T) {
	d := testDB(t)
	ctx := t.Context()
	before, err := d.UsageChangeRevision(ctx)
	require.NoError(t, err)
	require.NoError(t, d.SetPricingMetaContext(ctx, "_last_fetch", "2026-07-01T10:00:00Z"))
	require.NoError(t, d.SetPricingMetaContext(ctx, "_last_fetch", "2026-07-02T10:00:00Z"))
	after, err := d.UsageChangeRevision(ctx)
	require.NoError(t, err)
	assert.Equal(t, before, after)

	for _, tc := range []struct {
		table  string
		insert string
		column string
		value  any
	}{
		{"model_pricing", `INSERT INTO model_pricing (model_pattern) VALUES ('model-x')`, "input_microdollars_per_mtok", 100},
		{"model_pricing_bands", `INSERT INTO model_pricing_bands (model_pattern, above_input_tokens, input_microdollars_per_mtok, output_microdollars_per_mtok, cache_creation_microdollars_per_mtok, cache_read_microdollars_per_mtok) VALUES ('model-x', 1000, 0, 0, 0, 0)`, "input_microdollars_per_mtok", 200},
		{"genai_pricing", `INSERT INTO genai_pricing (singleton, version, source, data_json) VALUES (1, 'v1', 'test', '{}')`, "data_json", `{"price":3}`},
	} {
		t.Run(tc.table, func(t *testing.T) {
			before, err := d.UsageChangeRevision(ctx)
			require.NoError(t, err)
			_, err = d.Writer().ExecContext(ctx, tc.insert)
			require.NoError(t, err)
			inserted, err := d.UsageChangeRevision(ctx)
			require.NoError(t, err)
			assert.Greater(t, inserted, before)
			var pricingRevision int64
			require.NoError(t, d.Reader().QueryRowContext(ctx, `
				SELECT CAST(value AS INTEGER) FROM archive_metadata
				WHERE key = ?`, db.ArchiveMetadataUsagePricingRevisionKey).Scan(&pricingRevision))
			assert.Equal(t, inserted, pricingRevision)
			ids, err := d.LoadUsageChanges(ctx, before, inserted)
			require.NoError(t, err)
			assert.Empty(t, ids)
			_, err = d.Writer().ExecContext(ctx, "UPDATE "+tc.table+" SET "+tc.column+" = "+tc.column)
			require.NoError(t, err)
			unchanged, err := d.UsageChangeRevision(ctx)
			require.NoError(t, err)
			assert.Equal(t, inserted, unchanged)
			require.NoError(t, d.Reader().QueryRowContext(ctx, `
				SELECT CAST(value AS INTEGER) FROM archive_metadata
				WHERE key = ?`, db.ArchiveMetadataUsagePricingRevisionKey).Scan(&pricingRevision))
			assert.Equal(t, inserted, pricingRevision)
			_, err = d.Writer().ExecContext(ctx, "UPDATE "+tc.table+" SET "+tc.column+" = ?", tc.value)
			require.NoError(t, err)
			changed, err := d.UsageChangeRevision(ctx)
			require.NoError(t, err)
			assert.Greater(t, changed, unchanged)
			require.NoError(t, d.Reader().QueryRowContext(ctx, `
				SELECT CAST(value AS INTEGER) FROM archive_metadata
				WHERE key = ?`, db.ArchiveMetadataUsagePricingRevisionKey).Scan(&pricingRevision))
			assert.Equal(t, changed, pricingRevision)
			ids, err = d.LoadUsageChanges(ctx, before, changed)
			require.NoError(t, err)
			assert.Empty(t, ids)
		})
	}

	t.Run("unrelated session write", func(t *testing.T) {
		var beforePricingRevision int64
		require.NoError(t, d.Reader().QueryRowContext(ctx, `
			SELECT CAST(value AS INTEGER) FROM archive_metadata
			WHERE key = ?`, db.ArchiveMetadataUsagePricingRevisionKey).Scan(&beforePricingRevision))
		coretest.InsertSession(t, d.DB, "unrelated-session", "project-a")
		var afterPricingRevision int64
		require.NoError(t, d.Reader().QueryRowContext(ctx, `
			SELECT CAST(value AS INTEGER) FROM archive_metadata
			WHERE key = ?`, db.ArchiveMetadataUsagePricingRevisionKey).Scan(&afterPricingRevision))
		assert.Equal(t, beforePricingRevision, afterPricingRevision)
	})
}
