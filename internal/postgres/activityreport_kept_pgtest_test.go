//go:build pgtest

package postgres

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

func pgKeptSession(t *testing.T, d *archivedb.DB, id, project, date string) {
	t.Helper()
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID: id, Project: project, Machine: "test-machine", Agent: "claude",
		CreatedAt: date + "T10:00:00Z", StartedAt: new(date + "T10:00:00Z"), EndedAt: new(date + "T10:01:00Z"), MessageCount: 2,
	}))
	require.NoError(t, d.ReplaceSessionMessages(t.Context(), id, []db.Message{
		{SessionID: id, Ordinal: 0, Role: "user", Content: "question", Timestamp: date + "T10:00:00Z"},
		{SessionID: id, Ordinal: 1, Role: "assistant", Content: "answer", Timestamp: date + "T10:01:00Z", Model: "kept-model", TokenUsage: []byte(`{"output_tokens":500}`)},
	}))
}

func pgKeptIdentity(session string, day int) export.ProjectIdentityObservation {
	return export.ProjectIdentityObservation{
		SessionID: session, Project: "project-a", Machine: "test-machine", RootPath: "/work/project-a",
		GitRemote: "https://example.com/team/project-a.git", ObservedAt: time.Date(2026, 6, day, 11, 0, 0, 0, time.UTC),
	}
}

func pgKeptPush(t *testing.T, syncer *Sync, full bool) {
	t.Helper()
	result, err := syncer.Push(t.Context(), full, nil)
	require.NoError(t, err)
	require.Empty(t, result.Errors)
}

func pgKeptBuild(t *testing.T, store *Store, f db.AnalyticsFilter, q activity.Query, wantUsage bool) activity.CandidateArtifacts {
	t.Helper()
	loaded := false
	artifacts, err := store.BuildActivityReportArtifacts(t.Context(), f, q, func(p activity.Progress) {
		loaded = loaded || p.Phase == activity.ProgressLoadingUsage
	})
	require.NoError(t, err)
	assert.Equal(t, wantUsage, loaded)
	return artifacts
}

func requirePGKeptEqual(t *testing.T, want, got activity.CandidateArtifacts) {
	t.Helper()
	a, err := activity.ArtifactDigest(want)
	require.NoError(t, err)
	b, err := activity.ArtifactDigest(got)
	require.NoError(t, err)
	assert.Equal(t, a, b)
}

func TestPGActivityReportKeptVersion1Journal(t *testing.T) {
	t.Parallel()
	local, syncer, store := newUsageJournalFixture(t)
	pgKeptSession(t, local, "past", "project-a", "2026-06-14")
	pgKeptPush(t, syncer, false)
	_, err := syncer.pg.ExecContext(t.Context(), `UPDATE sync_metadata SET value='1' WHERE key='usage_change_journal_version'`)
	require.NoError(t, err)
	q, f := pgDayQuery(t, "2026-06-14", "UTC"), db.AnalyticsFilter{Timezone: "UTC"}
	first := pgKeptBuild(t, store, f, q, true)
	second := pgKeptBuild(t, store, f, q, false)
	requirePGKeptEqual(t, first, second)
}

func TestPGActivityReportKeptChanges(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		timezone string
		keep     bool
		full     bool
		checkSQL bool
		prepare  func(*testing.T, *archivedb.DB)
		write    func(*testing.T, *archivedb.DB)
		store    func(*Store)
		check    func(*testing.T, activity.CandidateArtifacts)
	}{
		{name: "next day", keep: true, prepare: func(t *testing.T, d *archivedb.DB) {
			t.Helper()
			require.NoError(t, d.UpsertProjectIdentityObservation(t.Context(), pgKeptIdentity("past", 14)))
		}, write: func(t *testing.T, d *archivedb.DB) {
			t.Helper()
			pgKeptSession(t, d, "next", "project-a", "2026-06-15")
			session, err := d.GetSession(t.Context(), "next")
			require.NoError(t, err)
			require.NotNil(t, session)
			_, err = d.WriteSessionBatchAtomic(t.Context(), []db.SessionBatchWrite{{
				Session: *session, IdentityObservation: pgKeptIdentity("next", 15), IdentitySnapshotProject: &session.Project,
			}})
			require.NoError(t, err)
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.Len(t, a.Sessions, 1)
		}},
		{name: "excluded project", keep: true, write: func(t *testing.T, d *archivedb.DB) {
			t.Helper()
			pgKeptSession(t, d, "excluded", "project-b", "2026-06-14")
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.Len(t, a.Sessions, 1)
		}},
		{name: "late import in New York", timezone: "America/New_York", write: func(t *testing.T, d *archivedb.DB) {
			t.Helper()
			require.NoError(t, d.UpsertSession(t.Context(), db.Session{
				ID: "late", Project: "project-a", Machine: "test-machine", Agent: "claude",
				CreatedAt: "2026-06-15T02:00:00Z", StartedAt: new("2026-06-15T02:00:00Z"), EndedAt: new("2026-06-15T02:01:00Z"), MessageCount: 2,
			}))
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "late", []db.Message{
				{SessionID: "late", Ordinal: 0, Role: "user", Content: "question", Timestamp: "2026-06-15T02:00:00Z"},
				{SessionID: "late", Ordinal: 1, Role: "assistant", Content: "answer", Timestamp: "2026-06-15T02:01:00Z", Model: "kept-model", TokenUsage: []byte(`{"output_tokens":500}`)},
			}))
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.Len(t, a.Sessions, 2)
			assert.Equal(t, 1000, a.Report.Totals.OutputTokens)
		}},
		{name: "hard delete", full: true, write: func(t *testing.T, d *archivedb.DB) {
			t.Helper()
			require.NoError(t, d.DeleteSession(t.Context(), "past"))
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.Empty(t, a.Sessions)
		}},
		{name: "restore", prepare: func(t *testing.T, d *archivedb.DB) {
			t.Helper()
			require.NoError(t, d.SoftDeleteSession(t.Context(), "past"))
		}, write: func(t *testing.T, d *archivedb.DB) {
			t.Helper()
			_, err := d.RestoreSession(t.Context(), "past")
			require.NoError(t, err)
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.Len(t, a.Sessions, 1)
		}},
		{name: "redate", write: func(t *testing.T, d *archivedb.DB) {
			t.Helper()
			pgKeptSession(t, d, "past", "project-a", "2026-06-17")
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.Empty(t, a.Sessions)
		}},
		{name: "rename", write: func(t *testing.T, d *archivedb.DB) {
			t.Helper()
			require.NoError(t, d.RenameSession(t.Context(), "past", new("Renamed report session")))
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			require.Len(t, a.Sessions, 1)
			assert.Equal(t, "Renamed report session", a.Sessions[0].Title)
		}},
		{name: "catalog pricing", write: func(t *testing.T, d *archivedb.DB) {
			t.Helper()
			require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{ModelPattern: "kept-model", OutputPerMTok: money.MustParseDollars("10")}}))
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.Equal(t, money.MustParseDollars("0.005"), a.Report.Totals.Cost)
		}},
		{name: "custom pricing", store: func(store *Store) {
			store.SetCustomPricing(map[string]config.CustomModelRate{"kept-model": {OutputMicrodollarsPerMTok: 20_000_000}})
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.Equal(t, money.MustParseDollars("0.01"), a.Report.Totals.Cost)
		}},
		{name: "project identity", write: func(t *testing.T, d *archivedb.DB) {
			t.Helper()
			require.NoError(t, d.UpsertProjectIdentityObservation(t.Context(), pgKeptIdentity("past", 14)))
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.NotEmpty(t, a.Report.Projects)
		}},
		{name: "terminal after range", write: func(t *testing.T, d *archivedb.DB) {
			t.Helper()
			pgKeptSession(t, d, "old", "project-a", "2026-06-12")
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "old", []db.Message{{
				SessionID: "old", Ordinal: 0, Role: "assistant", Content: "tool", Timestamp: "2026-06-12T10:00:00Z",
				ToolCalls: []db.ToolCall{{ToolUseID: "call", ToolName: "shell", ResultEvents: []db.ToolResultEvent{{Source: "tool_execution", Status: "completed", Timestamp: "2026-06-16T10:00:00Z"}}}},
			}}))
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.Len(t, a.Sessions, 2)
		}},
		{name: "ineligible Claude peer", keep: true, checkSQL: true, prepare: func(t *testing.T, d *archivedb.DB) {
			t.Helper()
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "past", []db.Message{{SessionID: "past", Ordinal: 0, Role: "assistant", Content: "answer", Timestamp: "2026-06-14T10:01:00Z", Model: "kept-model", TokenUsage: []byte(`{"output_tokens":500}`), ClaudeMessageID: "shared-message", ClaudeRequestID: "shared-request"}}))
		}, write: func(t *testing.T, d *archivedb.DB) {
			t.Helper()
			pgKeptSession(t, d, "peer", "project-b", "2026-06-15")
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "peer", []db.Message{{SessionID: "peer", Ordinal: 0, Role: "assistant", Content: "no usage", Timestamp: "2026-06-15T10:01:00Z", Model: "kept-model", ClaudeMessageID: "shared-message", ClaudeRequestID: "shared-request"}}))
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.Equal(t, 500, a.Report.Totals.OutputTokens)
		}},
		{name: "excluded Claude peer", full: true, prepare: func(t *testing.T, d *archivedb.DB) {
			t.Helper()
			pgKeptSession(t, d, "peer", "project-b", "2026-06-14")
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "past", []db.Message{{SessionID: "past", Ordinal: 0, Role: "assistant", Content: "partial", Timestamp: "2026-06-14T10:00:00Z", Model: "kept-model", TokenUsage: []byte(`{"output_tokens":5}`), ClaudeMessageID: "shared-message", ClaudeRequestID: "shared-request"}}))
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "peer", []db.Message{{SessionID: "peer", Ordinal: 0, Role: "assistant", Content: "complete", Timestamp: "2026-06-14T10:01:00Z", Model: "kept-model", TokenUsage: []byte(`{"output_tokens":631}`), ClaudeMessageID: "shared-message", ClaudeRequestID: "shared-request"}}))
		}, write: func(t *testing.T, d *archivedb.DB) {
			t.Helper()
			require.NoError(t, d.DeleteSession(t.Context(), "peer"))
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.Equal(t, 5, a.Report.Totals.OutputTokens)
		}},
		{name: "Claude peer of peer", keep: true, checkSQL: true, prepare: func(t *testing.T, d *archivedb.DB) {
			t.Helper()
			pgKeptSession(t, d, "peer", "project-b", "2026-06-14")
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "past", []db.Message{{SessionID: "past", Ordinal: 0, Role: "assistant", Content: "partial", Timestamp: "2026-06-14T10:00:00Z", Model: "kept-model", TokenUsage: []byte(`{"output_tokens":5}`), ClaudeMessageID: "message-a", ClaudeRequestID: "request-a"}}))
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "peer", []db.Message{
				{SessionID: "peer", Ordinal: 0, Role: "assistant", Content: "complete", Timestamp: "2026-06-14T10:01:00Z", Model: "kept-model", TokenUsage: []byte(`{"output_tokens":631}`), ClaudeMessageID: "message-a", ClaudeRequestID: "request-a"},
				{SessionID: "peer", Ordinal: 1, Role: "assistant", Content: "other", Timestamp: "2026-06-14T10:02:00Z", Model: "kept-model", TokenUsage: []byte(`{"output_tokens":900}`), ClaudeMessageID: "message-b", ClaudeRequestID: "request-b"},
			}))
		}, write: func(t *testing.T, d *archivedb.DB) {
			t.Helper()
			pgKeptSession(t, d, "other", "project-b", "2026-06-15")
			require.NoError(t, d.ReplaceSessionMessages(t.Context(), "other", []db.Message{{SessionID: "other", Ordinal: 0, Role: "assistant", Content: "other", Timestamp: "2026-06-15T10:01:00Z", Model: "kept-model", TokenUsage: []byte(`{"output_tokens":1000}`), ClaudeMessageID: "message-b", ClaudeRequestID: "request-b"}}))
		}, check: func(t *testing.T, a activity.CandidateArtifacts) {
			t.Helper()
			assert.Equal(t, 631, a.Report.Totals.OutputTokens)
		}},
	} {
		for _, partial := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/partial=%t", tc.name, partial), func(t *testing.T) {
				d, syncer, store := newUsageJournalFixture(t)
				if tc.checkSQL && !partial {
					store.DB().SetMaxOpenConns(1)
				}
				pgKeptSession(t, d, "past", "project-a", "2026-06-14")
				if tc.prepare != nil {
					tc.prepare(t, d)
				}
				tz := tc.timezone
				if tz == "" {
					tz = "UTC"
				}
				q, f := pgDayQuery(t, "2026-06-14", tz), db.AnalyticsFilter{Timezone: tz, Project: "project-a"}
				if partial {
					q.Partial = true
					q.EffectiveEnd = q.RangeEnd.Add(-time.Second)
				}
				pgKeptPush(t, syncer, false)
				before := pgKeptBuild(t, store, f, q, true)
				if tc.write != nil {
					tc.write(t, d)
				}
				if tc.store != nil {
					tc.store(store)
				}
				pgKeptPush(t, syncer, tc.full)
				changed := pgKeptBuild(t, store, f, q, partial || !tc.keep)
				if tc.checkSQL && !partial {
					var prepared int
					require.NoError(t, store.DB().QueryRowContext(t.Context(), `SELECT count(*)
					FROM pg_prepared_statements WHERE statement LIKE 'SELECT EXISTS (%'
					AND statement LIKE '%m.claude_message_id != %'`).Scan(&prepared))
					assert.Zero(t, prepared, "kept Activity overlap check must plan with its actual parameters")
				}
				tc.check(t, changed)
				a, err := activity.ArtifactDigest(before)
				require.NoError(t, err)
				b, err := activity.ArtifactDigest(changed)
				require.NoError(t, err)
				if tc.keep {
					assert.Equal(t, a, b)
				} else {
					assert.NotEqual(t, a, b)
				}
				store.runtimeState().activityKept.DeleteSlots(func(string) bool { return true })
				store.runtimeState().activityInputs.DeleteSlots(func(string) bool { return true })
				requirePGKeptEqual(t, changed, pgKeptBuild(t, store, f, q, true))
			})
		}
	}
}

func TestPGActivityReportKeptPushDuringBuild(t *testing.T) {
	t.Parallel()
	local, syncer, store := newUsageJournalFixture(t)
	pgKeptSession(t, local, "past", "project-a", "2026-06-14")
	pgKeptPush(t, syncer, false)
	q, f := pgDayQuery(t, "2026-06-14", "UTC"), db.AnalyticsFilter{Timezone: "UTC"}
	pushed := false
	_, err := store.BuildActivityReportArtifacts(t.Context(), f, q, func(p activity.Progress) {
		if p.Phase == activity.ProgressLoadingUsage {
			require.NoError(t, local.RenameSession(t.Context(), "past", new("Renamed during build")))
			pgKeptPush(t, syncer, false)
			pushed = true
		}
	})
	require.NoError(t, err)
	require.True(t, pushed)
	changed := pgKeptBuild(t, store, f, q, true)
	require.Len(t, changed.Sessions, 1)
	assert.Equal(t, "Renamed during build", changed.Sessions[0].Title)
	store.runtimeState().activityKept.DeleteSlots(func(string) bool { return true })
	requirePGKeptEqual(t, changed, pgKeptBuild(t, store, f, q, true))
}

func TestPGActivityReportKeptBypasses(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"partial", "hosted", "missing journal", "unreadable journal", "active", "stale", "unclean", "clean, active"} {
		t.Run(mode, func(t *testing.T) {
			q, f := pgDayQuery(t, "2026-06-14", "UTC"), db.AnalyticsFilter{Timezone: "UTC"}
			wantTokens := 500
			var store *Store
			var syncer *Sync
			if mode == "hosted" {
				fixture := newProjectionFixture(t)
				m, _ := fixture.accept(t, "device-a", "capture-a", "")
				p := projectionOutcome("usage transcript")
				r := &p.Outcome.Results[0].Result
				start := time.Date(2026, 6, 14, 10, 0, 0, 0, time.UTC)
				r.Session.StartedAt = start
				r.Session.EndedAt = start.Add(time.Minute)
				r.Messages[0].Timestamp = start
				r.Messages[1].Timestamp = start.Add(time.Minute)
				require.NoError(t, fixture.sink.Project(t.Context(), fixture.lease(t, m), m, p))
				hosted, err := newHostedAdapter(t.Context(), fixture.runtime, fixture.tenant)
				require.NoError(t, err)
				store = hosted.physical
				wantTokens = 7
			} else {
				var local *archivedb.DB
				local, syncer, store = newUsageJournalFixture(t)
				pgKeptSession(t, local, "past", "project-a", "2026-06-14")
				pgKeptPush(t, syncer, false)
			}
			switch mode {
			case "active", "stale", "unclean", "clean, active":
				f.Termination = mode
				wantTokens = 0
			case "partial":
				var err error
				q, err = activity.ResolveQuery(activity.QueryInput{Preset: "day", Date: "2026-06-14", Timezone: "UTC"}, time.Date(2026, 6, 14, 12, 0, 0, 0, time.UTC))
				require.NoError(t, err)
			case "missing journal":
				_, err := syncer.pg.ExecContext(t.Context(), dropUsageChangeJournalSQL)
				require.NoError(t, err)
			case "unreadable journal":
				reader, err := NewStore(t.Context(), newUsageJournalRole(t, syncer, `GRANT SELECT ON ALL TABLES IN SCHEMA `+syncer.schema+` TO ROLE; REVOKE SELECT ON usage_session_changes FROM ROLE`), syncer.schema, true)
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, reader.Close()) })
				store = reader
			}
			for range 2 {
				assert.Equal(t, wantTokens, pgKeptBuild(t, store, f, q, true).Report.Totals.OutputTokens)
			}
		})
	}
}

func TestPGActivityReportKeptJournalRecreated(t *testing.T) {
	t.Parallel()
	local, syncer, store := newUsageJournalFixture(t)
	pgKeptSession(t, local, "past", "project-a", "2026-06-14")
	pgKeptPush(t, syncer, false)
	q, f := pgDayQuery(t, "2026-06-14", "UTC"), db.AnalyticsFilter{Timezone: "UTC"}
	require.Len(t, pgKeptBuild(t, store, f, q, true).Sessions, 1)
	_, err := syncer.pg.ExecContext(t.Context(), dropUsageChangeJournalSQL)
	require.NoError(t, err)
	require.NoError(t, local.DeleteSession(t.Context(), "past"))
	// Publish while the journal is absent, then reinstall it as a schema reset does.
	pgKeptPush(t, syncer, true)
	ensureUsageChangeJournalPG(t.Context(), syncer.pg)
	require.Empty(t, pgKeptBuild(t, store, f, q, true).Sessions)
}

func TestPGActivityReportKeptSpawnEdgeChangesLauncher(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, syncer, store := newUsageJournalFixture(t)
	pgKeptSession(t, local, "parent", "project-a", "2026-06-12")
	pgKeptSession(t, local, "owner", "project-b", "2026-06-12")
	pgKeptSession(t, local, "child", "project-b", "2026-06-14")
	_, err := local.SetSessionExternalParent(ctx, "child", "parent")
	require.NoError(t, err)
	pgKeptPush(t, syncer, false)
	_, err = syncer.pg.ExecContext(ctx, `DROP FUNCTION mark_activity_spawn() CASCADE; UPDATE sync_metadata SET value='3' WHERE key='usage_change_journal_version'`)
	require.NoError(t, err)
	require.NoError(t, EnsureSchema(ctx, syncer.pg, syncer.schema))
	q, f := pgDayQuery(t, "2026-06-14", "UTC"), db.AnalyticsFilter{Timezone: "UTC", Project: "project-a"}
	assert.Equal(t, 1, pgKeptBuild(t, store, f, q, true).Report.InteractivePeak.Agents)
	pgKeptBuild(t, store, f, q, false)
	_, err = syncer.pg.ExecContext(ctx, `INSERT INTO tool_calls (session_id, tool_name, category, message_ordinal, subagent_session_id) VALUES ('owner', 'Task', 'Task', 0, 'child')`)
	require.NoError(t, err)
	assert.Zero(t, pgKeptBuild(t, store, f, q, true).Report.InteractivePeak.Agents)
	_, err = syncer.pg.ExecContext(ctx, `UPDATE tool_calls SET subagent_session_id = 'parent' WHERE session_id = 'owner'`)
	require.NoError(t, err)
	assert.Equal(t, 1, pgKeptBuild(t, store, f, q, true).Report.InteractivePeak.Agents)
	_, err = syncer.pg.ExecContext(ctx, `UPDATE tool_calls SET subagent_session_id = 'child' WHERE session_id = 'owner'`)
	require.NoError(t, err)
	assert.Zero(t, pgKeptBuild(t, store, f, q, true).Report.InteractivePeak.Agents)
	_, err = syncer.pg.ExecContext(ctx, `DELETE FROM tool_calls WHERE session_id = 'owner' AND subagent_session_id = 'child'`)
	require.NoError(t, err)
	assert.Equal(t, 1, pgKeptBuild(t, store, f, q, true).Report.InteractivePeak.Agents)
}

func TestPGActivityReportKeptLauncherChange(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, syncer, store := newUsageJournalFixture(t)
	pgKeptSession(t, local, "parent", "project-a", "2026-06-12")
	pgKeptSession(t, local, "child", "project-b", "2026-06-14")
	pgKeptPush(t, syncer, false)
	q, f := pgDayQuery(t, "2026-06-14", "UTC"), db.AnalyticsFilter{Timezone: "UTC", Project: "project-a"}
	assert.Zero(t, pgKeptBuild(t, store, f, q, true).Report.Peak.Agents)
	pgKeptBuild(t, store, f, q, false)
	_, err := local.SetSessionExternalParent(ctx, "child", "parent")
	require.NoError(t, err)
	pgKeptPush(t, syncer, false)
	assert.Equal(t, 1, pgKeptBuild(t, store, f, q, true).Report.InteractivePeak.Agents)
	pgKeptBuild(t, store, f, q, false)
	parent, err := local.GetSession(ctx, "parent")
	require.NoError(t, err)
	parent.IsAutomated = true
	require.NoError(t, local.UpsertSession(ctx, *parent))
	require.NoError(t, local.BumpLocalModifiedAt(ctx, parent.ID))
	pgKeptPush(t, syncer, false)
	automated := pgKeptBuild(t, store, f, q, true)
	assert.Zero(t, automated.Report.InteractivePeak.Agents)
	store.runtimeState().activityKept.DeleteSlots(func(string) bool { return true })
	store.runtimeState().activityInputs.DeleteSlots(func(string) bool { return true })
	requirePGKeptEqual(t, automated, pgKeptBuild(t, store, f, q, true))
	parent.IsAutomated = false
	require.NoError(t, local.UpsertSession(ctx, *parent))
	require.NoError(t, local.BumpLocalModifiedAt(ctx, parent.ID))
	pgKeptPush(t, syncer, false)
	assert.Equal(t, 1, pgKeptBuild(t, store, f, q, true).Report.InteractivePeak.Agents)
	_, err = local.ClearSessionExternalParent(ctx, "child")
	require.NoError(t, err)
	pgKeptPush(t, syncer, false)
	cleared := pgKeptBuild(t, store, f, q, true)
	assert.Zero(t, cleared.Report.InteractivePeak.Agents)
	store.runtimeState().activityKept.DeleteSlots(func(string) bool { return true })
	store.runtimeState().activityInputs.DeleteSlots(func(string) bool { return true })
	requirePGKeptEqual(t, cleared, pgKeptBuild(t, store, f, q, true))
}

func TestPGPushedTranscriptReferenceKeepsLauncherLinkedWorker(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	local, syncer, store := newUsageJournalFixture(t)
	// The launcher runs on an earlier day, so the day's peak counts only
	// the worker it launched.
	pgKeptSession(t, local, "launcher", "project-a", "2026-06-12")
	pgKeptSession(t, local, "worker", "project-b", "2026-06-14")
	require.NoError(t, local.UpsertSession(ctx, db.Session{
		ID: "bot", Project: "project-b", Machine: "test-machine", Agent: "claude", IsAutomated: true,
		CreatedAt: "2026-06-14T10:00:00Z", StartedAt: new("2026-06-14T10:00:00Z"), MessageCount: 1,
	}))
	for _, id := range []string{"worker", "bot"} {
		_, err := local.SetSessionExternalParent(ctx, id, "launcher")
		require.NoError(t, err)
	}
	// A transcript pushed from another archive names both workers in tool
	// calls. The references do not show that the transcript launched them.
	_, err := local.ApplySessionPush(ctx,
		db.SessionPushReceipt{SessionID: "pushed", SourceOrigin: "push-0123456789abcdef0123456789abcdef", PayloadHash: "fixture"},
		db.SessionBatchWrite{
			Session: db.Session{ID: "pushed", Project: "project-b", Agent: "claude", CreatedAt: "2026-06-14T10:00:00Z", StartedAt: new("2026-06-14T10:00:00Z"), MessageCount: 1, UserMessageCount: 1},
			Messages: []db.Message{{
				SessionID: "pushed", Ordinal: 0, Role: "assistant", Content: "delegated", Timestamp: "2026-06-14T10:00:00Z",
				ToolCalls: []db.ToolCall{
					{SessionID: "pushed", ToolName: "Task", Category: "Task", SubagentSessionID: "worker"},
					{SessionID: "pushed", ToolName: "Task", Category: "Task", SubagentSessionID: "bot"},
				},
			}},
			ReplaceMessages: true,
		})
	require.NoError(t, err)
	pgKeptPush(t, syncer, false)

	q, f := pgDayQuery(t, "2026-06-14", "UTC"), db.AnalyticsFilter{Timezone: "UTC", Project: "project-a"}
	assert.Equal(t, 1, pgKeptBuild(t, store, f, q, true).Report.InteractivePeak.Agents,
		"the launcher still counts the worker it launched")
	sidebarIDs := func(index listingdb.SidebarSessionIndex) []string {
		var ids []string
		for _, row := range index.Sessions {
			ids = append(ids, row.ID)
		}
		return ids
	}
	filter := db.SessionFilter{ExcludeAutomated: true}
	sqlite, err := local.GetSidebarSessionIndex(ctx, filter)
	require.NoError(t, err)
	require.Contains(t, sidebarIDs(sqlite), "bot", "SQLite keeps the launched worker under its launcher")
	replica, err := store.GetSidebarSessionIndex(ctx, filter)
	require.NoError(t, err)
	assert.Contains(t, sidebarIDs(replica), "bot", "the replica must match SQLite")
}
