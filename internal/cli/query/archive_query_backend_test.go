package query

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
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/servicehttp"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/kit/safefileio"
)

func TestOfflineReportsIgnoreUnusedServerTokenFile(t *testing.T) {
	clitest.ClearSavedRemoteEnv(t)
	dir := clitest.DataDir(t)
	database := dbtest.OpenTestDBAt(t, clitest.SessionsDBPath(dir))
	clitest.SeedUsageDailyExportMetadataFixture(t, database, clitest.FallbackPricedModel(t))
	require.NoError(t, database.Close())

	hub, requests := clitest.CountingHub(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer override", r.Header.Get("Authorization"))
		clitest.WriteJSONResponse(w, `{"totals":{"sessions":42}}`)
	})
	clitest.WriteTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\ntoken = 'saved'\n")
	secretDir := filepath.Join(dir, "secrets")
	require.NoError(t, safefileio.EnsurePrivateDir(secretDir))
	token := filepath.Join(secretDir, "token")
	f, err := safefileio.CreatePrivateFile(token)
	require.NoError(t, err)
	_, err = f.WriteString("override")
	require.NoError(t, err)
	require.NoError(t, f.Close())

	for _, path := range []string{token, filepath.Join(dir, "missing")} {
		for _, args := range [][]string{
			{"usage", "daily", "--all"},
			{"activity", "report", "--date", "2026-06-01"},
		} {
			args = append(args, "--offline", "--server-token-file", path, "--timezone", "UTC", "--json")
			out, err := clitest.ExecuteCommand(newRootCommand(), args...)
			assert.Zero(t, requests.Load(), args)
			require.NoError(t, err, args)
			assert.Contains(t, out, "shared-project", args)
		}
	}

	// The same override still authenticates saved and explicit remote reads.
	for _, flags := range [][]string{nil, {"--offline", "--server", hub.URL}} {
		args := append([]string{"activity", "report", "--server-token-file", token, "--json"}, flags...)
		out, err := clitest.ExecuteCommand(newRootCommand(), args...)
		require.NoError(t, err, args)
		assert.Equal(t, 42, clitest.DecodeCLIJSON[activity.Report](t, out).Totals.Sessions, args)
	}
	assert.Equal(t, int64(2), requests.Load())
}

func TestDaemonArchiveQueryBackendDefaultsTimezoneFromTZ(t *testing.T) {
	t.Setenv("TZ", "America/New_York")

	var queries []url.Values
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.Query())
		clitest.WriteJSONResponse(w, `{"timezone":"America/New_York"}`)
	}))
	t.Cleanup(ts.Close)
	backend := DaemonArchiveQueryBackend{Server: servicehttp.Server{URL: ts.URL}}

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
	dataDir := clitest.DataDir(t)
	var started bool
	daemontest.StubStartBackgroundServeForTransport(t, func(
		_ context.Context, cfg *config.Config, _ time.Duration, _ bool,
	) (*runtimestate.DaemonRuntime, error) {
		started = true
		assert.False(t, cfg.NoSync)
		assert.True(t, cfg.SkipInitialSync)
		return &runtimestate.DaemonRuntime{Host: "127.0.0.1", Port: 12345}, nil
	})

	backend, cleanup, err := ResolveArchiveQueryBackendWithConfig(t.Context(), config.Config{DataDir: dataDir, DBPath: filepath.Join(dataDir, "sessions.db"), NoSync: true}, defaultArchiveQueryPolicy(
		func(p *ArchiveQueryPolicy) { p.NoSync = true },
	))
	require.NoError(t, err)
	t.Cleanup(cleanup)
	assert.True(t, started)
	assert.IsType(t, DaemonArchiveQueryBackend{}, backend)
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
			dataDir := clitest.DataDir(t)

			var called bool
			ts := runtimetest.SessionUsageRuntimeServer(t, func(
				w http.ResponseWriter, r *http.Request,
			) {
				called = true
				w.WriteHeader(http.StatusInternalServerError)
			})
			runtimetest.RegisterTestRuntime(t, dataDir, ts.URL, true)

			_, cleanup, err := resolveArchiveQueryBackend(
				t.Context(), defaultArchiveQueryPolicy(func(p *ArchiveQueryPolicy) {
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
	clitest.DataDir(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer generated-token", r.Header.Get("Authorization"))
		assert.Equal(t, "/api/v1/sync", r.URL.Path)
		assert.Equal(t, "true", r.URL.Query().Get("startup_only"))
		clitest.WriteJSONResponse(w, `{}`)
	}))
	t.Cleanup(ts.Close)

	daemontest.StubStartBackgroundServeForTransport(t, func(
		_ context.Context, cfg *config.Config, _ time.Duration, _ bool,
	) (*runtimestate.DaemonRuntime, error) {
		cfg.AuthToken = "generated-token"
		return runtimetest.DaemonRuntimeFromTestURL(t, ts.URL), nil
	})

	backend := resolveTestArchiveQueryBackend(t, defaultArchiveQueryPolicy(
		func(p *ArchiveQueryPolicy) {
			p.AutoStart = true
			p.ReadOnlyDaemon = archiveQueryRejectReadOnlyDaemon
		},
	))

	daemonBackend, ok := backend.(DaemonArchiveQueryBackend)
	require.True(t, ok)
	assert.Equal(t, "generated-token", daemonBackend.Server.Token)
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

	readonly, err := archivedb.Wrap(db.OpenReadOnly(t.Context(), dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { readonly.Close() })

	backend := LocalArchiveQueryBackend{
		cfg:           config.Config{DBPath: dbPath},
		Database:      readonly,
		Offline:       true,
		SkipFreshData: true,
	}
	stderr := clitest.CaptureStderr(t, func() {
		out, exitCode, err := backend.SessionUsage(
			t.Context(),
			SessionUsageQuery{SessionID: "codex:no-sync-usage"},
		)
		require.NoError(t, err)
		require.NotNil(t, out)
		assert.Equal(t, cli.TokenUseExitOK, exitCode)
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
	dataDir := clitest.DataDir(t)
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

	dbPath := clitest.SessionsDBPath(dataDir)
	database := dbtest.OpenTestDBAt(t, dbPath)
	backend := LocalArchiveQueryBackend{
		cfg: config.Config{
			DBPath: dbPath,
			AgentDirs: map[parser.AgentType][]string{
				parser.AgentClaude: {claudeDir},
			},
		},
		Database: database,
		Offline:  true,
	}
	ctx := t.Context()

	// Ingest the parent, then write a subagent transcript the way Claude
	// Code does after the parent's own file was last synced.
	_, _, err := backend.SessionUsage(
		ctx, SessionUsageQuery{SessionID: "parent-uuid"})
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
		ctx, SessionUsageQuery{SessionID: "parent-uuid", NoSync: true})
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
	out, _, err := backend.SessionUsage(ctx, SessionUsageQuery{SessionID: "parent-uuid"})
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
		ctx, SessionUsageQuery{SessionID: "parent-uuid", NoSync: true})
	require.NoError(t, err)
	require.NotNil(t, archived)
	assert.Equal(t, out.SessionUsage, archived.SessionUsage)

	// --own-only skips the subagent refresh and the combined view.
	own, _, err := backend.SessionUsage(
		ctx, SessionUsageQuery{SessionID: "parent-uuid", OwnOnly: true})
	require.NoError(t, err)
	require.NotNil(t, own)
	assert.Zero(t, own.SubagentCount)
}

func TestLocalSessionUsageStaleArchiveReturnsStoredUsage(t *testing.T) {
	database, backend, freshID := staleSessionUsageBackend(t)
	stderr := clitest.CaptureStderr(t, func() {
		out, code, err := backend.SessionUsage(t.Context(), SessionUsageQuery{SessionID: "saved"})
		require.NoError(t, err)
		require.NotNil(t, out)
		assert.Equal(t, 42, out.TotalOutputTokens)
		assert.True(t, out.RefreshIncomplete)
		assert.Equal(t, cli.TokenUseExitOK, code)
	})
	assert.True(t, database.NeedsResync())
	assert.Contains(t, stderr, "warning: archive data version changed; showing stored usage until the archive is rebuilt")
	retryStderr := clitest.CaptureStderr(t, func() {
		out, code, err := backend.SessionUsage(t.Context(), SessionUsageQuery{SessionID: "codex:" + freshID})
		assert.Nil(t, out)
		require.ErrorContains(t, err, "archive rebuild")
		assert.Equal(t, cli.TokenUseExitErr, code)
	})
	assert.NotContains(t, retryStderr, "session not found")
	require.NoError(t, database.Update(t.Context(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), "INSERT INTO stats(key, value) VALUES ('scoped_upgrade_pending', 1)")
		return err
	}))
	stderr = clitest.CaptureStderr(t, func() {
		out, _, err := backend.SessionUsage(t.Context(), SessionUsageQuery{SessionID: "saved", NoSync: true})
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
	backend := LocalArchiveQueryBackend{
		Database:      database,
		Offline:       true,
		SkipFreshData: true,
	}

	stderr := clitest.CaptureStderr(t, func() {
		_, err := backend.DailyUsage(t.Context(), DailyUsageQuery{NoDefaultRange: true})
		require.NoError(t, err)
	})
	assert.Contains(t, stderr, apiclient.ArchiveStaleWarning)
}

func TestLocalSessionUsageReportsNotFoundWhenStale(t *testing.T) {
	_, backend, _ := staleSessionUsageBackend(t)
	missingStderr := clitest.CaptureStderr(t, func() {
		out, code, err := backend.SessionUsage(t.Context(), SessionUsageQuery{SessionID: "missing"})
		require.NoError(t, err)
		assert.Nil(t, out)
		assert.Equal(t, cli.TokenUseExitNotFound, code)
	})
	assert.NotContains(t, missingStderr, "warning:")
}

func staleSessionUsageBackend(t *testing.T) (*archivedb.DB, LocalArchiveQueryBackend, string) {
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
	database, err := archivedb.Wrap(db.OpenIsolatedContext(t.Context(), dbPath))
	require.NoError(t, err)
	t.Cleanup(func() { database.Close() })
	agentDirs := map[parser.AgentType][]string{
		parser.AgentClaude: {root},
		parser.AgentCodex:  {codexRoot},
	}
	backend := LocalArchiveQueryBackend{Database: database, Offline: true, cfg: config.Config{AgentDirs: agentDirs}}
	return database, backend, freshID
}
