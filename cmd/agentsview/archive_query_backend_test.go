package main

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/testjsonl"
)

func TestDaemonArchiveQueryBackendDefaultsTimezoneFromTZ(t *testing.T) {
	t.Setenv("TZ", "America/New_York")

	var queries []url.Values
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.Query())
		writeJSONResponse(w, `{"timezone":"America/New_York"}`)
	}))
	t.Cleanup(ts.Close)
	backend := daemonArchiveQueryBackend{tr: transport{URL: ts.URL}}

	_, err := backend.ActivityReport(t.Context(), ActivityReportConfig{
		Preset: "day",
	})
	require.NoError(t, err)
	require.Len(t, queries, 1)
	assert.Equal(t, "America/New_York", queries[0].Get("timezone"))
	assert.Equal(t, todayIn("America/New_York"), queries[0].Get("date"))

	_, err = backend.ActivityReport(t.Context(), ActivityReportConfig{
		Preset: "day", Date: "2026-03-09", Timezone: "Europe/Berlin",
	})
	require.NoError(t, err)
	require.Len(t, queries, 2)
	assert.Equal(t, "Europe/Berlin", queries[1].Get("timezone"))
	assert.Equal(t, "2026-03-09", queries[1].Get("date"))
}

func TestResolveArchiveQueryBackendNoSyncStartsCollectingDaemon(t *testing.T) {
	dataDir := testDataDir(t)
	var started bool
	stubStartBackgroundServeForTransport(t, func(
		_ context.Context, cfg *config.Config, _ time.Duration, _ bool,
	) (*DaemonRuntime, error) {
		started = true
		assert.False(t, cfg.NoSync)
		assert.True(t, cfg.SkipInitialSync)
		return &DaemonRuntime{Host: "127.0.0.1", Port: 12345}, nil
	})

	backend, cleanup, err := resolveArchiveQueryBackendWithConfig(t.Context(), config.Config{DataDir: dataDir, DBPath: filepath.Join(dataDir, "sessions.db"), NoSync: true}, defaultArchiveQueryPolicy(
		func(p *archiveQueryPolicy) { p.NoSync = true },
	))
	require.NoError(t, err)
	t.Cleanup(cleanup)
	assert.True(t, started)
	assert.IsType(t, daemonArchiveQueryBackend{}, backend)
}

func TestResolveArchiveQueryBackendRefusesReadOnlyDaemonForFreshQueries(t *testing.T) {
	for _, tc := range []struct {
		name      string
		autoStart bool
	}{
		{name: "without autostart", autoStart: false},
		{name: "with autostart", autoStart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := testDataDir(t)

			var called bool
			ts := sessionUsageRuntimeServer(t, func(
				w http.ResponseWriter, r *http.Request,
			) {
				called = true
				w.WriteHeader(http.StatusInternalServerError)
			})
			registerTestRuntime(t, dataDir, ts.URL, true)

			_, cleanup, err := resolveArchiveQueryBackend(
				t.Context(), defaultArchiveQueryPolicy(func(p *archiveQueryPolicy) {
					p.AutoStart = tc.autoStart
				}),
			)
			if cleanup != nil {
				t.Cleanup(cleanup)
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "read-only")
			assert.NotContains(t, err.Error(), "--pg")
			assert.False(t, called)
		})
	}
}

func TestResolveArchiveQueryBackendUsesGeneratedAutostartToken(t *testing.T) {
	testDataDir(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer generated-token", r.Header.Get("Authorization"))
		assert.Equal(t, "/api/v1/sync", r.URL.Path)
		assert.Equal(t, "true", r.URL.Query().Get("startup_only"))
		writeJSONResponse(w, `{}`)
	}))
	t.Cleanup(ts.Close)

	stubStartBackgroundServeForTransport(t, func(
		_ context.Context, cfg *config.Config, _ time.Duration, _ bool,
	) (*DaemonRuntime, error) {
		cfg.AuthToken = "generated-token"
		return daemonRuntimeFromTestURL(t, ts.URL), nil
	})

	backend := resolveTestArchiveQueryBackend(t, defaultArchiveQueryPolicy(
		func(p *archiveQueryPolicy) {
			p.AutoStart = true
			p.ReadOnlyDaemon = archiveQueryRejectReadOnlyDaemon
		},
	))

	daemonBackend, ok := backend.(daemonArchiveQueryBackend)
	require.True(t, ok)
	assert.Equal(t, "generated-token", daemonBackend.authToken)
}

func TestLocalArchiveQuerySessionUsageNoSyncSkipsSingleSessionSync(
	t *testing.T,
) {
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "sessions.db")
	writer := dbtest.OpenTestDBAt(t, dbPath)
	started := "2026-06-23T12:00:00Z"
	require.NoError(t, writer.UpsertSession(t.Context(), db.Session{
		ID:                   "codex:no-sync-usage",
		Project:              "proj",
		Machine:              "local",
		Agent:                "codex",
		StartedAt:            &started,
		MessageCount:         1,
		TotalOutputTokens:    42,
		HasTotalOutputTokens: true,
	}))
	require.NoError(t, writer.Close())

	readonly, err := db.OpenReadOnly(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { readonly.Close() })

	backend := localArchiveQueryBackend{
		cfg:           config.Config{DBPath: dbPath},
		database:      readonly,
		offline:       true,
		skipFreshData: true,
	}
	stderr := captureStderr(t, func() {
		out, exitCode, err := backend.SessionUsage(
			t.Context(),
			sessionUsageQuery{SessionID: "codex:no-sync-usage"},
		)
		require.NoError(t, err)
		require.NotNil(t, out)
		assert.Equal(t, tokenUseExitOK, exitCode)
		assert.Equal(t, 42, out.TotalOutputTokens)
	})
	assert.NotContains(t, stderr, "warning: couldn't refresh usage")
}

// TestLocalSessionUsageRefreshesSubagentTranscripts covers the freshness
// half of the subagent rollup: SyncSingleSession only knows about the named
// session's file, so the backend must also ingest the agent-*.jsonl files
// beside it. Without that, a session that just finished would report a
// combined cost missing its most recent subagents.
func TestLocalSessionUsageRefreshesSubagentTranscripts(t *testing.T) {
	dataDir := testDataDir(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, def := range parser.Registry {
		if def.EnvVar != "" {
			t.Setenv(def.EnvVar,
				filepath.Join(home, "agent-dirs", string(def.Type)))
		}
	}
	claudeDir := t.TempDir()
	t.Setenv("CLAUDE_PROJECTS_DIR", claudeDir)

	projDir := filepath.Join(claudeDir, "-home-proj")
	require.NoError(t, os.MkdirAll(
		filepath.Join(projDir, "parent-uuid", "subagents"), 0o755))
	parentPath := filepath.Join(projDir, "parent-uuid.jsonl")
	require.NoError(t, os.WriteFile(parentPath, []byte(
		testjsonl.NewSessionBuilder().
			AddClaudeUser("2026-05-20T10:00:00Z", "delegate this").
			AddClaudeAssistant("2026-05-20T10:00:05Z", "on it").
			String(),
	), 0o644))

	dbPath := sessionsDBPath(dataDir)
	database := dbtest.OpenTestDBAt(t, dbPath)
	backend := localArchiveQueryBackend{
		cfg: config.Config{
			DBPath: dbPath,
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentClaude: {claudeDir},
			},
		},
		database: database,
		offline:  true,
	}
	ctx := t.Context()

	// Ingest the parent, then write a subagent transcript the way Claude
	// Code does after the parent's own file was last synced.
	_, _, err := backend.SessionUsage(
		ctx, sessionUsageQuery{SessionID: "parent-uuid"})
	require.NoError(t, err)

	require.NoError(t, os.WriteFile(
		filepath.Join(projDir, "parent-uuid", "subagents",
			"agent-worker1.jsonl"),
		[]byte(testjsonl.NewSessionBuilder().
			AddClaudeUserWithSessionID(
				"2026-05-20T10:01:00Z", "do the subtask", "parent-uuid").
			AddClaudeAssistant("2026-05-20T10:01:30Z", "subtask done").
			String()),
		0o644))

	// Passive reads must leave newly written source transcripts unindexed.
	archived, _, err := backend.SessionUsage(
		ctx, sessionUsageQuery{SessionID: "parent-uuid", NoSync: true})
	require.NoError(t, err)
	require.NotNil(t, archived)
	assert.Zero(t, archived.SubagentCount)
	unsynced, err := database.GetSession(ctx, "agent-worker1")
	require.NoError(t, err)
	assert.Nil(t, unsynced)

	require.NoError(t, database.Update(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO stats(key, value) VALUES ('scoped_upgrade_pending', 1)")
		return err
	}))
	out, _, err := backend.SessionUsage(ctx, sessionUsageQuery{SessionID: "parent-uuid"})
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, 1, out.SubagentCount,
		"the new subagent transcript must be ingested before the query")
	pending, err := database.ScopedUpgradePending(ctx)
	require.NoError(t, err)
	assert.True(t, pending, "a per-session refresh must not clear the full-pass freshness marker")
	child, err := database.GetSession(ctx, "agent-worker1")
	require.NoError(t, err)
	require.NotNil(t, child, "subagent session was not synced")
	require.NotNil(t, child.ParentSessionID)
	assert.Equal(t, "parent-uuid", *child.ParentSessionID)

	archived, _, err = backend.SessionUsage(
		ctx, sessionUsageQuery{SessionID: "parent-uuid", NoSync: true})
	require.NoError(t, err)
	require.NotNil(t, archived)
	assert.Equal(t, out.SessionUsage, archived.SessionUsage)

	// --own-only skips the subagent refresh and the combined view.
	own, _, err := backend.SessionUsage(
		ctx, sessionUsageQuery{SessionID: "parent-uuid", OwnOnly: true})
	require.NoError(t, err)
	require.NotNil(t, own)
	assert.Zero(t, own.SubagentCount)
}

func TestLocalSessionUsageStaleArchiveReturnsStoredUsage(t *testing.T) {
	database, backend, freshID := staleSessionUsageBackend(t)
	stderr := captureStderr(t, func() {
		out, code, err := backend.SessionUsage(t.Context(), sessionUsageQuery{SessionID: "saved"})
		require.NoError(t, err)
		require.NotNil(t, out)
		assert.Equal(t, 42, out.TotalOutputTokens)
		assert.True(t, out.RefreshIncomplete)
		assert.Equal(t, tokenUseExitOK, code)
	})
	assert.True(t, database.NeedsResync())
	assert.Contains(t, stderr, "warning: archive data version changed; showing stored usage until the archive is rebuilt")
	retryStderr := captureStderr(t, func() {
		out, code, err := backend.SessionUsage(t.Context(), sessionUsageQuery{SessionID: "codex:" + freshID})
		assert.Nil(t, out)
		require.ErrorContains(t, err, "archive rebuild")
		assert.Equal(t, tokenUseExitErr, code)
	})
	assert.NotContains(t, retryStderr, "session not found")
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "INSERT INTO stats(key, value) VALUES ('scoped_upgrade_pending', 1)")
		return err
	}))
	stderr = captureStderr(t, func() {
		out, _, err := backend.SessionUsage(t.Context(), sessionUsageQuery{SessionID: "saved", NoSync: true})
		require.NoError(t, err)
		require.NotNil(t, out)
		assert.False(t, out.RefreshIncomplete)
	})
	assert.Contains(t, stderr, apiclient.ArchiveStaleWarning)
}

func TestLocalDailyUsageWarnsForScopedUpgrade(t *testing.T) {
	database := dbtest.OpenTestDB(t)
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(),
			"INSERT INTO stats(key, value) VALUES ('scoped_upgrade_pending', 1)",
		)
		return err
	}))
	backend := localArchiveQueryBackend{
		database:      database,
		offline:       true,
		skipFreshData: true,
	}

	stderr := captureStderr(t, func() {
		_, err := backend.DailyUsage(t.Context(), dailyUsageQuery{NoDefaultRange: true})
		require.NoError(t, err)
	})
	assert.Contains(t, stderr, apiclient.ArchiveStaleWarning)
}

func TestLocalSessionUsageReportsNotFoundWhenStale(t *testing.T) {
	_, backend, _ := staleSessionUsageBackend(t)
	missingStderr := captureStderr(t, func() {
		out, code, err := backend.SessionUsage(t.Context(), sessionUsageQuery{SessionID: "missing"})
		require.NoError(t, err)
		assert.Nil(t, out)
		assert.Equal(t, tokenUseExitNotFound, code)
	})
	assert.NotContains(t, missingStderr, "warning:")
}

func TestLocalSessionUsageDisabledProviderDiskMatches(t *testing.T) {
	const raw = "33333333-3333-4333-8333-333333333333"
	for _, tc := range []struct {
		name       string
		disabled   []parser.AgentType
		archived   []string
		input      string
		wantID     string
		ambiguous  bool
		claudeFile bool
		skipFresh  bool
		noSync     bool
		notFound   bool
	}{
		{name: "saved only no sync", archived: []string{"codex:" + raw}, input: raw, noSync: true, wantID: "codex:" + raw},
		{name: "saved only disk match", input: raw, noSync: true, notFound: true},
		{name: "saved only skip fresh", archived: []string{"codex:" + raw}, input: raw, skipFresh: true, wantID: "codex:" + raw},
		{name: "disabled pi file", disabled: []parser.AgentType{parser.AgentPi}, archived: []string{"codex:" + raw}, input: raw, wantID: "codex:" + raw},
		{name: "enabled pi file", archived: []string{"codex:" + raw}, input: raw, ambiguous: true},
		{name: "disabled pi archived", disabled: []parser.AgentType{parser.AgentPi}, archived: []string{"pi:" + raw}, input: raw, wantID: "pi:" + raw},
		{name: "disabled pi archived canonical", disabled: []parser.AgentType{parser.AgentPi}, archived: []string{"pi:" + raw}, input: "pi:" + raw, wantID: "pi:" + raw},
		{name: "disabled pi archived remains ambiguous", disabled: []parser.AgentType{parser.AgentPi}, archived: []string{"codex:" + raw, "pi:" + raw}, input: raw, ambiguous: true},
		{name: "enabled claude exact file", claudeFile: true, archived: []string{"codex:" + raw}, input: raw, wantID: raw},
		{name: "disabled claude exact file", claudeFile: true, disabled: []parser.AgentType{parser.AgentClaude, parser.AgentPi}, archived: []string{"codex:" + raw}, input: raw, wantID: "codex:" + raw},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateAmbiguousUsageCLI(t)
			database := newTestDB(t)
			root := t.TempDir()
			pi := filepath.Join(root, "pi")
			claude := filepath.Join(root, "claude", "project")
			require.NoError(t, os.MkdirAll(pi, 0o755))
			require.NoError(t, os.MkdirAll(claude, 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(pi, raw+".jsonl"), []byte("{}\n"), 0o600))
			if tc.claudeFile {
				require.NoError(t, os.WriteFile(filepath.Join(claude, raw+".jsonl"), []byte(testjsonl.NewSessionBuilder().AddClaudeUserWithSessionID("2026-04-17T10:00:00Z", "fixture", raw).String()), 0o600))
			}
			for _, id := range tc.archived {
				upsertSession(t, database, id, "test", "2026-04-17T10:00:00Z")
			}
			backend := localArchiveQueryBackend{database: database, offline: true, skipFreshData: tc.skipFresh, cfg: config.Config{
				AgentDirs:      map[parser.AgentType][]string{parser.AgentPi: {pi}, parser.AgentClaude: {filepath.Dir(claude)}},
				DisabledAgents: tc.disabled,
			}}
			out, code, err := backend.SessionUsage(t.Context(), sessionUsageQuery{SessionID: tc.input, NoSync: tc.noSync})
			if tc.ambiguous {
				require.ErrorIs(t, err, errAmbiguousSessionID)
				assert.Equal(t, tokenUseExitErr, code)
				return
			}
			require.NoError(t, err)
			if tc.notFound {
				assert.Nil(t, out)
				assert.Equal(t, tokenUseExitNotFound, code)
				return
			}
			require.NotNil(t, out)
			assert.Equal(t, tc.wantID, out.SessionID)
		})
	}
}

func staleSessionUsageBackend(t *testing.T) (*db.DB, localArchiveQueryBackend, string) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	writer := dbtest.OpenTestDBAt(t, dbPath)
	root := t.TempDir()
	codexRoot := t.TempDir()
	source := filepath.Join(root, "project-a", "saved.jsonl")
	dbtest.WriteTestFile(t, source, []byte(testjsonl.NewSessionBuilder().AddClaudeUser("2026-01-01T00:00:00Z", "changed source").String()))
	const freshID = "123e4567-e89b-42d3-a456-426614174000"
	freshSource := filepath.Join(codexRoot,
		"rollout-2026-01-01T00-00-00-"+freshID+".jsonl")
	dbtest.WriteTestFile(t, freshSource, []byte(testjsonl.JoinJSONL(
		testjsonl.CodexSessionMetaJSON(freshID, "project-a", "user", "2026-01-01T00:00:00Z"),
		testjsonl.CodexMsgJSON("user", "fresh source", "2026-01-01T00:00:00Z"),
	)))
	require.NoError(t, writer.UpsertSession(t.Context(), db.Session{ID: "saved", Agent: "claude", Project: "project-a", FilePath: new(source), TotalOutputTokens: 42, HasTotalOutputTokens: true}))
	require.NoError(t, writer.Close())
	raw, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), "PRAGMA user_version = 0")
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	database, err := db.OpenIsolatedContext(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	agentDirs := map[parser.AgentType][]string{
		parser.AgentClaude: {root},
		parser.AgentCodex:  {codexRoot},
	}
	backend := localArchiveQueryBackend{database: database, offline: true, cfg: config.Config{AgentDirs: agentDirs}}
	return database, backend, freshID
}
