package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/aider"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/service"
	agentsync "go.kenn.io/agentsview/internal/sync"
	"go.kenn.io/agentsview/internal/testjsonl"
	"go.kenn.io/kit/daemon"
)

// decodeCLIJSON unmarshals CLI stdout into T, failing the test with the
// raw output when the bytes are not valid JSON. Centralizes the
// "stdout should be valid JSON" diagnostic used across the CLI tests.
func decodeCLIJSON[T any](t *testing.T, out string) T {
	t.Helper()
	var got T
	require.NoError(t, json.Unmarshal([]byte(out), &got),
		"stdout should be valid JSON: %q", out)
	return got
}

// cliSessionList mirrors the JSON shape emitted by `session list`. Unused
// fields stay at their zero value, so tests that only inspect Sessions or
// NextCursor can decode into the same type.
type cliSessionList struct {
	Sessions   []map[string]any `json:"sessions"`
	NextCursor string           `json:"next_cursor"`
	Total      int              `json:"total"`
}

// cliMessageList mirrors the JSON shape emitted by `session messages`.
type cliMessageList struct {
	Messages []map[string]any `json:"messages"`
	Count    int              `json:"count"`
}

// cliToolCallList mirrors the JSON shape emitted by `session tool-calls`.
type cliToolCallList struct {
	ToolCalls []map[string]any `json:"tool_calls"`
	Count     int              `json:"count"`
}

// sessionUsageCommand resolves the `session usage` cobra command for the
// given full argument slice and parses the flags that follow the session
// id (args[3:]). Callers then pass the command to
// sessionUsageDataForCommand.
func sessionUsageCommand(t *testing.T, args ...string) *cobra.Command {
	t.Helper()
	root := newRootCommand()
	cmd, _, err := root.Find(args)
	require.NoError(t, err)
	require.NoError(t, cmd.ParseFlags(args[3:]))
	return cmd
}

// writeTestConfig writes body to config.toml under dataDir. Used to set up
// auth-token and intentionally-invalid configuration cases.
func writeTestConfig(t *testing.T, dataDir, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(
		filepath.Join(dataDir, "config.toml"), []byte(body), 0o600,
	))
}

// seedUsageSession upserts a session carrying total-output-token data so
// the offline `session usage` path has something to report.
func seedUsageSession(
	t *testing.T, d *archivedb.DB, id, project, agent string, outputTokens int,
) {
	t.Helper()
	recordFixtureInstallation(t, d)
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID:                   id,
		Project:              project,
		Machine:              "usage-host",
		Agent:                agent,
		MessageCount:         2,
		UserMessageCount:     2,
		TotalOutputTokens:    outputTokens,
		HasTotalOutputTokens: true,
	}))
}

// pgReadStoreStub records how the patched openPGReadStore was exercised.
type pgReadStoreStub struct {
	Opened        bool
	OpenCount     int
	CleanupCalled bool
	PG            config.PGConfig
}

// stubPGReadStore replaces openPGReadStore with one that returns store,
// records the PGConfig it was called with, and restores the original on
// cleanup. The caller owns the lifecycle of store; the stub's cleanup only
// flags CleanupCalled so tests can assert the service released the store.
func stubPGReadStore(t *testing.T, store archivedb.Store) *pgReadStoreStub {
	t.Helper()
	stub := &pgReadStoreStub{}
	orig := openPGReadStore
	openPGReadStore = func(
		_ context.Context, _ config.Config, pgCfg config.PGConfig,
	) (archivedb.Store, func(), error) {
		stub.Opened = true
		stub.OpenCount++
		stub.PG = pgCfg
		return store, func() { stub.CleanupCalled = true }, nil
	}
	t.Cleanup(func() { openPGReadStore = orig })
	return stub
}

// forbidPGReadStore replaces openPGReadStore with one that fails the test
// if called, asserting the SQLite path never reaches for PostgreSQL.
func forbidPGReadStore(t *testing.T) {
	t.Helper()
	orig := openPGReadStore
	openPGReadStore = func(
		context.Context, config.Config, config.PGConfig,
	) (archivedb.Store, func(), error) {
		return nil, nil, errors.New("openPGReadStore should not be called without --pg")
	}
	t.Cleanup(func() { openPGReadStore = orig })
}

// remoteUsageSpec configures newRemoteUsageServer. Zero values fall back to
// the common defaults (codex agent, remote-project, 42 output tokens).
type remoteUsageSpec struct {
	canonicalID   string          // id whose detail and usage routes return 200
	apiVersion    int             // defaults to the current server API version
	agent         string          // defaults to "codex"
	project       string          // defaults to "remote-project"
	outputTokens  int             // defaults to 42
	bearer        string          // if set, asserts Authorization: Bearer <bearer>
	serverRunning bool            // include server_running:true in the usage body
	usageBlock    <-chan struct{} // optional block before serving /usage
}

// remoteUsageRequests records what the fake usage server observed.
type remoteUsageRequests struct {
	UsagePath   string
	UsageQuery  string
	SyncInput   service.SyncInput
	RequestPath []string
}

// newRemoteUsageServer stands in for a remote agentsview server answering
// the session-detail and session-usage routes that `session usage --server`
// calls. Any unregistered path 404s, which lets bare/raw session ids fall
// through to the canonical lookup the CLI retries.
func newRemoteUsageServer(
	t *testing.T, spec remoteUsageSpec,
) (*httptest.Server, *remoteUsageRequests) {
	t.Helper()
	handler, reqs := newRemoteUsageHandler(t, spec)
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts, reqs
}

// newRemoteUsageHandler shares the usage fixture between socket and in-memory tests.
func newRemoteUsageHandler(t *testing.T, spec remoteUsageSpec) (http.Handler, *remoteUsageRequests) {
	t.Helper()
	if spec.agent == "" {
		spec.agent = "codex"
	}
	if spec.project == "" {
		spec.project = "remote-project"
	}
	if spec.outputTokens == 0 {
		spec.outputTokens = 42
	}
	if spec.apiVersion == 0 {
		spec.apiVersion = server.APIVersion
	}
	reqs := &remoteUsageRequests{}
	detailPath := "/api/v1/sessions/" + spec.canonicalID
	usagePath := detailPath + "/usage"
	detailJSON := fmt.Sprintf(`{"id":%q,"agent":%q,"project":%q}`,
		spec.canonicalID, spec.agent, spec.project)
	usageJSON := remoteUsageJSON(spec)
	handler := http.HandlerFunc(func(
		w http.ResponseWriter, r *http.Request,
	) {
		if spec.bearer != "" {
			assert.Equal(t, "Bearer "+spec.bearer,
				r.Header.Get("Authorization"))
		} else {
			assert.Empty(t, r.Header.Get("Authorization"))
		}
		reqs.RequestPath = append(reqs.RequestPath, r.URL.Path)
		switch r.URL.Path {
		case "/api/v1/sync":
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "true", r.URL.Query().Get("startup_only"))
			writeJSONResponse(w, `{}`)
		case "/api/v1/version":
			writeJSONResponse(w, fmt.Sprintf(
				`{"api_version":%d}`, spec.apiVersion))
		case "/api/v1/session-ids/resolve":
			raw := r.URL.Query().Get("partial")
			assert.Equal(t, "true", r.URL.Query().Get("raw_suffix"))
			ids := []string{}
			if spec.canonicalID == raw || strings.HasSuffix(spec.canonicalID, ":"+raw) || strings.HasSuffix(spec.canonicalID, "~"+raw) {
				ids = append(ids, spec.canonicalID)
			}
			data, err := json.Marshal(map[string]any{"ids": ids, "raw_suffix": true, "trashed": false})
			if !assert.NoError(t, err) {
				return
			}
			writeJSONResponse(w, string(data))
		case detailPath:
			writeJSONResponse(w, detailJSON)
		case "/api/v1/sessions/sync":
			if !assert.Equal(t, http.MethodPost, r.Method) {
				return
			}
			if !assert.Equal(t, "http://"+r.Host, r.Header.Get("Origin")) {
				return
			}
			if !assert.NoError(t, json.UnmarshalRead(r.Body, &reqs.SyncInput)) {
				return
			}
			writeJSONResponse(w, detailJSON)
		case usagePath:
			reqs.UsagePath = r.URL.Path
			reqs.UsageQuery = r.URL.RawQuery
			if spec.usageBlock != nil {
				<-spec.usageBlock
			}
			writeJSONResponse(w, usageJSON)
		default:
			http.NotFound(w, r)
		}
	})
	return handler, reqs
}

// remoteUsageJSON builds the session-usage response body for a
// remoteUsageSpec.
func remoteUsageJSON(spec remoteUsageSpec) string {
	server := ""
	if spec.serverRunning {
		server = `,"server_running":true`
	}
	return fmt.Sprintf(`{
		"session_id": %q,
		"agent": %q,
		"project": %q,
		"total_output_tokens": %d,
		"peak_context_tokens": 2048,
		"has_token_data": true,
		"cost": {"microdollars": 500000},
		"has_cost": true,
		"models": ["gpt-5.1"],
		"unpriced_models": []%s
	}`, spec.canonicalID, spec.agent, spec.project, spec.outputTokens, server)
}

// seedSession opens the SQLite DB at dataDir/sessions.db, inserts
// one session with the given id+project (plus sane defaults), and
// closes the DB. Each subtest gets its own dataDir so parallel
// runs don't step on each other.
func seedSession(t *testing.T, dataDir, id, project string) {
	t.Helper()
	seedSessionWithOpts(t, dataDir, id, project, nil)
}

type sessionSeed struct {
	id      string
	project string
	mut     func(*db.Session)
}

func seedEmptyArchive(t *testing.T, dataDir string) {
	t.Helper()
	coretest.EnsureAt(t, sessionsDBPath(dataDir))
	registerSQLiteDaemonRuntime(t, dataDir)
}

// seedSessionWithOpts is like seedSession but allows mutation of
// the db.Session before insert via the optional mut callback.
// Use this when a test needs to set signal counts or other
// non-default fields (e.g. ToolFailureSignalCount = 0 to
// exercise the --min-tool-failures flag's *int handling).
func seedSessionWithOpts(
	t *testing.T, dataDir, id, project string,
	mut func(*db.Session),
) {
	t.Helper()
	seedSessionsWithOpts(t, dataDir, sessionSeed{
		id:      id,
		project: project,
		mut:     mut,
	})
}

func seedSessionsWithOpts(t *testing.T, dataDir string, seeds ...sessionSeed) string {
	t.Helper()
	seedSessionArchiveRows(t, dataDir, seeds...)
	return registerSQLiteDaemonRuntime(t, dataDir)
}

func seedSessionArchiveRows(t *testing.T, dataDir string, seeds ...sessionSeed) {
	t.Helper()

	dbPath := sessionsDBPath(dataDir)
	coretest.EnsureAt(t, dbPath)
	d, err := archivedb.Wrap(db.Open(t.Context(), dbPath))
	require.NoError(t, err)
	closed := false
	t.Cleanup(func() {
		if !closed {
			_ = d.Close()
		}
	})
	for _, seed := range seeds {
		// UserMessageCount >= 2 so seeded sessions pass the default
		// ExcludeOneShot filter in `session list` (one-shot means
		// user_message_count <= 1). See internal/db/analyticsdb/analytics.go.
		s := db.Session{
			ID:               seed.id,
			Project:          seed.project,
			Machine:          "m",
			Agent:            "claude",
			MessageCount:     4,
			UserMessageCount: 2,
		}
		if seed.mut != nil {
			seed.mut(&s)
		}
		require.NoError(t, d.UpsertSession(t.Context(), s))
	}
	err = d.Close()
	closed = true
	require.NoError(t, err)
}

func registerSQLiteDaemonRuntime(t *testing.T, dataDir string) string {
	t.Helper()
	return registerSQLiteDaemonRuntimeWithEngine(t, dataDir, false)
}

func registerSQLiteWritableDaemonRuntime(t *testing.T, dataDir string) {
	t.Helper()
	registerSQLiteDaemonRuntimeWithEngine(t, dataDir, true)
}

func registerSQLiteDaemonRuntimeWithEngine(
	t *testing.T, dataDir string, writable bool,
) string {
	t.Helper()

	cfg, err := config.LoadMinimal()
	require.NoError(t, err)
	if cfg.DataDir != dataDir {
		cfg.DataDir = dataDir
		cfg.DBPath = sessionsDBPath(dataDir)
	}
	fixture, err := archivedb.Wrap(db.Open(t.Context(), cfg.DBPath))
	require.NoError(t, err)
	recordFixtureInstallation(t, fixture)
	require.NoError(t, fixture.Close())
	database, err := openDB(t.Context(), cfg)
	require.NoError(t, err)
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := ln.Addr().(*net.TCPAddr).Port
	cfg.Host = "127.0.0.1"
	cfg.Port = port
	cfg.WriteTimeout = 30 * time.Second
	var engine *agentsync.Engine
	if writable {
		engine = agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
			Ephemeral: true,
		})
	}
	srv := server.New(cfg, database, engine)
	ts := httptest.NewUnstartedServer(srv.Handler())
	ts.Listener = ln
	ts.Start()
	t.Cleanup(func() {
		ts.Close()
		database.Close()
		RemoveDaemonRuntime(dataDir)
	})
	registerSyncRouteTestRuntime(t, dataDir, ts.URL)
	return ts.URL
}

func recordFixtureInstallation(t *testing.T, database *archivedb.DB) {
	t.Helper()
	cfg, err := config.LoadMinimal()
	require.NoError(t, err)
	// Named fixture machines are archive inputs; this installation owns none
	// of those rows, so preserve their labels while recording that decision.
	require.NoError(t, database.AdoptMachineIdentity(t.Context(), cfg.InstallationID, nil))
}

func TestSessionGetCodebuffMachineSelectors(t *testing.T) {
	dataDir := newAgentDataDir(t)
	t.Setenv("CODEBUFF_DIR", t.TempDir())
	id := "host-a~codebuff:proj:2026-07-17T06-58-00.000Z"
	seedSessionsWithOpts(t, dataDir, sessionSeed{id: id, project: "proj", mut: func(s *db.Session) {
		s.Agent = "codebuff"
		s.Machine = "id-a"
	}})
	database, err := archivedb.Wrap(db.Open(t.Context(), sessionsDBPath(dataDir)))
	require.NoError(t, err)
	require.NoError(t, database.SetSyncState(t.Context(), db.MachineLabelKeyPrefix+"id-a", "Work, Linux"))
	require.NoError(t, database.SetSyncState(t.Context(), db.MachineLabelKeyPrefix+"id-b", "Secondary"))
	require.NoError(t, database.Close())
	for _, selector := range []string{"id-a,id-b", "Work, Linux"} {
		t.Run(selector, func(t *testing.T) {
			out, err := executeCommand(newRootCommand(), "session", "get", "2026-07-17T06-58-00.000Z", "--machine", selector, "--json")
			require.NoError(t, err)
			got := decodeCLIJSON[map[string]any](t, out)
			assert.Equal(t, id, got["id"])
		})
	}
}

func TestSessionGetVariants(t *testing.T) {
	dataDir := newAgentDataDir(t)
	bareID := "019da6a6-8c67-7c23-b102-ef48502852d0"
	seedSessionsWithOpts(t, dataDir,
		sessionSeed{id: "s-1", project: "proj"},
		sessionSeed{id: "s-json", project: "proj"},
		sessionSeed{id: "s-2", project: "proj"},
		sessionSeed{
			id:      "codex:" + bareID,
			project: "proj",
			mut:     func(s *db.Session) { s.Agent = "codex" },
		},
	)

	t.Run("json format", func(t *testing.T) {
		out, err := executeCommand(newRootCommand(),
			"session", "get", "s-1", "--format", "json")
		require.NoError(t, err)

		got := decodeCLIJSON[map[string]any](t, out)
		assert.Equal(t, "s-1", got["id"])
		assert.Equal(t, "proj", got["project"])
	})

	t.Run("json alias", func(t *testing.T) {
		out, err := executeCommand(newRootCommand(),
			"session", "get", "s-json", "--json")
		require.NoError(t, err)

		got := decodeCLIJSON[map[string]any](t, out)
		assert.Equal(t, "s-json", got["id"])
		assert.Equal(t, "proj", got["project"])
	})

	t.Run("missing", func(t *testing.T) {
		_, err := executeCommand(newRootCommand(),
			"session", "get", "missing", "--format", "json")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "missing")
		assert.Contains(t, err.Error(), "not found")
	})

	t.Run("human", func(t *testing.T) {
		out, err := executeCommand(newRootCommand(),
			"session", "get", "s-2")
		require.NoError(t, err)
		assert.Contains(t, out, "s-2",
			"human output should contain session id, got: %q", out)
		assert.Contains(t, out, "proj",
			"human output should contain project, got: %q", out)
	})

	// Covers the case where a user passes a bare UUID (e.g. copied from a
	// Codex session file name) for a session whose stored ID carries an
	// agent prefix. The CLI retries the lookup with each registered IDPrefix.
	t.Run("bare id finds prefixed", func(t *testing.T) {
		out, err := executeCommand(newRootCommand(),
			"session", "get", bareID, "--format", "json")
		require.NoError(t, err)

		got := decodeCLIJSON[map[string]any](t, out)
		assert.Equal(t, "codex:"+bareID, got["id"])
	})
}

func TestSessionList_ReadOnlyFixture(t *testing.T) {
	dataDir := newAgentDataDir(t)
	seedSessionsWithOpts(t, dataDir,
		sessionSeed{id: "s-a", project: "shape"},
		sessionSeed{id: "s-b", project: "shape"},
		sessionSeed{id: "s-c", project: "shape"},
		sessionSeed{id: "p1-only", project: "p1"},
		sessionSeed{id: "lo", project: "sort-count", mut: func(s *db.Session) {
			s.MessageCount = 2
		}},
		sessionSeed{id: "mid", project: "sort-count", mut: func(s *db.Session) {
			s.MessageCount = 5
		}},
		sessionSeed{id: "hi", project: "sort-count", mut: func(s *db.Session) {
			s.MessageCount = 9
		}},
		sessionSeed{id: "a", project: "sort-multi", mut: func(s *db.Session) {
			s.MessageCount = 1
			s.StartedAt = new("2024-03-01T00:00:00Z")
		}},
		sessionSeed{id: "b", project: "sort-multi", mut: func(s *db.Session) {
			s.MessageCount = 1
			s.StartedAt = new("2024-01-01T00:00:00Z")
		}},
		sessionSeed{id: "c", project: "sort-multi", mut: func(s *db.Session) {
			s.MessageCount = 2
			s.StartedAt = new("2024-02-01T00:00:00Z")
		}},
		sessionSeed{id: "old", project: "sort-empty", mut: func(s *db.Session) {
			s.EndedAt = new("2024-01-01T00:00:00Z")
		}},
		sessionSeed{id: "new", project: "sort-empty", mut: func(s *db.Session) {
			s.EndedAt = new("2024-03-01T00:00:00Z")
		}},
	)

	t.Run("json shape", func(t *testing.T) {
		out, err := executeCommand(newRootCommand(),
			"session", "list", "--project", "shape", "--format", "json")
		require.NoError(t, err)

		got := decodeCLIJSON[cliSessionList](t, out)
		assert.Equal(t, 3, got.Total)
		assert.Len(t, got.Sessions, 3)
	})

	t.Run("cold read-only cursor round trip", func(t *testing.T) {
		t.Setenv("AGENTSVIEW_NO_DAEMON", "1")

		out, err := executeCommand(newRootCommand(),
			"session", "list", "--project", "shape",
			"--format", "json", "--limit", "1")
		require.NoError(t, err)

		first := decodeCLIJSON[cliSessionList](t, out)
		require.NotEmpty(t, first.NextCursor)

		out, err = executeCommand(newRootCommand(),
			"session", "list", "--project", "shape", "--format", "json",
			"--limit", "1", "--cursor", first.NextCursor)
		require.NoError(t, err)

		second := decodeCLIJSON[cliSessionList](t, out)
		assert.Len(t, second.Sessions, 1)
	})

	t.Run("filter by project", func(t *testing.T) {
		out, err := executeCommand(newRootCommand(),
			"session", "list", "--project", "p1", "--format", "json")
		require.NoError(t, err)

		got := decodeCLIJSON[cliSessionList](t, out)
		require.Len(t, got.Sessions, 1)
		assert.Equal(t, "p1-only", got.Sessions[0]["id"])
	})

	t.Run("sort and reverse", func(t *testing.T) {
		// --sort messages defaults to ascending.
		out, err := executeCommand(newRootCommand(),
			"session", "list", "--project", "sort-count",
			"--sort", "messages", "--format", "json")
		require.NoError(t, err)
		assert.Equal(t, []string{"lo", "mid", "hi"},
			sessionListIDs(t, out))

		// --reverse flips it to descending.
		out, err = executeCommand(newRootCommand(),
			"session", "list", "--project", "sort-count",
			"--sort", "messages", "--reverse", "--format", "json")
		require.NoError(t, err)
		assert.Equal(t, []string{"hi", "mid", "lo"},
			sessionListIDs(t, out))

		// -r is the shorthand for --reverse.
		out, err = executeCommand(newRootCommand(),
			"session", "list", "--project", "sort-count",
			"--sort", "messages", "-r", "--format", "json")
		require.NoError(t, err)
		assert.Equal(t, []string{"hi", "mid", "lo"},
			sessionListIDs(t, out))
	})

	t.Run("multi-key sort", func(t *testing.T) {
		// Per-key directions: messages asc, then started desc.
		out, err := executeCommand(newRootCommand(),
			"session", "list", "--project", "sort-multi",
			"--sort", "messages:asc,started:desc", "--format", "json")
		require.NoError(t, err)
		assert.Equal(t, []string{"a", "b", "c"},
			sessionListIDs(t, out))

		// --reverse flips only the unsuffixed key (messages -> desc); the
		// explicit started:asc is left untouched.
		out, err = executeCommand(newRootCommand(),
			"session", "list", "--project", "sort-multi",
			"--sort", "messages,started:asc", "-r", "--format", "json")
		require.NoError(t, err)
		assert.Equal(t, []string{"c", "b", "a"},
			sessionListIDs(t, out))
	})

	t.Run("empty sort reverse", func(t *testing.T) {
		// Default recent is newest-first.
		out, err := executeCommand(newRootCommand(),
			"session", "list", "--project", "sort-empty",
			"--sort", "", "--format", "json")
		require.NoError(t, err)
		assert.Equal(t, []string{"new", "old"}, sessionListIDs(t, out))

		// --reverse on the empty (default) sort flips recent to
		// oldest-first.
		out, err = executeCommand(newRootCommand(),
			"session", "list", "--project", "sort-empty",
			"--sort", "", "--reverse", "--format", "json")
		require.NoError(t, err)
		assert.Equal(t, []string{"old", "new"}, sessionListIDs(t, out))
	})

	t.Run("invalid sort", func(t *testing.T) {
		_, err := executeCommand(newRootCommand(),
			"session", "list", "--project", "sort-count",
			"--sort", "bogus", "--format", "json")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid sort")
	})
}

func TestSessionList_ServerFlagUsesHTTP(t *testing.T) {
	dataDir := newAgentDataDir(t)
	seedSession(t, dataDir, "local-session", "local")

	var gotPath, gotProject string
	ts := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodGet, r.Method)
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/v1/machines" {
				_, _ = w.Write([]byte(`{"machine_labels":{}}`))
				return
			}
			gotPath = r.URL.Path
			gotProject = r.URL.Query().Get("project")
			_, _ = w.Write([]byte(`{
				"sessions": [
					{"id":"remote-session","project":"remote","agent":"claude"}
				],
				"total": 1
			}`))
		}))
	defer ts.Close()

	out, err := executeCommand(newRootCommand(),
		"session", "list", "--server", ts.URL, "--project", "remote",
		"--json")
	require.NoError(t, err)

	got := decodeCLIJSON[cliSessionList](t, out)
	assert.Equal(t, "/api/v1/sessions", gotPath)
	assert.Equal(t, "remote", gotProject)
	assert.Equal(t, 1, got.Total)
	require.Len(t, got.Sessions, 1)
	assert.Equal(t, "remote-session", got.Sessions[0]["id"])
}

func TestSessionAnnotationsKeepExactIDs(t *testing.T) {
	dataDir := newAgentDataDir(t)
	const worker = "11111111-1111-4111-8111-111111111111"
	const manager = "22222222-2222-4222-8222-222222222222"
	seedSessionsWithOpts(t, dataDir,
		sessionSeed{id: "codex:" + worker, project: "proj"},
		sessionSeed{id: "codex:" + manager, project: "proj"},
	)
	out, err := executeCommand(newRootCommand(), "session", "label", worker, "role=reviewer", "--json")
	require.NoError(t, err)
	labels := decodeCLIJSON[db.SessionLabels](t, out)
	assert.Equal(t, worker, labels.SessionID)
	assert.False(t, labels.SessionFound)
	assert.Equal(t, []string{"role=reviewer"}, labels.Labels)
	out, err = executeCommand(newRootCommand(), "session", "parent", worker, manager, "--json")
	require.NoError(t, err)
	link := decodeCLIJSON[db.SessionExternalParent](t, out)
	assert.Equal(t, worker, link.SessionID)
	assert.Equal(t, manager, link.ParentSessionID)
	assert.False(t, link.Applied)
	seedSessionsWithOpts(t, dataDir,
		sessionSeed{id: worker, project: "proj"},
		sessionSeed{id: manager, project: "proj"},
	)
	// A blank parent is not --clear: it must fail without touching the link.
	_, err = executeCommand(newRootCommand(), "session", "parent", worker, "  ")
	require.Error(t, err)
	out, err = executeCommand(newRootCommand(), "session", "get", worker, "--json")
	require.NoError(t, err)
	detail := decodeCLIJSON[service.SessionDetail](t, out)
	assert.Equal(t, []string{"role=reviewer"}, detail.Labels)
	require.NotNil(t, detail.ParentSessionID)
	assert.Equal(t, manager, *detail.ParentSessionID)
	out, err = executeCommand(newRootCommand(), "session", "get", "codex:"+worker, "--json")
	require.NoError(t, err)
	detail = decodeCLIJSON[service.SessionDetail](t, out)
	assert.Nil(t, detail.ParentSessionID)
	assert.Empty(t, detail.Labels)
}

func TestPrintSessionParentHumanUnapplied(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	printSessionParentHuman(&out, "worker", &db.SessionExternalParent{
		ParentSessionID: "manager", RelationshipType: "subagent", SessionFound: true,
	}, false)
	assert.Contains(t, out.String(), "note: link stored but not applied; the parent may not be synced yet, a transcript parent or spawning session outranks it, or it would form a loop")
	assert.NotContains(t, out.String(), "transcript names")
}

func TestSessionList_ServerFlagDoesNotSendConfigAuthToken(t *testing.T) {
	dataDir := newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_SERVER_TOKEN", "")
	writeTestConfig(t, dataDir, `auth_token = "local-secret"`)

	ts := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			assert.Empty(t, r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"sessions":[],"total":0}`))
		}))
	defer ts.Close()

	_, err := executeCommand(newRootCommand(),
		"session", "list", "--server", ts.URL, "--json")
	require.NoError(t, err)
}

func TestSessionList_ServerFlagDoesNotLoadLocalConfig(t *testing.T) {
	dataDir := newAgentDataDir(t)
	writeTestConfig(t, dataDir, `not = valid = toml`)

	ts := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"sessions":[],"total":0}`))
		}))
	defer ts.Close()

	_, err := executeCommand(newRootCommand(),
		"session", "list", "--server", ts.URL, "--json")
	require.NoError(t, err)
}

func TestSessionList_ServerTokenSendsBearer(t *testing.T) {
	newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_SERVER_TOKEN", "remote-secret")

	ts := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "Bearer remote-secret",
				r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"sessions":[],"total":0}`))
		}))
	defer ts.Close()

	_, err := executeCommand(newRootCommand(),
		"session", "list", "--server", ts.URL, "--json")
	require.NoError(t, err)
}

func TestSessionList_PGFlagUsesPGReadStore(t *testing.T) {
	localDir := newAgentDataDir(t)
	remoteDir := t.TempDir()
	t.Setenv("AGENTSVIEW_PG_URL", "postgres://example.test/agentsview")
	t.Setenv("AGENTSVIEW_PG_SCHEMA", "custom_schema")

	seedSessionArchiveRows(t, localDir,
		sessionSeed{id: "local-session", project: "local"})
	seedSessionArchiveRows(t, remoteDir,
		sessionSeed{id: "pg-session", project: "remote"})

	remoteDB := dbtest.OpenTestDBAt(t, sessionsDBPath(remoteDir))
	stub := stubPGReadStore(t, remoteDB)

	out, err := executeCommand(newRootCommand(),
		"session", "list", "--pg", "--format", "json")
	require.NoError(t, err)

	got := decodeCLIJSON[cliSessionList](t, out)
	assert.Equal(t, 1, got.Total)
	require.Len(t, got.Sessions, 1)
	assert.Equal(t, "pg-session", got.Sessions[0]["id"])
	assert.Equal(t, "postgres://example.test/agentsview", stub.PG.URL)
	assert.Equal(t, "custom_schema", stub.PG.Schema)
	assert.True(t, stub.CleanupCalled, "expected PG store cleanup")
}

func TestSessionList_ConfiguredPGWithoutFlagUsesSQLite(t *testing.T) {
	localDir := newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_PG_URL", "postgres://example.test/from-env")

	seedSession(t, localDir, "local-session", "local")

	forbidPGReadStore(t)

	out, err := executeCommand(newRootCommand(),
		"session", "list", "--format", "json")
	require.NoError(t, err)

	got := decodeCLIJSON[cliSessionList](t, out)
	assert.Equal(t, 1, got.Total)
	require.Len(t, got.Sessions, 1)
	assert.Equal(t, "local-session", got.Sessions[0]["id"])
}

func TestSessionList_PGFlagRequiresURL(t *testing.T) {
	newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_PG_URL", "")

	_, err := executeCommand(newRootCommand(),
		"session", "list", "--pg")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "pg url not configured")
	assert.Contains(t, err.Error(), "AGENTSVIEW_PG_URL")
}

func TestSessionList_DefaultDoesNotOpenPGStore(t *testing.T) {
	dataDir := newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_PG_URL", "")
	seedSession(t, dataDir, "local-session", "local")

	forbidPGReadStore(t)

	out, err := executeCommand(newRootCommand(),
		"session", "list", "--format", "json")
	require.NoError(t, err)

	got := decodeCLIJSON[cliSessionList](t, out)
	assert.Equal(t, 1, got.Total)
	require.Len(t, got.Sessions, 1)
	assert.Equal(t, "local-session", got.Sessions[0]["id"])
}

func TestPGReadServiceClosesStoreWhenOpenFailsAfterCleanupProvided(t *testing.T) {
	closed := false
	orig := openPGReadStore
	openPGReadStore = func(
		context.Context, config.Config, config.PGConfig,
	) (archivedb.Store, func(), error) {
		return nil, func() { closed = true },
			errors.New("schema check failed")
	}
	t.Cleanup(func() {
		openPGReadStore = orig
	})

	_, _, err := newPGReadService(t.Context(), config.Config{}, config.PGConfig{
		URL:    "postgres://example.test/agentsview",
		Schema: "agentsview",
	}, false)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "opening pg store")
	assert.True(t, closed, "expected cleanup on error-after-open path")
}

// TestSessionList_MinToolFailuresZero verifies that passing
// --min-tool-failures 0 is treated as an explicit filter value
// (sessions with >=0 failures) rather than skipped as the int
// zero value. This exercises the cmd.Flags().Changed() guard
// that converts the int flag into a *int on ListFilter.
func TestSessionList_MinToolFailuresZero(t *testing.T) {
	dataDir := newAgentDataDir(t)
	seedSessionWithOpts(t, dataDir, "s-a", "proj",
		func(s *db.Session) { s.ToolFailureSignalCount = 0 })

	out, err := executeCommand(newRootCommand(),
		"session", "list", "--min-tool-failures", "0",
		"--format", "json")
	require.NoError(t, err)

	got := decodeCLIJSON[cliSessionList](t, out)
	require.Len(t, got.Sessions, 1)
	assert.Equal(t, "s-a", got.Sessions[0]["id"])
}

// seedMessages inserts n message rows for sessionID with alternating
// user/assistant roles, ordinals starting at 1, and RFC3339
// timestamps one minute apart starting at 2026-04-01T00:00:00Z.
func seedMessages(t *testing.T, dataDir, sessionID string, n int) {
	t.Helper()

	d, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(dataDir, "sessions.db")))
	require.NoError(t, err)
	t.Cleanup(func() { d.Close() })

	base := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	msgs := make([]db.Message, 0, n)
	for i := range n {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		content := fmt.Sprintf("msg-%d", i+1)
		msgs = append(msgs, db.Message{
			SessionID:     sessionID,
			Ordinal:       i + 1,
			Role:          role,
			Content:       content,
			ContentLength: len(content),
			Timestamp:     base.Add(time.Duration(i) * time.Minute).Format(time.RFC3339),
		})
	}
	require.NoError(t, d.InsertMessages(t.Context(), msgs))
	require.NoError(t, d.Close())
}

func TestSessionMessagesVariants(t *testing.T) {
	dataDir := newAgentDataDir(t)
	seedSession(t, dataDir, "s-msgs", "proj")
	seedMessages(t, dataDir, "s-msgs", 5)

	t.Run("json shape", func(t *testing.T) {
		out, err := executeCommand(newRootCommand(),
			"session", "messages", "s-msgs", "--format", "json")
		require.NoError(t, err)

		got := decodeCLIJSON[cliMessageList](t, out)
		assert.Equal(t, 5, got.Count)
		require.Len(t, got.Messages, 5)
		assert.InDelta(t, float64(1), got.Messages[0]["ordinal"], 0)
	})

	t.Run("from and limit", func(t *testing.T) {
		out, err := executeCommand(newRootCommand(),
			"session", "messages", "s-msgs",
			"--from", "3", "--limit", "2", "--format", "json")
		require.NoError(t, err)

		got := decodeCLIJSON[cliMessageList](t, out)
		assert.Equal(t, 2, got.Count)
		require.Len(t, got.Messages, 2)
		assert.InDelta(t, float64(3), got.Messages[0]["ordinal"], 0)
	})

	t.Run("direction desc", func(t *testing.T) {
		out, err := executeCommand(newRootCommand(),
			"session", "messages", "s-msgs",
			"--direction", "desc", "--format", "json")
		require.NoError(t, err)

		got := decodeCLIJSON[cliMessageList](t, out)
		assert.Equal(t, 5, got.Count)
		require.Len(t, got.Messages, 5)
		assert.InDelta(t, float64(5), got.Messages[0]["ordinal"], 0)
		assert.InDelta(t, float64(4), got.Messages[1]["ordinal"], 0)
		assert.InDelta(t, float64(3), got.Messages[2]["ordinal"], 0)
		assert.InDelta(t, float64(2), got.Messages[3]["ordinal"], 0)
		assert.InDelta(t, float64(1), got.Messages[4]["ordinal"], 0)
	})
}

// seedMessagesWithToolCalls inserts one assistant message for sessionID
// carrying n tool_use blocks, numbered 1..n with ToolName "Bash<i>".
// Ordinals start at 1. Timestamp is fixed for determinism.
func seedMessagesWithToolCalls(
	t *testing.T, dataDir, sessionID string, n int,
) {
	t.Helper()

	d, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(dataDir, "sessions.db")))
	require.NoError(t, err)
	t.Cleanup(func() { d.Close() })

	calls := make([]db.ToolCall, 0, n)
	for i := range n {
		calls = append(calls, db.ToolCall{
			SessionID: sessionID,
			ToolName:  fmt.Sprintf("Bash%d", i+1),
			Category:  "shell",
			ToolUseID: fmt.Sprintf("tu-%d", i+1),
			InputJSON: `{"command":"echo hi"}`,
		})
	}
	msg := db.Message{
		SessionID:     sessionID,
		Ordinal:       1,
		Role:          "assistant",
		Content:       "",
		ContentLength: 0,
		Timestamp:     "2026-04-01T00:00:00Z",
		HasToolUse:    true,
		ToolCalls:     calls,
	}
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{msg}))
	require.NoError(t, d.Close())
}

func TestSessionToolCallsVariants(t *testing.T) {
	dataDir := newAgentDataDir(t)
	seedSession(t, dataDir, "s-tc", "proj")
	seedMessagesWithToolCalls(t, dataDir, "s-tc", 2)

	t.Run("json shape", func(t *testing.T) {
		out, err := executeCommand(newRootCommand(),
			"session", "tool-calls", "s-tc", "--format", "json")
		require.NoError(t, err)

		got := decodeCLIJSON[cliToolCallList](t, out)
		assert.Equal(t, 2, got.Count)
		require.Len(t, got.ToolCalls, 2)
		assert.NotEmpty(t, got.ToolCalls[0]["tool_name"])
		assert.NotEmpty(t, got.ToolCalls[0]["timestamp"])
	})

	t.Run("human table", func(t *testing.T) {
		out, err := executeCommand(newRootCommand(),
			"session", "tool-calls", "s-tc")
		require.NoError(t, err)

		for _, token := range []string{
			"ORDINAL", "TIMESTAMP", "TOOL", "CATEGORY",
			"Bash1", "Bash2",
		} {
			assert.Contains(t, out, token,
				"human output should contain %q, got: %q", token, out)
		}
	})
}

// Version 189 reparses Claude sessions.
const scopedUpgradeFixtureVersion = 188

func promoteScopedUpgradeForTest(t *testing.T, path string) {
	t.Helper()
	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	_, err = raw.ExecContext(t.Context(), fmt.Sprintf("PRAGMA user_version = %d", scopedUpgradeFixtureVersion))
	require.NoError(t, err)
	require.NoError(t, raw.Close())
	database, err := archivedb.Wrap(db.OpenIsolated(t.Context(), path))
	require.NoError(t, err)
	pending, err := database.ScopedUpgradePending(t.Context())
	require.NoError(t, err)
	require.True(t, pending)
	require.NoError(t, database.Close())
}

func TestSessionExport_StreamsFromDisk(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending=%v", pending), func(t *testing.T) {
			dataDir := newAgentDataDir(t)
			src := filepath.Join(t.TempDir(), "session.jsonl")
			body := "{\"type\":\"user\",\"content\":\"hello\"}\n" +
				"{\"type\":\"assistant\",\"content\":\"hi\"}\n"
			require.NoError(t, os.WriteFile(src, []byte(body), 0o600))
			seedSessionWithOpts(t, dataDir, "s-1", "proj", func(s *db.Session) { s.FilePath = &src })
			if pending {
				promoteScopedUpgradeForTest(t, filepath.Join(dataDir, "sessions.db"))
			}
			out, err := executeCommand(newRootCommand(), "session", "export", "s-1")
			require.NoError(t, err)
			assert.Equal(t, body, out)
		})
	}
}

func TestSessionExportMasksSecretsUnlessRevealed(t *testing.T) {
	dataDir := newAgentDataDir(t)

	src := filepath.Join(t.TempDir(), "session.jsonl")
	// The second record's key follows a JSON-escaped newline, which hides
	// it from a scan of the serialized line.
	body := "{\"type\":\"user\",\"content\":\"use " + exportFakeAWSKey + " now\"}\n" +
		"{\"type\":\"tool_result\",\"content\":\"creds:\\n" + exportFakeAWSKey + "\"}\n" +
		"{\"type\":\"assistant\",\"content\":\"done\"}\n"
	require.NoError(t, os.WriteFile(src, []byte(body), 0o600))
	seedSessionWithOpts(t, dataDir, "s-secret", "proj",
		func(s *db.Session) { s.FilePath = &src })

	out, err := executeCommand(newRootCommand(), "session", "export", "s-secret")
	require.NoError(t, err)
	assert.Equal(t,
		"{\"type\":\"user\",\"content\":\"use AKIA…PLJM now\"}\n"+
			"{\"type\":\"tool_result\",\"content\":\"creds:\\nAKIA…PLJM\"}\n"+
			"{\"type\":\"assistant\",\"content\":\"done\"}\n",
		out)

	out, err = executeCommand(newRootCommand(), "session", "export", "s-secret", "--reveal")
	require.NoError(t, err)
	assert.Equal(t, body, out)
}

func TestSessionExportDecodesCompressedSources(t *testing.T) {
	const masked = "{\"type\":\"user\",\"content\":\"use AKIA…PLJM now\"}\n"
	encoder, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	// DeepSeek appends one frame for each write.
	compressed := encoder.EncodeAll([]byte("{\"type\":\"start\"}\n"), nil)
	compressed = encoder.EncodeAll([]byte("{\"type\":\"user\",\"content\":\"use "+exportFakeAWSKey+" now\"}\n"), compressed)
	require.NoError(t, encoder.Close())

	for agent, name := range map[parser.AgentType]string{
		parser.AgentCodex:           "rollout-2026-01-02T03-04-05-test.jsonl.zst",
		parser.AgentDeepSeekHarness: "session.v1.jsonl.zstd",
	} {
		t.Run(string(agent), func(t *testing.T) {
			dataDir := newAgentDataDir(t)
			src := filepath.Join(t.TempDir(), name)
			require.NoError(t, os.WriteFile(src, compressed, 0o600))
			seedSessionWithOpts(t, dataDir, "s-zstd", "proj", func(s *db.Session) {
				s.Agent = string(agent)
				s.FilePath = &src
			})

			out, err := executeCommand(newRootCommand(), "session", "export", "s-zstd")
			require.NoError(t, err)
			assert.Equal(t, "{\"type\":\"start\"}\n"+masked, out)

			out, err = executeCommand(newRootCommand(), "session", "export", "s-zstd", "--reveal")
			require.NoError(t, err)
			assert.Equal(t, string(compressed), out)

			require.NoError(t, os.WriteFile(src, compressed[:len(compressed)-4], 0o600))
			out, err = executeCommand(newRootCommand(), "session", "export", "s-zstd")
			require.ErrorContains(t, err, "read "+src)
			assert.NotContains(t, out, "start")
		})
	}
}

// Codex compresses an old rollout in place and restores it before it appends.
func TestSessionExportFindsCurrentCodexRollout(t *testing.T) {
	encoder, err := zstd.NewWriter(nil)
	require.NoError(t, err)
	compressed := string(encoder.EncodeAll([]byte("compressed\n"), nil))
	require.NoError(t, encoder.Close())
	const plainName, compressedName = "rollout-2026-01-02T03-04-05-test.jsonl", "rollout-2026-01-02T03-04-05-test.jsonl.zst"

	for _, tt := range []struct {
		name, stored string
		files        map[string]string
		want         string
	}{
		{"compressed after the sync", plainName, map[string]string{compressedName: compressed}, "compressed\n"},
		{"restored after the sync", compressedName, map[string]string{plainName: "plain\n"}, "plain\n"},
		{"both exist", compressedName, map[string]string{plainName: "plain\n", compressedName: compressed}, "plain\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dataDir := newAgentDataDir(t)
			dir := t.TempDir()
			for name, body := range tt.files {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600))
			}
			stored := filepath.Join(dir, tt.stored)
			seedSessionWithOpts(t, dataDir, "s-rollout", "proj", func(s *db.Session) {
				s.Agent = string(parser.AgentCodex)
				s.FilePath = &stored
			})

			out, err := executeCommand(newRootCommand(), "session", "export", "s-rollout")
			require.NoError(t, err)
			assert.Equal(t, tt.want, out)
		})
	}
}

func TestSessionExportRefusesToMaskBinarySource(t *testing.T) {
	for name, body := range map[string]string{
		"conversation.db": "SQLite format 3\x00 use " + exportFakeAWSKey,
		"conversation.pb": "\x9f\xe2 use " + exportFakeAWSKey,
	} {
		t.Run(name, func(t *testing.T) {
			dataDir := newAgentDataDir(t)
			src := filepath.Join(t.TempDir(), name)
			require.NoError(t, os.WriteFile(src, []byte(body), 0o600))
			seedSessionWithOpts(t, dataDir, "s-binary", "proj", func(s *db.Session) { s.FilePath = &src })

			out, err := executeCommand(newRootCommand(), "session", "export", "s-binary")
			require.ErrorContains(t, err, "pass --reveal to write it unchanged")
			assert.NotContains(t, out, " use ")

			out, err = executeCommand(newRootCommand(), "session", "export", "s-binary", "--reveal")
			require.NoError(t, err)
			assert.Equal(t, body, out)
		})
	}
}

func TestSessionExportMasksTextWithZeroBytes(t *testing.T) {
	dataDir := newAgentDataDir(t)
	src := filepath.Join(t.TempDir(), "transcript.txt")
	require.NoError(t, os.WriteFile(src, []byte("a.txt\x00b.txt\x00 use "+exportFakeAWSKey), 0o600))
	seedSessionWithOpts(t, dataDir, "s-text", "proj", func(s *db.Session) { s.FilePath = &src })

	out, err := executeCommand(newRootCommand(), "session", "export", "s-text")
	require.NoError(t, err)
	assert.Equal(t, "a.txt\x00b.txt\x00 use AKIA…PLJM", out)
}

func TestSessionExportRefusesSharedDatabase(t *testing.T) {
	dataDir := newAgentDataDir(t)
	dbPath := filepath.Join(t.TempDir(), "globalStorage", "state.vscdb")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))
	require.NoError(t, os.WriteFile(dbPath, []byte("a chat from another session"), 0o600))
	virtualPath := dbPath + "#composer-1"
	seedSessionWithOpts(t, dataDir, "cursor-ide:composer-1", "proj", func(s *db.Session) {
		s.Agent = string(parser.AgentCursorIDE)
		s.FilePath = &virtualPath
	})

	for _, args := range [][]string{nil, {"--reveal"}} {
		out, err := executeCommand(newRootCommand(), append([]string{"session", "export", "cursor-ide:composer-1"}, args...)...)
		require.ErrorContains(t, err, "agentsview session messages cursor-ide:composer-1 --local")
		assert.NotContains(t, out, "a chat from another session")
	}
}

func TestSessionExportArchiveContent(t *testing.T) {
	for _, policy := range []config.ArchiveContent{
		config.ArchiveContentFull, config.ArchiveContentTranscripts, config.ArchiveContentUsage,
	} {
		t.Run(string(policy), func(t *testing.T) {
			dataDir := newAgentDataDir(t)
			t.Setenv("AGENTSVIEW_ARCHIVE_CONTENT", string(policy))
			src := filepath.Join(t.TempDir(), "session.jsonl")
			const body = "{\"type\":\"user\",\"content\":\"source transcript\"}\n"
			require.NoError(t, os.WriteFile(src, []byte(body), 0o600))
			database, err := archivedb.Wrap(db.OpenWithArchiveContent(t.Context(), sessionsDBPath(dataDir), policy))
			require.NoError(t, err)
			t.Cleanup(func() { _ = database.Close() })
			require.NoError(t, database.UpsertSession(t.Context(), db.Session{
				ID: "export-policy", Project: "proj", Machine: "local", Agent: "claude", FilePath: &src,
			}))
			require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
				SessionID: "export-policy", Role: "user", Content: "source transcript",
			}}))
			require.NoError(t, database.Close())
			out, err := executeCommand(newRootCommand(), "session", "export", "export-policy")
			if policy.UsageOnly() {
				require.ErrorContains(t, err, "archive_content=usage")
				assert.Empty(t, out)
			} else {
				require.NoError(t, err)
				assert.Equal(t, body, out)
			}
		})
	}
}

func createTraeExportStateDB(t *testing.T, root string) string {
	t.Helper()

	dbPath := filepath.Join(root, "workspaceStorage", "hash", "state.vscdb")
	require.NoError(t, os.MkdirAll(filepath.Dir(dbPath), 0o755))

	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	_, err = conn.ExecContext(t.Context(), `
		CREATE TABLE ItemTable (key TEXT PRIMARY KEY, value TEXT);
		INSERT INTO ItemTable(key, value) VALUES (
			'memento/icube-ai-agent-storage',
			'{"list":[{"sessionId":"session-1","messages":[{"role":"user","content":"target trae message"}]}]}'
		);
	`)
	require.NoError(t, err)
	return dbPath
}

func TestSessionExportTraeStateDB(t *testing.T) {
	dataDir := newAgentDataDir(t)
	root := t.TempDir()
	dbPath := createTraeExportStateDB(t, root)
	virtualPath := dbPath + "#session-1"

	seedSessionWithOpts(t, dataDir, "trae:session-1", "proj",
		func(s *db.Session) {
			s.Agent = string(parser.AgentTrae)
			s.SourceSessionID = "session-1"
			s.FilePath = &virtualPath
		})

	out, err := executeCommand(newRootCommand(),
		"session", "export", "trae:session-1")
	require.NoError(t, err)
	var doc map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &doc))
	assert.Equal(t, "session-1", doc["sessionId"])
	messages, ok := doc["messages"].([]any)
	require.True(t, ok)
	require.Len(t, messages, 1)
	first, ok := messages[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "user", first["role"])
	assert.Equal(t, "target trae message", first["content"])
}

func createHermesExportStateDB(t *testing.T, root string) string {
	t.Helper()

	sessionsDir := filepath.Join(root, "sessions")
	require.NoError(t, os.MkdirAll(sessionsDir, 0o755))

	dbPath := filepath.Join(root, "state.db")
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	_, err = conn.ExecContext(t.Context(), `
		CREATE TABLE sessions (
			id TEXT PRIMARY KEY,
			source TEXT NOT NULL,
			model TEXT,
			parent_session_id TEXT,
			started_at REAL NOT NULL,
			ended_at REAL,
			message_count INTEGER DEFAULT 0,
			input_tokens INTEGER DEFAULT 0,
			output_tokens INTEGER DEFAULT 0,
			cache_read_tokens INTEGER DEFAULT 0,
			cache_write_tokens INTEGER DEFAULT 0,
			reasoning_tokens INTEGER DEFAULT 0,
			estimated_cost_usd REAL,
			actual_cost_usd REAL,
			cost_status TEXT,
			cost_source TEXT,
			title TEXT,
			api_call_count INTEGER DEFAULT 0
		);
		CREATE TABLE messages (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			session_id TEXT NOT NULL,
			role TEXT NOT NULL,
			content TEXT,
			tool_call_id TEXT,
			tool_calls TEXT,
			timestamp REAL NOT NULL,
			finish_reason TEXT,
			reasoning TEXT,
			reasoning_content TEXT,
			reasoning_details TEXT,
			codex_reasoning_items TEXT,
			codex_message_items TEXT
		);
		INSERT INTO sessions (
			id, source, model, started_at, ended_at, message_count, title
		) VALUES
			('child', 'profile', 'gpt-5.4', 1778767200.0, 1778767800.0, 1, 'Child Session'),
			('sibling', 'profile', 'gpt-5.4', 1778767200.0, 1778767800.0, 1, 'Sibling Session');
		INSERT INTO messages (
			session_id, role, content, timestamp
		) VALUES
			('child', 'user', 'target hermes message', 1778767210.0),
			('sibling', 'user', 'sibling hermes message', 1778767211.0);
	`)
	require.NoError(t, err)
	return dbPath
}

func TestSessionExportHermesStateDB(t *testing.T) {
	dataDir := newAgentDataDir(t)

	wrongRoot := t.TempDir()
	_ = createHermesExportStateDB(t, wrongRoot)
	root := t.TempDir()
	dbPath := createHermesExportStateDB(t, root)
	t.Setenv("HERMES_SESSIONS_DIR", filepath.Join(wrongRoot, "sessions"))

	seedSessionWithOpts(t, dataDir, "hermes:child", "proj",
		func(s *db.Session) {
			s.Agent = string(parser.AgentHermes)
			s.SourceSessionID = "child"
			s.SourceVersion = "hermes-state-db"
			s.FilePath = &dbPath
		})

	out, err := executeCommand(newRootCommand(),
		"session", "export", "hermes:child")
	require.NoError(t, err)
	assert.NotContains(t, out, "SQLite format 3")
	assert.Contains(t, out, `"role":"session_meta"`)
	assert.Contains(t, out, "target hermes message")
	assert.NotContains(t, out, "sibling hermes message")
	assert.NotContains(t, out, "wrong root message")
}

func TestSessionExportHermesStateDBWithoutSourceVersion(t *testing.T) {
	dataDir := newAgentDataDir(t)

	root := t.TempDir()
	dbPath := createHermesExportStateDB(t, root)

	seedSessionWithOpts(t, dataDir, "hermes:child", "proj",
		func(s *db.Session) {
			s.Agent = string(parser.AgentHermes)
			s.FilePath = &dbPath
		})

	out, err := executeCommand(newRootCommand(),
		"session", "export", "hermes:child")
	require.NoError(t, err)
	assert.NotContains(t, out, "SQLite format 3")
	assert.Contains(t, out, `"role":"session_meta"`)
	assert.Contains(t, out, "target hermes message")
	assert.NotContains(t, out, "sibling hermes message")
}

func TestSessionExportAugureDesktopStateDB(t *testing.T) {
	dataDir := newAgentDataDir(t)

	root := t.TempDir()
	dbPath := createHermesExportStateDB(t, root)
	virtualPath := dbPath + "#child"

	seedSessionWithOpts(t, dataDir, "augure-desktop:child", "proj",
		func(s *db.Session) {
			s.Agent = string(parser.AgentAugureDesktop)
			s.SourceSessionID = "child"
			s.FilePath = &virtualPath
		})

	out, err := executeCommand(newRootCommand(),
		"session", "export", "augure-desktop:child")
	require.NoError(t, err)
	// The selected session's JSONL must stream, not the SQLite file.
	assert.NotContains(t, out, "SQLite format 3")
	assert.Contains(t, out, `"role":"session_meta"`)
	assert.Contains(t, out, "target hermes message")
	assert.NotContains(t, out, "sibling hermes message")
}

func TestSessionExportAugureDesktopStateDBWithoutSourceSessionID(t *testing.T) {
	dataDir := newAgentDataDir(t)

	root := t.TempDir()
	dbPath := createHermesExportStateDB(t, root)
	virtualPath := dbPath + "#child"

	seedSessionWithOpts(t, dataDir, "augure-desktop:child", "proj",
		func(s *db.Session) {
			s.Agent = string(parser.AgentAugureDesktop)
			s.FilePath = &virtualPath
		})

	// SourceSessionID is empty, so the raw ID is derived from the
	// augure-desktop: prefix.
	out, err := executeCommand(newRootCommand(),
		"session", "export", "augure-desktop:child")
	require.NoError(t, err)
	assert.NotContains(t, out, "SQLite format 3")
	assert.Contains(t, out, `"role":"session_meta"`)
	assert.Contains(t, out, "target hermes message")
	assert.NotContains(t, out, "sibling hermes message")
}

func TestSessionExportAugureDesktopDoesNotFallBackToHermesRoots(t *testing.T) {
	dataDir := newAgentDataDir(t)
	require.NoError(t, os.WriteFile(
		filepath.Join(dataDir, "config.toml"),
		[]byte("augure_desktop_dirs = []\n"), 0o600,
	))

	// A Hermes store holds a session with the same raw ID as the fork's.
	hermesRoot := t.TempDir()
	_ = createHermesExportStateDB(t, hermesRoot)
	t.Setenv("HERMES_SESSIONS_DIR", filepath.Join(hermesRoot, "sessions"))

	// The fork's stored state.db is gone, so only a root search could
	// resolve the session.
	virtualPath := filepath.Join(t.TempDir(), "state.db") + "#child"
	seedSessionWithOpts(t, dataDir, "augure-desktop:child", "proj",
		func(s *db.Session) {
			s.Agent = string(parser.AgentAugureDesktop)
			s.SourceSessionID = "child"
			s.FilePath = &virtualPath
		})

	out, err := executeCommand(newRootCommand(),
		"session", "export", "augure-desktop:child")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "source file not found")
	assert.NotContains(t, out, "target hermes message")
}

func TestSessionExport_AiderVirtualPathStreamsOnlySelectedRun(t *testing.T) {
	dataDir := newAgentDataDir(t)

	repo := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	history := filepath.Join(repo, aider.AiderHistoryFileName())
	run0 := "# aider chat started at 2026-06-09 14:01:00\n" +
		"#### first prompt  \nanswer one\n"
	run1 := "# aider chat started at 2026-06-09 15:30:00\n" +
		"#### second prompt  \nanswer two\n"
	run2 := "# aider chat started at 2026-06-09 16:45:00\n" +
		"#### third prompt  \nanswer three\n"
	require.NoError(t, os.WriteFile(
		history, []byte("ignored preamble\n"+run0+run1+run2), 0o600,
	))
	rawID, ok := aider.AiderRawIDAt(history, 1)
	require.True(t, ok, "run 1 raw ID")

	seedSessionWithOpts(t, dataDir, "aider:"+rawID, "repo",
		func(s *db.Session) {
			s.Agent = string(parser.AgentAider)
			vp := aider.AiderVirtualPath(history, 1)
			s.FilePath = &vp
		})

	out, err := executeCommand(newRootCommand(),
		"session", "export", "aider:"+rawID)
	require.NoError(t, err)
	assert.Equal(t, run1, out)
	assert.NotContains(t, out, "first prompt")
	assert.NotContains(t, out, "third prompt")
}

func TestSessionExport_AiderStaleIndexReResolvesBySessionID(t *testing.T) {
	dataDir := newAgentDataDir(t)

	repo := filepath.Join(t.TempDir(), "repo")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	history := filepath.Join(repo, aider.AiderHistoryFileName())
	run0 := "# aider chat started at 2026-06-09 14:01:00\n" +
		"#### first prompt  \nanswer one\n"
	run1 := "# aider chat started at 2026-06-09 15:30:00\n" +
		"#### second prompt  \nanswer two\n"
	require.NoError(t, os.WriteFile(history, []byte(run0+run1), 0o600))
	rawID, ok := aider.AiderRawIDAt(history, 1)
	require.True(t, ok, "run 1 raw ID")

	seedSessionWithOpts(t, dataDir, "aider:"+rawID, "repo",
		func(s *db.Session) {
			s.Agent = string(parser.AgentAider)
			vp := aider.AiderVirtualPath(history, 1)
			s.FilePath = &vp
		})

	inserted := "# aider chat started at 2026-06-09 13:00:00\n" +
		"#### inserted prompt  \ninserted answer\n"
	require.NoError(t, os.WriteFile(
		history, []byte(inserted+run0+run1), 0o600,
	))

	out, err := executeCommand(newRootCommand(),
		"session", "export", "aider:"+rawID)
	require.NoError(t, err)
	assert.Equal(t, run1, out)
	assert.NotContains(t, out, "inserted prompt")
	assert.NotContains(t, out, "first prompt")
}

func TestSessionExport_FailsWhenSourceMissing(t *testing.T) {
	dataDir := newAgentDataDir(t)

	nonExistent := filepath.Join(t.TempDir(), "gone.jsonl")
	seedSessionWithOpts(t, dataDir, "s-1", "proj",
		func(s *db.Session) { s.FilePath = &nonExistent })

	_, err := executeCommand(newRootCommand(),
		"session", "export", "s-1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "source file not found")
}

func TestSessionExport_FailsWhenNotInLocalArchive(t *testing.T) {
	newAgentDataDir(t)

	_, err := executeCommand(newRootCommand(),
		"session", "export", "unknown-id")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not in local archive")
	assert.Contains(t, err.Error(), "unknown-id")
}

// Export inherits --format/--json from the session group but streams raw
// bytes, so it must reject both rather than silently ignore them.
func TestSessionExport_RejectsFormatFlag(t *testing.T) {
	for _, flag := range [][]string{{"--format", "json"}, {"--json"}} {
		t.Run(strings.Join(flag, " "), func(t *testing.T) {
			newAgentDataDir(t)

			args := append([]string{"session", "export", "some-id"}, flag...)
			_, err := executeCommand(newRootCommand(), args...)
			require.Error(t, err)
			assert.Contains(t, err.Error(),
				"--format/--json not supported")
		})
	}
}

func TestSessionExport_RejectsPGFlag(t *testing.T) {
	newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_PG_URL", "postgres://example.test/agentsview")

	_, err := executeCommand(newRootCommand(),
		"session", "export", "some-id", "--pg")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "local-only command")
	assert.Contains(t, err.Error(), "--pg not supported")
}

func TestSessionUsage_MissingReturnsNotFoundWithoutPrinting(t *testing.T) {
	newAgentDataDir(t)
	ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/usage") {
			http.NotFound(w, r)
		} else {
			writeJSONResponse(w, `{"id":"codex:missing","agent":"codex"}`)
		}
	})
	cmd := sessionUsageCommand(t, "session", "usage", "codex:missing", "--server", ts.URL, "--own-only")
	stderr := captureStderr(t, func() {
		out, code, err := sessionUsageDataForCommand(cmd, "codex:missing")
		require.NoError(t, err)
		assert.Nil(t, out)
		assert.Equal(t, tokenUseExitNotFound, code)
	})
	assert.Empty(t, stderr)
}

func TestSessionUsage_ServerFlagUsesHTTP(t *testing.T) {
	newAgentDataDir(t)

	ts, reqs := newRemoteUsageServer(t, remoteUsageSpec{
		canonicalID:   "remote-session",
		serverRunning: true,
	})

	cmd := sessionUsageCommand(t,
		"session", "usage", "remote-session", "--server", ts.URL)

	out, code, err := sessionUsageDataForCommand(cmd, "remote-session")
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, "/api/v1/sessions/remote-session/usage", reqs.UsagePath)
	assert.Equal(t, "breakdown=true&subagents=true", reqs.UsageQuery,
		"remote CLI must request full breakdown rows and subagent usage")
	assert.Equal(t, service.SyncInput{
		ID: "remote-session", Subagents: true, UsageRefresh: true,
	}, reqs.SyncInput)
	assert.Equal(t, []string{
		"/api/v1/version",
		"/api/v1/session-ids/resolve",
		"/api/v1/sessions/sync",
		"/api/v1/sessions/remote-session/usage",
	}, reqs.RequestPath)
	assert.Equal(t, tokenUseExitOK, code)
	assert.Equal(t, "remote-session", out.SessionID)
	assert.Equal(t, "remote-project", out.Project)
	assert.Equal(t, 42, out.TotalOutputTokens)
	assert.True(t, out.ServerRunning)
}

func TestSessionUsage_NoSyncPreservesAuthenticatedResolution(t *testing.T) {
	dataDir := newAgentDataDir(t)
	tokenFile := filepath.Join(dataDir, "remote-token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("test-token\n"), 0o600))
	const rawID = "session-uuid"
	const canonicalID = "codex:" + rawID
	ts, reqs := newRemoteUsageServer(t, remoteUsageSpec{
		canonicalID: canonicalID,
		bearer:      "test-token",
	})
	cmd := sessionUsageCommand(t, "session", "usage", rawID,
		"--server", ts.URL, "--server-token-file", tokenFile, "--no-sync")

	out, code, err := sessionUsageDataForCommand(cmd, rawID)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, tokenUseExitOK, code)
	assert.Equal(t, canonicalID, out.SessionID)
	assert.Equal(t, 42, out.TotalOutputTokens)
	assert.Equal(t, "breakdown=true&subagents=true", reqs.UsageQuery)
	assert.Empty(t, reqs.SyncInput.ID)
	assert.NotContains(t, reqs.RequestPath, "/api/v1/sessions/sync")
}

func TestSessionUsage_NoSyncAutostartDefersSourceSync(t *testing.T) {
	testDataDir(t)
	ts, reqs := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "remote-session"})
	u, err := url.Parse(ts.URL)
	require.NoError(t, err)
	host, portText, err := net.SplitHostPort(u.Host)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	var started bool
	stubStartBackgroundServeForTransport(t, func(
		_ context.Context, cfg *config.Config, _ time.Duration, _ bool,
	) (*DaemonRuntime, error) {
		started = true
		assert.False(t, cfg.NoSync)
		return &DaemonRuntime{Host: host, Port: port}, nil
	})
	cmd := sessionUsageCommand(t, "session", "usage", "remote-session", "--no-sync")
	out, code, err := sessionUsageDataForCommand(cmd, "remote-session")
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.True(t, started)
	assert.Equal(t, tokenUseExitOK, code)
	assert.Empty(t, reqs.SyncInput.ID)
	assert.Equal(t, "breakdown=true&subagents=true", reqs.UsageQuery)
}

func TestSessionUsage_NoSyncDiscoveredDaemon(t *testing.T) {
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		code      int
		wantError bool
	}{
		{
			"subagent usage", http.StatusOK,
			`{"session_id":"codex:parent","total_output_tokens":24,"has_token_data":true,"subagent_count":2}`,
			tokenUseExitOK, false,
		},
		{
			"no data", http.StatusOK,
			`{"session_id":"codex:parent","has_token_data":false,"has_cost":false}`,
			tokenUseExitNoTokenData, false,
		},
		{"missing", http.StatusNotFound, "", tokenUseExitNotFound, false},
		{"unauthorized", http.StatusUnauthorized, "", tokenUseExitErr, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := newAgentDataDir(t)
			writeTestConfig(t, dataDir, `auth_token = "test-token"`)
			var paths []string
			ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "Bearer test-token", r.Header.Get("Authorization"))
				paths = append(paths, r.URL.Path)
				switch r.URL.Path {
				case "/api/v1/sessions/codex:parent":
					writeJSONResponse(w, `{"id":"codex:parent","agent":"codex"}`)
				case "/api/v1/sessions/codex:parent/usage":
					assert.Equal(t, "breakdown=true&subagents=true", r.URL.RawQuery)
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				default:
					http.NotFound(w, r)
				}
			})
			registerSyncRouteTestRuntime(t, dataDir, ts.URL)
			cmd := sessionUsageCommand(t, "session", "usage", "codex:parent", "--no-sync")
			out, code, err := sessionUsageDataForCommand(cmd, "codex:parent")
			if tc.wantError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.code, code)
			assert.Equal(t, []string{
				"/api/v1/sessions/codex:parent",
				"/api/v1/sessions/codex:parent/usage",
			}, paths)
			if tc.code == tokenUseExitOK {
				require.NotNil(t, out)
				assert.Equal(t, 24, out.TotalOutputTokens)
				assert.Equal(t, 2, out.SubagentCount)
			}
		})
	}
}

func TestSessionUsage_NoSyncLocalAttributionAndMissingData(t *testing.T) {
	for _, tc := range []struct {
		name     string
		id       string
		ownOnly  bool
		code     int
		output   int
		children int
	}{
		{"subagent usage", "claude:parent-only", false, tokenUseExitOK, 24, 1},
		{"own only", "claude:parent-only", true, tokenUseExitNoTokenData, 0, 0},
		{"missing", "claude:missing", false, tokenUseExitNotFound, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := newAgentDataDir(t)
			localDB := dbtest.OpenTestDBAt(t, sessionsDBPath(dataDir))
			seedSubagentOnlyUsage(t, localDB, "claude:parent-only", "agent-child", 24)
			backend := localArchiveQueryBackend{
				cfg:      config.Config{DBPath: sessionsDBPath(dataDir)},
				database: localDB,
				offline:  true,
			}
			out, code, err := backend.SessionUsage(t.Context(), sessionUsageQuery{
				SessionID: tc.id, OwnOnly: tc.ownOnly, NoSync: true,
			})
			require.NoError(t, err)
			assert.Equal(t, tc.code, code)
			if tc.code == tokenUseExitNotFound {
				assert.Nil(t, out)
				return
			}
			require.NotNil(t, out)
			assert.Equal(t, tc.output, out.TotalOutputTokens)
			assert.Equal(t, tc.children, out.SubagentCount)
		})
	}
}

func TestSessionUsageRemoteCombinedAPIVersionRequirements(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		version                  int
		noSync                   bool
		wantError, wantErrorAlso string
	}{
		{
			name:          "combined usage requires API 6",
			version:       server.SubagentUsageAPIVersion - 1,
			wantError:     "does not support combined subagent usage",
			wantErrorAlso: "--own-only",
		},
		{
			name:      "refresh requires API 12",
			version:   server.UsageRefreshAPIVersion - 1,
			wantError: "pass --no-sync",
		},
		{
			name:    "no-sync reads combined usage from API 6",
			version: server.SubagentUsageAPIVersion,
			noSync:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newAgentDataDir(t)
			ts, reqs := newRemoteUsageServer(t, remoteUsageSpec{
				canonicalID: "remote-session", apiVersion: tc.version,
			})
			args := []string{"session", "usage", "remote-session", "--server", ts.URL}
			if tc.noSync {
				args = append(args, "--no-sync")
			}
			cmd := sessionUsageCommand(t, args...)
			out, code, err := sessionUsageDataForCommand(cmd, "remote-session")
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				if tc.wantErrorAlso != "" {
					assert.Contains(t, err.Error(), tc.wantErrorAlso)
				}
				assert.Nil(t, out)
				assert.Equal(t, tokenUseExitErr, code)
				assert.Equal(t, []string{"/api/v1/version"}, reqs.RequestPath)
				assert.Empty(t, reqs.SyncInput.ID)
				assert.Empty(t, reqs.UsagePath)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, out)
			assert.Equal(t, tokenUseExitOK, code)
			assert.Equal(t, 42, out.TotalOutputTokens)
			assert.Empty(t, reqs.SyncInput.ID)
			assert.NotContains(t, reqs.RequestPath, "/api/v1/sessions/sync")
		})
	}
}

func TestSessionUsage_ServerFlagOwnOnlySkipsSubagents(t *testing.T) {
	newAgentDataDir(t)

	ts, reqs := newRemoteUsageServer(t, remoteUsageSpec{
		canonicalID:   "remote-session",
		apiVersion:    4,
		serverRunning: true,
	})

	cmd := sessionUsageCommand(t,
		"session", "usage", "remote-session", "--server", ts.URL, "--own-only")

	out, code, err := sessionUsageDataForCommand(cmd, "remote-session")
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, "breakdown=true", reqs.UsageQuery,
		"--own-only must not ask the daemon for subagent usage")
	assert.Empty(t, reqs.SyncInput.ID, "--own-only reads archived usage over HTTP")
	assert.NotContains(t, reqs.RequestPath, "/api/v1/sessions/sync")
	assert.Equal(t, tokenUseExitOK, code)
}

// seedSubagentOnlyUsage seeds a parent session with no usage of its own and
// one subagent transcript that holds all the token data, which is the shape
// that used to make `session usage <parent>` exit 3 with an empty report.
func seedSubagentOnlyUsage(
	t *testing.T, d *archivedb.DB, parentID, childID string, outputTokens int,
) {
	t.Helper()
	recordFixtureInstallation(t, d)
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID:               parentID,
		Project:          "local-project",
		Machine:          "usage-host",
		Agent:            "claude",
		MessageCount:     2,
		UserMessageCount: 2,
	}))
	require.NoError(t, d.UpsertSession(t.Context(), db.Session{
		ID:                   childID,
		Project:              "local-project",
		Machine:              "usage-host",
		Agent:                "claude",
		MessageCount:         2,
		ParentSessionID:      &parentID,
		RelationshipType:     "subagent",
		TotalOutputTokens:    outputTokens,
		HasTotalOutputTokens: true,
	}))
}

func TestSessionUsage_LocalSubagentInclusionToggle(t *testing.T) {
	for _, tc := range []struct {
		name          string
		args          []string
		wantCode      int
		wantChildren  int
		wantTokens    int
		wantTokenData bool
	}{
		{"default includes", nil, tokenUseExitOK, 1, 24, true},
		{"own-only excludes", []string{"--own-only"}, tokenUseExitNoTokenData, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := newAgentDataDir(t)
			t.Setenv("AGENTSVIEW_NO_DAEMON", "1")

			localDB := dbtest.OpenTestDBAt(t, sessionsDBPath(dataDir))
			seedSubagentOnlyUsage(t, localDB, "claude:parent-only", "agent-child", 24)

			args := append([]string{"session", "usage", "claude:parent-only"}, tc.args...)
			cmd := sessionUsageCommand(t, args...)
			out, code, err := sessionUsageDataForCommand(cmd, "claude:parent-only")
			require.NoError(t, err)
			require.NotNil(t, out)
			assert.Equal(t, tc.wantCode, code)
			assert.Equal(t, "claude:parent-only", out.SessionID)
			assert.Equal(t, tc.wantChildren, out.SubagentCount)
			assert.Equal(t, tc.wantTokens, out.TotalOutputTokens)
			assert.Equal(t, tc.wantTokenData, out.HasTokenData)
		})
	}
}

func TestSessionUsage_PGFlagIncludesSubagentUsage(t *testing.T) {
	dataDir := newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_PG_URL", "postgres://example.test/agentsview")

	pgDB := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "pg.db"))
	seedSubagentOnlyUsage(t, pgDB, "claude:pg-parent", "agent-pg-child", 42)

	stubPGReadStore(t, pgDB)

	cmd := sessionUsageCommand(t, "session", "usage", "claude:pg-parent", "--pg")

	out, code, err := sessionUsageDataForCommand(cmd, "claude:pg-parent")
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, tokenUseExitOK, code)
	assert.Equal(t, 1, out.SubagentCount)
	assert.Equal(t, 42, out.TotalOutputTokens)
}

func TestSessionUsageNoSyncUsesReadOnlyDaemonWithMalformedLocalArchive(t *testing.T) {
	dataDir := newAgentDataDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "sessions.db"), []byte("not a database"), 0o600))
	ts, paths := readOnlySessionUsageRuntimeServer(t)
	registerTestRuntime(t, dataDir, ts.URL, true)
	cmd := sessionUsageCommand(t, "session", "usage", "remote-session", "--no-sync")
	out, code, err := sessionUsageDataForCommand(cmd, "remote-session")
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, tokenUseExitOK, code)
	assert.Equal(t, 42, out.TotalOutputTokens)
	assert.NotContains(t, *paths, "/api/v1/sessions/sync")
}

func TestSessionUsage_UsesDiscoveredDaemon(t *testing.T) {
	for _, tc := range []struct {
		name     string
		readOnly bool
	}{
		{name: "writable daemon"},
		{name: "archived read-only daemon", readOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := newAgentDataDir(t)
			var paths *[]string
			var ts *httptest.Server
			if tc.readOnly {
				ts, paths = readOnlySessionUsageRuntimeServer(t)
				registerTestRuntime(t, dataDir, ts.URL, true)
			} else {
				ts = sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					switch r.URL.Path {
					case "/api/v1/version":
						writeJSONResponse(w, `{"api_version":45}`)
					case "/api/v1/session-ids/resolve":
						writeJSONResponse(w, `{"ids":["remote-session"],"raw_suffix":true}`)
					case "/api/v1/sessions/sync":
						_, _ = w.Write([]byte(`{"id":"remote-session"}`))
					case "/api/v1/sessions/remote-session/usage":
						_, _ = w.Write([]byte(`{
							"session_id": "remote-session",
							"agent": "codex",
							"project": "remote-project",
						"total_output_tokens": 42,
						"peak_context_tokens": 2048,
						"has_token_data": true,
						"cost": {"microdollars": 500000},
						"has_cost": true,
						"models": ["gpt-5.1"],
						"unpriced_models": []
					}`))
					default:
						http.Error(w, "unexpected path: "+r.URL.Path, http.StatusInternalServerError)
						http.NotFound(w, r)
					}
				})
				registerSyncRouteTestRuntime(t, dataDir, ts.URL)
			}

			cmd := sessionUsageCommand(t, "session", "usage", "remote-session")
			out, code, err := sessionUsageDataForCommand(cmd, "remote-session")
			require.NoError(t, err)
			require.NotNil(t, out)
			assert.Equal(t, tokenUseExitOK, code)
			assert.Equal(t, 42, out.TotalOutputTokens)
			assert.NoFileExists(t, filepath.Join(dataDir, "sessions.db"))
			if tc.readOnly {
				assert.False(t, out.RefreshIncomplete)
				assert.Contains(t, *paths, "/api/v1/sessions/sync")
				return
			}
			assert.Equal(t, "remote-session", out.SessionID)
			assert.True(t, out.ServerRunning)
		})
	}
}

func readOnlySessionUsageRuntimeServer(
	t *testing.T,
) (*httptest.Server, *[]string) {
	t.Helper()
	paths := []string{}
	ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		switch r.URL.Path {
		case "/api/v1/version":
			writeJSONResponse(w, `{"api_version":45}`)
		case "/api/v1/session-ids/resolve":
			writeJSONResponse(w, `{"ids":["remote-session"],"raw_suffix":true}`)
		case "/api/v1/sessions/sync":
			assert.Equal(t, http.MethodPost, r.Method)
			w.WriteHeader(http.StatusNotImplemented)
		case "/api/v1/sessions/remote-session/usage":
			writeJSONResponse(w, `{
				"session_id":"remote-session",
				"agent":"codex",
				"project":"remote-project",
				"total_output_tokens":42,
				"has_token_data":true
			}`)
		default:
			http.NotFound(w, r)
		}
	})
	return ts, &paths
}

func sessionUsageRuntimeServer(
	t *testing.T,
	sessionHandler http.HandlerFunc,
) *httptest.Server {
	t.Helper()
	return sessionUsageRuntimeServerWithMachines(
		t, `{"machines":[],"machine_labels":{},"machine_aliases":{}}`,
		sessionHandler,
	)
}

func sessionUsageRuntimeServerWithMachines(
	t *testing.T,
	machineResponse string,
	sessionHandler http.HandlerFunc,
	onMachineRequest ...func(),
) *httptest.Server {
	t.Helper()
	ping := daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: "test",
	})
	ts := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		if r.URL.Path == "/api/ping" {
			ping.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/sync" && r.URL.Query().Get("startup_only") == "true" {
			writeJSONResponse(w, `{}`)
			return
		}
		if r.URL.Path == "/api/v1/machines" {
			if len(onMachineRequest) > 0 {
				onMachineRequest[0]()
			}
			writeJSONResponse(w, machineResponse)
			return
		}
		sessionHandler(w, r)
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestSessionUsage_ServerFlagResolvesBareID(t *testing.T) {
	newAgentDataDir(t)
	const bareID = "019da6a6-8c67-7c23-b102-ef48502852d0"
	const canonicalID = "codex:" + bareID

	ts, reqs := newRemoteUsageServer(t, remoteUsageSpec{
		canonicalID:   canonicalID,
		serverRunning: true,
	})

	cmd := sessionUsageCommand(t,
		"session", "usage", bareID, "--server", ts.URL, "--no-sync")

	out, code, err := sessionUsageDataForCommand(cmd, bareID)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, tokenUseExitOK, code)
	assert.Equal(t, canonicalID, out.SessionID)
	assert.Equal(t, "/api/v1/sessions/"+canonicalID+"/usage", reqs.UsagePath)
	assert.Equal(t, []string{"/api/v1/version", "/api/v1/session-ids/resolve", "/api/v1/sessions/" + canonicalID + "/usage"}, reqs.RequestPath)
}

func TestSessionUsage_ServerFlagResolvesKimiRawID(t *testing.T) {
	newAgentDataDir(t)
	const rawID = "project-hash:session-uuid"
	const canonicalID = "kimi:" + rawID

	ts, reqs := newRemoteUsageServer(t, remoteUsageSpec{
		canonicalID:   canonicalID,
		agent:         "kimi",
		outputTokens:  84,
		serverRunning: true,
	})

	cmd := sessionUsageCommand(t,
		"session", "usage", rawID, "--server", ts.URL)

	out, code, err := sessionUsageDataForCommand(cmd, rawID)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, tokenUseExitOK, code)
	assert.Equal(t, canonicalID, out.SessionID)
	assert.Equal(t, "/api/v1/sessions/"+canonicalID+"/usage", reqs.UsagePath)
}

func TestSessionUsage_ServerFlagDoesNotSendConfigAuthToken(t *testing.T) {
	dataDir := newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_SERVER_TOKEN", "")
	writeTestConfig(t, dataDir, `auth_token = "local-secret"`)

	ts, _ := newRemoteUsageServer(t, remoteUsageSpec{
		canonicalID:   "remote-session",
		serverRunning: true,
	})

	cmd := sessionUsageCommand(t,
		"session", "usage", "remote-session", "--server", ts.URL)

	out, _, err := sessionUsageDataForCommand(cmd, "remote-session")
	require.NoError(t, err)
	require.NotNil(t, out)
}

func TestSessionUsage_ServerFlagDoesNotLoadLocalConfig(t *testing.T) {
	dataDir := newAgentDataDir(t)
	writeTestConfig(t, dataDir, `not = valid = toml`)

	ts, _ := newRemoteUsageServer(t, remoteUsageSpec{
		canonicalID:   "remote-session",
		serverRunning: true,
	})

	cmd := sessionUsageCommand(t,
		"session", "usage", "remote-session", "--server", ts.URL)

	out, _, err := sessionUsageDataForCommand(cmd, "remote-session")
	require.NoError(t, err)
	require.NotNil(t, out)
}

func TestSessionUsage_ServerTokenSendsBearer(t *testing.T) {
	dataDir := newAgentDataDir(t)
	tokenFile := filepath.Join(dataDir, "remote-token")
	require.NoError(t, os.WriteFile(
		tokenFile, []byte("remote-secret\n"), 0o600,
	))

	ts, _ := newRemoteUsageServer(t, remoteUsageSpec{
		canonicalID:   "remote-session",
		bearer:        "remote-secret",
		serverRunning: true,
	})

	cmd := sessionUsageCommand(t,
		"session", "usage", "remote-session",
		"--server", ts.URL,
		"--server-token-file", tokenFile)

	out, _, err := sessionUsageDataForCommand(cmd, "remote-session")
	require.NoError(t, err)
	require.NotNil(t, out)
}

func TestSessionUsage_ServerTokenFileExpandsHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	tokenFile := filepath.Join(home, "remote-token")
	require.NoError(t, os.WriteFile(
		tokenFile, []byte("remote-secret\n"), 0o600,
	))

	ts, _ := newRemoteUsageServer(t, remoteUsageSpec{
		canonicalID:   "remote-session",
		bearer:        "remote-secret",
		serverRunning: true,
	})

	cmd := sessionUsageCommand(t,
		"session", "usage", "remote-session",
		"--server", ts.URL,
		"--server-token-file", "~/remote-token")

	out, _, err := sessionUsageDataForCommand(cmd, "remote-session")
	require.NoError(t, err)
	require.NotNil(t, out)
}

func TestSessionUsage_ServerHTTPClientHasTimeout(t *testing.T) {
	oldClient := sessionUsageHTTPClient
	sessionUsageHTTPClient = &http.Client{Timeout: 20 * time.Millisecond} //nolint:kennlint // deadlinetest: the held usage response ends only when the client deadline expires
	t.Cleanup(func() { sessionUsageHTTPClient = oldClient })

	newAgentDataDir(t)

	usageBlock := make(chan struct{})
	defer close(usageBlock)
	ts, _ := newRemoteUsageServer(t, remoteUsageSpec{
		canonicalID: "remote-session",
		usageBlock:  usageBlock,
	})

	cmd := sessionUsageCommand(t,
		"session", "usage", "remote-session", "--server", ts.URL)

	out, code, err := sessionUsageDataForCommand(cmd, "remote-session")

	require.Error(t, err)
	var netErr net.Error
	require.ErrorAs(t, err, &netErr)
	assert.True(t, netErr.Timeout(), "expected client timeout error, got %v", err)
	assert.Nil(t, out)
	assert.Equal(t, tokenUseExitErr, code)
}

func TestSessionUsage_ConfiguredPGWithoutFlagUsesSQLite(t *testing.T) {
	dataDir := newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_PG_URL", "postgres://example.test/agentsview")
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")

	localDB := dbtest.OpenTestDBAt(t, sessionsDBPath(dataDir))
	seedUsageSession(t, localDB, "local-session", "local-project", "codex", 24)

	forbidPGReadStore(t)

	cmd := sessionUsageCommand(t, "session", "usage", "local-session")

	out, code, err := sessionUsageDataForCommand(cmd, "local-session")
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, tokenUseExitOK, code)
	assert.Equal(t, "local-session", out.SessionID)
	assert.Equal(t, "local-project", out.Project)
	assert.Equal(t, 24, out.TotalOutputTokens)
	assert.False(t, out.ServerRunning)
}

func TestSessionUsage_PGFlagUsesPGStore(t *testing.T) {
	dataDir := newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_PG_URL", "postgres://example.test/agentsview")

	pgDB := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "pg.db"))
	seedUsageSession(t, pgDB, "pg-session", "pg-project", "codex", 42)

	stub := stubPGReadStore(t, pgDB)

	cmd := sessionUsageCommand(t, "session", "usage", "pg-session", "--pg")

	out, code, err := sessionUsageDataForCommand(cmd, "pg-session")
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.True(t, stub.Opened, "expected session usage --pg to open PG store")
	assert.Equal(t, "postgres://example.test/agentsview", stub.PG.URL)
	assert.Equal(t, tokenUseExitOK, code)
	assert.Equal(t, "pg-session", out.SessionID)
	assert.Equal(t, "pg-project", out.Project)
	assert.Equal(t, 42, out.TotalOutputTokens)
	assert.False(t, out.ServerRunning)
}

func TestSessionUsage_PGFlagResolvesBareSessionID(t *testing.T) {
	dataDir := newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_PG_URL", "postgres://example.test/agentsview")

	bareID := "019da6a6-8c67-7c23-b102-ef48502852d0"
	storedID := "codex:" + bareID
	pgDB := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "pg.db"))
	seedUsageSession(t, pgDB, storedID, "pg-project", "codex", 42)

	stubPGReadStore(t, pgDB)

	cmd := sessionUsageCommand(t, "session", "usage", bareID, "--pg")

	out, code, err := sessionUsageDataForCommand(cmd, bareID)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, tokenUseExitOK, code)
	assert.Equal(t, storedID, out.SessionID)
	assert.Equal(t, "pg-project", out.Project)
	assert.Equal(t, 42, out.TotalOutputTokens)
}

func TestSessionUsage_PGFlagResolvesColonBearingRawSessionID(t *testing.T) {
	dataDir := newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_PG_URL", "postgres://example.test/agentsview")

	rawID := "project-hash:session-uuid"
	storedID := "kimi:" + rawID
	pgDB := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "pg.db"))
	seedUsageSession(t, pgDB, storedID, "pg-project", "kimi", 84)

	stubPGReadStore(t, pgDB)

	cmd := sessionUsageCommand(t, "session", "usage", rawID, "--pg")

	out, code, err := sessionUsageDataForCommand(cmd, rawID)
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, tokenUseExitOK, code)
	assert.Equal(t, storedID, out.SessionID)
	assert.Equal(t, "pg-project", out.Project)
	assert.Equal(t, 84, out.TotalOutputTokens)
}

// TestSessionSync_UnknownID_ReportsNoFilePath verifies that the
// sync engine is plumbed in direct mode. No daemon running, no
// sessions in DB — Execute returns an error whose message contains
// "no file_path recorded" AND the missing id. Critically the
// error must NOT be db.ErrReadOnly (that would mean the engine
// was nil, i.e. direct-backend constructed without a real
// sync.Engine as in the default newService path).
func TestSessionSync_UnknownID_ReportsNoFilePath(t *testing.T) {
	newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")

	_, err := executeCommand(newRootCommand(),
		"session", "sync", "missing-id")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "missing-id")
	assert.Contains(t, err.Error(), "no file_path recorded",
		"error should come from directBackend.Sync validation, not ErrReadOnly")
	assert.NotContains(t, err.Error(), "read-only",
		"engine must be plumbed; got ErrReadOnly-style message: %v", err)
}

func TestSessionSync_PGFlagRefusesWrite(t *testing.T) {
	newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_PG_URL", "postgres://example.test/agentsview")

	_, err := executeCommand(newRootCommand(),
		"session", "sync", "--pg", "some-id")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--pg is read-only")
	assert.Contains(t, err.Error(), "write commands")
}

func TestSessionSync_ServerFlagTreatsPathShapedArgAsRemotePath(t *testing.T) {
	dataDir := newAgentDataDir(t)
	writeTestConfig(t, dataDir, `not = valid = toml`)

	var got struct {
		ID   string `json:"id"`
		Path string `json:"path"`
	}
	ts := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, "/api/v1/sessions/sync", r.URL.Path)
			if !assert.NoError(t, json.UnmarshalRead(r.Body, &got)) {
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id": "remote-session",
				"agent": "codex",
				"project": "remote-project"
			}`))
		}))
	defer ts.Close()

	out, err := executeCommand(newRootCommand(),
		"session", "sync", "--server", ts.URL,
		"/remote/session.jsonl", "--json")
	require.NoError(t, err)
	assert.Contains(t, out, `"id":"remote-session"`)
	assert.Empty(t, got.ID)
	assert.Equal(t, "/remote/session.jsonl", got.Path)
}

// TestSessionSync_AgainstReadOnlyDaemon_Refuses verifies the CLI
// refuses to sync when a pg serve (ReadOnly=true) daemon owns
// the runtime record. Discovery uses the shared daemon ping
// endpoint, so the fixture must answer /api/ping.
func TestSessionSync_AgainstReadOnlyDaemon_Refuses(t *testing.T) {
	dataDir := daemonRuntimeDir(t)
	t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)

	host, port := testPingServer(t)
	writeDaemonRuntimeForTest(t, dataDir, host, port, "test", true)

	_, err := executeCommand(newRootCommand(),
		"session", "sync", "some-id")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "read-only",
		"should refuse against pg serve daemon")
}

// TestSessionSync_WhenDaemonRuntimeUnprobeable_Refuses verifies that
// an unprobeable writable runtime record still suppresses direct writes.
func TestSessionSync_WhenDaemonRuntimeUnprobeable_Refuses(t *testing.T) {
	dataDir := daemonRuntimeDir(t)
	t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)

	// Bind then immediately close so the port is guaranteed
	// free and no TCP listener is accepting.
	ln, port := freeTCPListener(t)
	ln.Close()

	_, err := WriteDaemonRuntime(
		dataDir, "127.0.0.1", port, "test", false,
	)
	require.NoError(t, err)
	t.Cleanup(func() { RemoveDaemonRuntime(dataDir) })

	_, err = executeCommand(newRootCommand(),
		"session", "sync", "some-id")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not responding",
		"should refuse against unreachable active daemon")
	assert.NotContains(t, err.Error(), "no file_path",
		"must not fall through to direct-write engine")
}

func TestSessionSync_ColdArchiveWriteAutoStartsDaemon(t *testing.T) {
	dataDir := daemonRuntimeDir(t)
	t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)

	var syncCalled bool
	ts := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter, r *http.Request,
	) {
		if !assert.Equal(t, "/api/v1/sessions/sync", r.URL.Path) {
			return
		}
		if !assert.Equal(t, http.MethodPost, r.Method) {
			return
		}
		syncCalled = true
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"daemon-synced"}`))
	}))
	t.Cleanup(ts.Close)

	rt := daemonRuntimeFromTestURL(t, ts.URL)
	oldStart := startBackgroundServeForTransport
	startBackgroundServeForTransport = func(
		_ context.Context, cfg *config.Config, timeout time.Duration, _ bool,
	) (*DaemonRuntime, error) {
		assert.Equal(t, dataDir, cfg.DataDir)
		assert.Equal(t, backgroundAutoStartReadyTimeout, timeout)
		return rt, nil
	}
	t.Cleanup(func() { startBackgroundServeForTransport = oldStart })

	out, err := executeCommand(newRootCommand(),
		"session", "sync", "some-id")
	require.NoError(t, err)
	assert.True(t, syncCalled)
	assert.Contains(t, out, "synced: daemon-synced")
	assert.NoFileExists(t, filepath.Join(dataDir, "sessions.db"))
}

func daemonRuntimeFromTestURL(t *testing.T, rawURL string) *DaemonRuntime {
	t.Helper()

	u, err := url.Parse(rawURL)
	require.NoError(t, err)
	host, portText, err := net.SplitHostPort(u.Host)
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	return &DaemonRuntime{Host: host, Port: port}
}

// TestSessionWatch_ExitsOnCancel cancels only after the real service subscribes.
func TestSessionWatch_ExitsOnCancel(t *testing.T) {
	dataDir := newAgentDataDir(t)
	seedSession(t, dataDir, "s-watch", "proj")

	root := newRootCommand()
	buf := &bytes.Buffer{}
	root.SetOut(buf)
	root.SetErr(buf)
	root.SetArgs([]string{"session", "watch", "s-watch"})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := false
	original := sessionWatchStarted
	sessionWatchStarted = func() { started = true; cancel() }
	t.Cleanup(func() { sessionWatchStarted = original })
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()

	var execErr error
	select {
	case execErr = <-done:
	case <-time.After(3 * time.Second):
		require.FailNow(t, "session watch did not exit within 3s after ctx cancel")
	}

	// Clean cancellation must surface as either nil (upstream channel
	// closed on ctx cancel) or an error that wraps context.Canceled.
	// Anything else indicates a regression that earlier versions of
	// this test swallowed by discarding execErr.
	if execErr != nil && !errors.Is(execErr, context.Canceled) {
		require.FailNowf(t, "expected nil or context.Canceled", "got %v", execErr)
	}

	assert.True(t, started, "the real Watch subscription must start before cancellation")

	// Any output must be valid NDJSON. Empty output is fine.
	for line := range bytes.SplitSeq(buf.Bytes(), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var ev map[string]any
		require.NoError(t, json.Unmarshal(line, &ev),
			"non-NDJSON line: %q", line)
	}
}

// TestSessionWatch_UnknownID_FailsFast verifies that `session
// watch` against an unknown session id fails fast with a clear
// "session not found" error rather than returning an indefinitely
// live heartbeat stream. Slow-failure mode would be a contract
// footgun for automation scripts.
func TestSessionWatch_UnknownID_FailsFast(t *testing.T) {
	dataDir := newAgentDataDir(t)
	seedEmptyArchive(t, dataDir)

	_, err := executeCommand(newRootCommand(),
		"session", "watch", "unknown-id")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "session not found",
		"expected 'session not found' error; got: %v", err)
	assert.Contains(t, err.Error(), "unknown-id",
		"error should name the missing session id")
}

// Watch streams a fixed NDJSON format, so it rejects --format/--json
// inherited from the session group. The guard fires before any service
// resolution, so no archive setup is needed.
func TestSessionWatch_RejectsFormatFlag(t *testing.T) {
	for _, flag := range [][]string{{"--format", "json"}, {"--json"}} {
		t.Run(strings.Join(flag, " "), func(t *testing.T) {
			newAgentDataDir(t)

			args := append([]string{"session", "watch", "some-id"}, flag...)
			_, err := executeCommand(newRootCommand(), args...)
			require.Error(t, err)
			assert.Contains(t, err.Error(),
				"--format/--json not supported")
		})
	}
}

// TestLooksLikePath covers both POSIX and Windows-style separators
// so "./session.jsonl" works on Windows and bare session IDs stay
// classified as IDs regardless of platform.
func TestLooksLikePath(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"abc-123", false},
		{"550e8400-e29b-41d4-a716-446655440000", false},
		{"codex:my-session", false},
		{".", true},
		{"..", true},
		{"./session.jsonl", true},
		{"../parent/session.jsonl", true},
		{`.\session.jsonl`, true},
		{`..\parent\session.jsonl`, true},
		{"subdir/session.jsonl", true},
		{`subdir\session.jsonl`, true},
		{"/abs/path.jsonl", true},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			if got := looksLikePath(tc.in); got != tc.want {
				assert.Equal(t, tc.want, got, "looksLikePath(%q)", tc.in)
			}
		})
	}
}

func TestPrintSessionParentHumanClearAbsent(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	printSessionParentHuman(&out, "worker", &db.SessionExternalParent{}, true)
	assert.Equal(t, "worker: no launcher parent to remove\n", out.String())
}

func TestSessionUsageResolvesMissingIDsBySyncStatus(t *testing.T) {
	const clearStatus = `{"archive_stale":false,"upgrade_pending":false,"writes_paused":false,"startup_pending":false,"stats":{}}`
	for _, tc := range []struct {
		name, id, statusBody      string
		statusCode                int
		noSync, ownOnly, imported bool
		wantErr, wantErrAlso      string
		wantCode, resolveLookups  int
		wantStatusChecks          int
	}{
		{
			name: "startup ingestion pending", id: "absent",
			statusBody: `{"archive_stale":false,"startup_pending":true,"stats":{}}`,
			wantErr:    "session usage is not ready", wantCode: tokenUseExitErr,
			resolveLookups: 1, wantStatusChecks: 1,
		},
		{
			name: "idle catch-up pending", id: "absent",
			statusBody: `{"sync_pending":true,"archive_stale":false,"startup_pending":false,"stats":{}}`,
			wantErr:    "session usage is not ready", wantCode: tokenUseExitErr,
			resolveLookups: 1, wantStatusChecks: 1,
		},
		{
			name: "archive rebuild pending", id: "absent",
			statusBody: `{"archive_stale":true,"startup_pending":false,"stats":{}}`,
			wantErr:    "session usage is not ready", wantCode: tokenUseExitErr,
			resolveLookups: 1, wantStatusChecks: 1,
		},
		{
			name: "scoped parser upgrade pending", id: "absent",
			statusBody: `{"archive_stale":false,"upgrade_pending":true,"writes_paused":true,"startup_pending":false,"stats":{}}`,
			wantErr:    "parser upgrades", wantCode: tokenUseExitErr,
			resolveLookups: 1, wantStatusChecks: 1,
		},
		{
			name: "still absent after clear status", id: "absent",
			statusBody: clearStatus, wantCode: tokenUseExitNotFound,
			resolveLookups: 2, wantStatusChecks: 1,
		},
		{
			name: "status unavailable", id: "absent",
			statusCode: http.StatusServiceUnavailable,
			statusBody: `{"title":"Service Unavailable","status":503,"detail":"status unavailable"}`,
			wantErr:    "checking sync status:", wantErrAlso: "503",
			wantCode: tokenUseExitErr, resolveLookups: 1, wantStatusChecks: 1,
		},
		{
			name: "imported after clear status", id: "remote-session",
			statusBody: clearStatus, imported: true, wantCode: tokenUseExitOK,
			resolveLookups: 2, wantStatusChecks: 1,
		},
		{
			name: "no-sync skips status", id: "absent", statusBody: clearStatus,
			noSync: true, wantCode: tokenUseExitNotFound, resolveLookups: 1,
		},
		{
			name: "own-only skips status", id: "absent", statusBody: clearStatus,
			ownOnly: true, wantCode: tokenUseExitNotFound, resolveLookups: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newAgentDataDir(t)
			ts, requests := newRemoteUsageServer(t, remoteUsageSpec{
				canonicalID: "remote-session",
			})
			original := ts.Config.Handler
			resolveLookups := 0
			statusChecks := 0
			ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/session-ids/resolve" {
					resolveLookups++
					if tc.imported && statusChecks > 0 {
						original.ServeHTTP(w, r)
					} else {
						writeJSONResponse(w, `{"ids":[],"raw_suffix":true,"trashed":false}`)
					}
					return
				}
				if r.URL.Path == "/api/v1/sync/status" {
					requests.RequestPath = append(requests.RequestPath, r.URL.Path)
					statusChecks++
					if tc.statusCode != 0 {
						w.Header().Set("Content-Type", "application/problem+json")
						w.WriteHeader(tc.statusCode)
						_, _ = w.Write([]byte(tc.statusBody))
						return
					}
					writeJSONResponse(w, tc.statusBody)
					return
				}
				original.ServeHTTP(w, r)
			})

			args := []string{"session", "usage", tc.id, "--server", ts.URL}
			if tc.noSync {
				args = append(args, "--no-sync")
			}
			if tc.ownOnly {
				args = append(args, "--own-only")
			}
			cmd := sessionUsageCommand(t, args...)
			out, code, err := sessionUsageDataForCommand(cmd, tc.id)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				if tc.wantErrAlso != "" {
					assert.Contains(t, err.Error(), tc.wantErrAlso)
				}
				assert.Nil(t, out)
			} else {
				require.NoError(t, err)
				if tc.imported {
					require.NotNil(t, out)
					assert.Equal(t, 42, out.TotalOutputTokens)
				} else {
					assert.Nil(t, out)
				}
			}
			assert.Equal(t, tc.wantCode, code)
			assert.Equal(t, tc.resolveLookups, resolveLookups)
			assert.Equal(t, tc.wantStatusChecks, statusChecks)
			if !tc.imported {
				assert.Empty(t, requests.SyncInput.ID)
			}
		})
	}
}

func TestSessionUsageIncompleteRefreshReturnsAvailableUsage(t *testing.T) {
	const reason = "startup ingestion is incomplete"
	newAgentDataDir(t)
	ts, _ := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "remote-session"})
	original := ts.Config.Handler
	ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/sessions/sync" {
			http.Error(w, reason, http.StatusConflict)
			return
		}
		original.ServeHTTP(w, r)
	})
	var out *sessionUsageOutput
	var code int
	stderr := captureStderr(t, func() {
		cmd := sessionUsageCommand(t, "session", "usage", "remote-session", "--server", ts.URL)
		var err error
		out, code, err = sessionUsageDataForCommand(cmd, "remote-session")
		require.NoError(t, err)
		require.NotNil(t, out)
	})
	assert.Equal(t, 42, out.TotalOutputTokens)
	assert.True(t, out.RefreshIncomplete)
	assert.Equal(t, tokenUseExitOK, code)
	assert.Contains(t, stderr, "warning: couldn't refresh usage; saved totals may be out of date")
	assert.Contains(t, stderr, reason)
}

func shortenSessionUsagePoll(t *testing.T) {
	t.Helper()
	previous := sessionUsagePollInterval
	sessionUsagePollInterval = 10 * time.Millisecond
	t.Cleanup(func() { sessionUsagePollInterval = previous })
}

// sessionUsageHandlerTransport runs the fixture handler without socket I/O,
// allowing synctest to control the polling deadline.
type sessionUsageHandlerTransport struct {
	handler http.Handler
}

func (transport sessionUsageHandlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	response := httptest.NewRecorder()
	transport.handler.ServeHTTP(response, r)
	return response.Result(), nil
}

func TestSessionUsageWait(t *testing.T) {
	shortenSessionUsagePoll(t)
	for _, tc := range []struct {
		name           string
		missing        bool
		missingForever bool
		wantSyncs      int
	}{
		{name: "pending session appears", missing: true, wantSyncs: 1},
		{name: "still missing after catch-up", missing: true, missingForever: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				if tc.missingForever {
					previous := sessionUsageWaitTimeout
					// Expire halfway between polls so the deadline and next retry
					// cannot become runnable at the same virtual instant.
					sessionUsageWaitTimeout = 105 * time.Millisecond
					t.Cleanup(func() { sessionUsageWaitTimeout = previous })
				}
				original, _ := newRemoteUsageHandler(t, remoteUsageSpec{canonicalID: "codex:remote-session"})
				statuses, syncs := 0, 0
				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/v1/sync/status":
						statuses++
						if statuses == 1 {
							writeJSONResponse(w, `{"startup_pending":true}`)
						} else {
							writeJSONResponse(w, `{}`)
						}
						return
					case "/api/v1/sessions/codex:remote-session":
						if tc.missing && (statuses < 2 || tc.missingForever) {
							http.NotFound(w, r)
							return
						}
					case "/api/v1/sessions/sync":
						syncs++
					}
					original.ServeHTTP(w, r)
				})
				// Serve requests in memory so virtual time advances only between polls,
				// never while the operating system is scheduling a socket response.
				previousTransport := http.DefaultTransport
				http.DefaultTransport = sessionUsageHandlerTransport{handler}
				t.Cleanup(func() { http.DefaultTransport = previousTransport })
				started := time.Now()
				out, code, err := httpSessionUsageData(t.Context(), "http://usage.test", "", sessionUsageQuery{SessionID: "codex:remote-session", Wait: true})
				require.NoError(t, err)
				if tc.missingForever {
					assert.Equal(t, sessionUsageWaitTimeout, time.Since(started))
					assert.Nil(t, out)
					assert.Equal(t, tokenUseExitNotFound, code)
					assert.Zero(t, syncs)
					return
				}
				require.NotNil(t, out)
				assert.Equal(t, tokenUseExitOK, code)
				assert.Equal(t, 42, out.TotalOutputTokens)
				assert.False(t, out.RefreshIncomplete)
				assert.Equal(t, tc.wantSyncs, syncs)
			})
		})
	}
}

func TestSessionUsageWaitRefreshRetry(t *testing.T) {
	shortenSessionUsagePoll(t)
	for _, tc := range []struct {
		name, conflict     string
		always, incomplete bool
		minSyncs, maxSyncs int
	}{
		{name: "refusal clears", conflict: `{"code":"session_refresh_not_started","error":"busy"}`, minSyncs: 2, maxSyncs: 2},
		{name: "other conflict", conflict: `{"error":"busy"}`, incomplete: true, minSyncs: 1, maxSyncs: 1},
		{name: "refusal persists", conflict: `{"code":"session_refresh_not_started","error":"busy"}`, always: true, incomplete: true, minSyncs: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.always {
				previous := sessionUsageWaitTimeout
				sessionUsageWaitTimeout = 100 * time.Millisecond
				t.Cleanup(func() { sessionUsageWaitTimeout = previous })
			}
			ts, _ := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "remote-session"})
			original := ts.Config.Handler
			syncs := 0
			ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/sync/status":
					writeJSONResponse(w, `{}`)
					return
				case "/api/v1/sessions/sync":
					syncs++
					if syncs == 1 || tc.always {
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(tc.conflict))
						return
					}
				}
				original.ServeHTTP(w, r)
			})
			out, code, err := httpSessionUsageData(t.Context(), ts.URL, "", sessionUsageQuery{SessionID: "remote-session", Wait: true})
			require.NoError(t, err)
			require.NotNil(t, out)
			assert.Equal(t, tokenUseExitOK, code)
			assert.Equal(t, 42, out.TotalOutputTokens)
			assert.Equal(t, tc.incomplete, out.RefreshIncomplete)
			assert.GreaterOrEqual(t, syncs, tc.minSyncs)
			if tc.maxSyncs > 0 {
				assert.LessOrEqual(t, syncs, tc.maxSyncs)
			}
		})
	}
}

func TestSessionUsageWaitUpgradeProgress(t *testing.T) {
	shortenSessionUsagePoll(t)
	for _, tc := range []struct {
		name             string
		progress, cancel bool
	}{
		{name: "progress completes", progress: true},
		{name: "no progress"},
		{name: "canceled", progress: true, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				previous := sessionUsageWaitTimeout
				sessionUsageWaitTimeout = 105 * time.Millisecond
				t.Cleanup(func() { sessionUsageWaitTimeout = previous })
				original, _ := newRemoteUsageHandler(t, remoteUsageSpec{canonicalID: "remote-session"})
				started := time.Now()
				handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/api/v1/sync/status" {
						elapsed := time.Since(started)
						if tc.progress && elapsed >= 250*time.Millisecond {
							writeJSONResponse(w, `{}`)
						} else {
							updated := started
							if tc.progress {
								updated = time.Now()
							}
							writeJSONResponse(w, fmt.Sprintf(`{"upgrade_pending":true,"progress":{"phase":"syncing","updated_at":%q}}`, updated.Format(time.RFC3339Nano)))
						}
						return
					}
					original.ServeHTTP(w, r)
				})
				previousTransport := http.DefaultTransport
				http.DefaultTransport = sessionUsageHandlerTransport{handler}
				t.Cleanup(func() { http.DefaultTransport = previousTransport })
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.cancel {
					time.AfterFunc(150*time.Millisecond, cancel)
				}
				out, _, err := httpSessionUsageData(ctx, "http://usage.test", "", sessionUsageQuery{SessionID: "remote-session", Wait: true, NoSync: true})
				if tc.cancel {
					require.ErrorIs(t, err, context.Canceled)
					assert.Nil(t, out)
					return
				}
				require.NoError(t, err)
				require.NotNil(t, out)
				assert.Equal(t, !tc.progress, out.WaitIncomplete)
				if tc.progress {
					assert.GreaterOrEqual(t, time.Since(started), 250*time.Millisecond)
				} else {
					assert.Equal(t, sessionUsageWaitTimeout, time.Since(started))
				}
			})
		})
	}
}

func TestSessionUsageWaitPendingFallback(t *testing.T) {
	originalTimeout := sessionUsageWaitTimeout
	sessionUsageWaitTimeout = 100 * time.Millisecond
	t.Cleanup(func() { sessionUsageWaitTimeout = originalTimeout })
	for _, tc := range []struct {
		name, status string
		missing      bool
	}{
		{name: "stale saved", status: `{"archive_stale":true}`},
		{name: "stale missing", status: `{"archive_stale":true}`, missing: true},
		{name: "upgrade pending saved", status: `{"upgrade_pending":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, _ := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "remote-session"})
			original := ts.Config.Handler
			ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/sync/status" {
					writeJSONResponse(w, tc.status)
					return
				}
				if tc.missing && r.URL.Path == "/api/v1/session-ids/resolve" {
					writeJSONResponse(w, `{"ids":[],"raw_suffix":true,"trashed":false}`)
					return
				}
				original.ServeHTTP(w, r)
			})
			out, code, err := httpSessionUsageData(t.Context(), ts.URL, "", sessionUsageQuery{SessionID: "remote-session", Wait: true})
			if tc.missing {
				require.ErrorContains(t, err, "waiting for session usage")
				assert.Nil(t, out)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, out)
			assert.Equal(t, tokenUseExitOK, code)
			assert.Equal(t, 42, out.TotalOutputTokens)
			assert.True(t, out.RefreshIncomplete)
		})
	}
}

func TestSessionUsageWaitMissingAfterStatusChanges(t *testing.T) {
	shortenSessionUsagePoll(t)
	previous := sessionUsageWaitTimeout
	sessionUsageWaitTimeout = 100 * time.Millisecond
	t.Cleanup(func() { sessionUsageWaitTimeout = previous })
	for _, statusFailure := range []bool{false, true} {
		t.Run(fmt.Sprintf("statusFailure=%v", statusFailure), func(t *testing.T) {
			ts, _ := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "unused"})
			original := ts.Config.Handler
			statuses := 0
			ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/sync/status" {
					statuses++
					if statuses == 1 {
						writeJSONResponse(w, `{}`)
					} else if statusFailure {
						http.Error(w, "unavailable", http.StatusServiceUnavailable)
					} else {
						writeJSONResponse(w, `{"sync_pending":true}`)
					}
					return
				}
				original.ServeHTTP(w, r)
			})
			out, code, err := httpSessionUsageData(t.Context(), ts.URL, "", sessionUsageQuery{SessionID: "codex:absent", Wait: true, NoSync: true})
			require.ErrorContains(t, err, "waiting for session usage")
			assert.Equal(t, tokenUseExitErr, code)
			assert.Nil(t, out)
		})
	}
}

func TestSessionUsageWaitMissingLookupTimesOut(t *testing.T) {
	shortenSessionUsagePoll(t)
	previous := sessionUsageWaitTimeout
	sessionUsageWaitTimeout = 100 * time.Millisecond
	t.Cleanup(func() { sessionUsageWaitTimeout = previous })
	ts, _ := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "unused"})
	original := ts.Config.Handler
	lookups := 0
	ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sync/status":
			writeJSONResponse(w, `{}`)
			return
		case "/api/v1/sessions/codex:absent":
			lookups++
			if lookups > 2 {
				<-r.Context().Done()
				return
			}
			http.NotFound(w, r)
			return
		}
		original.ServeHTTP(w, r)
	})
	out, code, err := httpSessionUsageData(t.Context(), ts.URL, "", sessionUsageQuery{SessionID: "codex:absent", Wait: true, NoSync: true})
	require.ErrorContains(t, err, "waiting for session usage")
	assert.Equal(t, tokenUseExitErr, code)
	assert.Nil(t, out)
}

func TestSessionUsageWaitRetriesTransientErrors(t *testing.T) {
	shortenSessionUsagePoll(t)
	for _, failure := range []string{"initial lookup", "later lookup", "status"} {
		t.Run(failure, func(t *testing.T) {
			ts, _ := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "codex:remote-session"})
			original := ts.Config.Handler
			lookups, statuses := 0, 0
			ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/sync/status" {
					statuses++
					if failure == "status" && statuses == 1 {
						http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
						return
					}
					writeJSONResponse(w, `{}`)
					return
				}
				if r.URL.Path == "/api/v1/sessions/codex:remote-session" {
					lookups++
					if failure == "later lookup" && lookups == 1 {
						http.NotFound(w, r)
						return
					}
					if (failure == "initial lookup" && lookups == 1) || (failure == "later lookup" && lookups == 2) {
						http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
						return
					}
				}
				original.ServeHTTP(w, r)
			})
			out, code, err := httpSessionUsageData(t.Context(), ts.URL, "", sessionUsageQuery{SessionID: "codex:remote-session", Wait: true, NoSync: true})
			require.NoError(t, err)
			require.NotNil(t, out)
			assert.Equal(t, tokenUseExitOK, code)
			assert.Equal(t, 42, out.TotalOutputTokens)
			assert.False(t, out.WaitIncomplete)
		})
	}
}

func TestSessionUsageWaitKnownOwnOnlyStartsDeferredIngestion(t *testing.T) {
	shortenSessionUsagePoll(t)
	previous := sessionUsageWaitTimeout
	sessionUsageWaitTimeout = 100 * time.Millisecond
	t.Cleanup(func() { sessionUsageWaitTimeout = previous })
	ts, _ := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "codex:known"})
	original := ts.Config.Handler
	started := make(chan struct{})
	refreshes := 0
	ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sync/status":
			select {
			case <-started:
				writeJSONResponse(w, `{}`)
			default:
				writeJSONResponse(w, `{"startup_pending":true}`)
			}
			return
		case "/api/v1/sync":
			close(started)
			writeJSONResponse(w, `{}`)
			return
		case "/api/v1/sessions/sync":
			refreshes++
		}
		original.ServeHTTP(w, r)
	})
	out, _, err := httpSessionUsageData(t.Context(), ts.URL, "", sessionUsageQuery{SessionID: "codex:known", Wait: true, OwnOnly: true})
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.False(t, out.WaitIncomplete)
	assert.Equal(t, 42, out.TotalOutputTokens)
	assert.Zero(t, refreshes)
}

func TestSessionUsageWaitArchiveOnly(t *testing.T) {
	shortenSessionUsagePoll(t)
	for _, tc := range []struct {
		name            string
		ownOnly, noSync bool
	}{
		{name: "combined"}, {name: "own only", ownOnly: true}, {name: "no sync", noSync: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts, requests := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "remote-session"})
			original := ts.Config.Handler
			statuses, syncs := 0, 0
			ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/sync/status":
					statuses++
					if statuses == 1 {
						writeJSONResponse(w, `{"sync_pending":true}`)
					} else {
						writeJSONResponse(w, `{}`)
					}
					return
				case "/api/v1/session-ids/resolve":
					if statuses < 2 {
						writeJSONResponse(w, `{"ids":[],"raw_suffix":true,"trashed":false}`)
						return
					}
				case "/api/v1/sessions/sync", "/api/v1/sync":
					syncs++
				}
				original.ServeHTTP(w, r)
			})
			out, code, err := httpSessionUsageData(t.Context(), ts.URL, "", sessionUsageQuery{SessionID: "remote-session", Wait: true, OwnOnly: tc.ownOnly, NoSync: tc.noSync})
			require.NoError(t, err)
			require.NotNil(t, out)
			assert.Equal(t, tokenUseExitOK, code)
			assert.Equal(t, 42, out.TotalOutputTokens)
			assert.GreaterOrEqual(t, statuses, 2)
			if tc.ownOnly || tc.noSync {
				assert.Zero(t, syncs)
			} else {
				assert.Equal(t, 1, syncs)
			}
			if tc.ownOnly {
				assert.NotContains(t, requests.UsageQuery, "subagents=true")
			}
		})
	}
}

func TestSessionUsageWaitRemoteCapability(t *testing.T) {
	shortenSessionUsagePoll(t)
	for _, tc := range []struct {
		name                       string
		version                    int
		ownOnly, noSync, supported bool
	}{
		{name: "old combined", version: 15},
		{name: "future combined", version: server.APIVersion + 1},
		{name: "API 15 own only", version: 15, ownOnly: true, supported: true},
		{name: "API 14 own only", version: 14, ownOnly: true},
		{name: "API 15 no sync", version: 15, noSync: true, supported: true},
		{name: "API 14 no sync", version: 14, noSync: true},
		{name: "supported own only", version: server.UsageWaitAPIVersion, ownOnly: true, supported: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newAgentDataDir(t)
			ts, requests := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "remote-session", apiVersion: tc.version})
			original := ts.Config.Handler
			statuses := 0
			ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/sync/status" {
					statuses++
					if statuses == 1 {
						writeJSONResponse(w, `{"sync_pending":true}`)
					} else {
						writeJSONResponse(w, `{}`)
					}
					return
				}
				original.ServeHTTP(w, r)
			})
			args := []string{"session", "usage", "remote-session", "--server", ts.URL, "--wait"}
			if tc.ownOnly {
				args = append(args, "--own-only")
			}
			if tc.noSync {
				args = append(args, "--no-sync")
			}
			cmd := sessionUsageCommand(t, args...)
			out, _, err := sessionUsageDataForCommand(cmd, "remote-session")
			if !tc.supported {
				if tc.version > server.APIVersion {
					require.ErrorContains(t, err, "newer than this client supports")
				} else {
					require.ErrorContains(t, err, "does not support --wait")
				}
				assert.Nil(t, out)
				assert.Equal(t, []string{"/api/v1/version"}, requests.RequestPath)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, out)
			assert.Equal(t, 42, out.TotalOutputTokens)
		})
	}
}

func TestSessionUsageWaitReusesVersion(t *testing.T) {
	shortenSessionUsagePoll(t)
	for _, explicit := range []bool{true, false} {
		t.Run(fmt.Sprintf("explicit=%t", explicit), func(t *testing.T) {
			dataDir := newAgentDataDir(t)
			ts, requests := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "codex:abc"})
			original := ts.Config.Handler
			statuses := 0
			ping := daemon.NewPingHandler(daemon.PingHandlerOptions{Service: daemonService, Version: "test"})
			ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/ping" {
					ping.ServeHTTP(w, r)
					return
				}
				if r.URL.Path == "/api/v1/machines" {
					writeJSONResponse(w, `{"machines":[],"machine_labels":{},"machine_aliases":{}}`)
					return
				}
				if r.URL.Path == "/api/v1/sync/status" {
					statuses++
					writeJSONResponse(w, `{}`)
					return
				}
				if r.URL.Path == "/api/v1/session-ids/resolve" && statuses < 2 {
					requests.RequestPath = append(requests.RequestPath, r.URL.Path)
					writeJSONResponse(w, `{"ids":[],"raw_suffix":true,"trashed":false}`)
					return
				}
				original.ServeHTTP(w, r)
			})
			args := []string{"session", "usage", "abc", "--wait", "--no-sync"}
			if explicit {
				args = append(args, "--server", ts.URL)
			} else {
				registerSyncRouteTestRuntime(t, dataDir, ts.URL)
			}
			cmd := sessionUsageCommand(t, args...)
			out, _, err := sessionUsageDataForCommand(cmd, "abc")
			require.NoError(t, err)
			require.NotNil(t, out)
			assert.Equal(t, "codex:abc", out.SessionID)
			var versions, resolves int
			for _, path := range requests.RequestPath {
				if path == "/api/v1/version" {
					versions++
				}
				if path == "/api/v1/session-ids/resolve" {
					resolves++
				}
			}
			if explicit {
				assert.Equal(t, 1, versions)
			} else {
				assert.Zero(t, versions)
			}
			assert.Greater(t, resolves, 1)
		})
	}
}

func TestSessionUsageWaitStartsDeferredIngestion(t *testing.T) {
	shortenSessionUsagePoll(t)
	for _, tc := range []struct {
		name            string
		ownOnly, noSync bool
	}{
		{name: "combined"}, {name: "own only", ownOnly: true}, {name: "no sync", noSync: true}, {name: "own only no sync", ownOnly: true, noSync: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.noSync {
				previous := sessionUsageWaitTimeout
				sessionUsageWaitTimeout = 100 * time.Millisecond
				t.Cleanup(func() { sessionUsageWaitTimeout = previous })
			}
			cfg := testConfigWithClaudeFixture(t)
			transcript := testjsonl.NewSessionBuilder().AddClaudeUser("2026-01-01T00:00:00Z", "hello").AddClaudeAssistantUsage("2026-01-01T00:00:01Z", "answer", testjsonl.ClaudeAssistantUsage{MessageID: "m1", RequestID: "r1", Model: "claude-test", OutputTokens: 12}).String()
			require.NoError(t, os.WriteFile(filepath.Join(cfg.AgentDirs[parser.AgentClaude][0], "-home-proj0", "session0.jsonl"), []byte(transcript), 0o600))
			cfg.Host = "127.0.0.1"
			database := dbtest.OpenTestDBAt(t, cfg.DBPath)
			if tc.ownOnly && !tc.noSync {
				parent := "session0"
				require.NoError(t, database.UpsertSession(t.Context(), db.Session{
					ID: "agent-child", Project: "proj0", Machine: cfg.InstallationID, Agent: "claude",
					ParentSessionID: &parent, RelationshipType: "subagent", TotalOutputTokens: 24, HasTotalOutputTokens: true,
				}))
			}
			engine := agentsync.NewEngine(t.Context(), database, agentsync.EngineConfig{
				AgentDirs: cfg.AgentDirs, Machine: cfg.InstallationID, DeferStartupMaintenance: true,
			})
			t.Cleanup(engine.Close)
			ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
			require.NoError(t, err)
			cfg.Port = ln.Addr().(*net.TCPAddr).Port
			srv := server.New(cfg, database, engine)
			starts, refreshes := 0, 0
			ts := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/sync" {
					starts++
					assert.Equal(t, "true", r.URL.Query().Get("startup_only"))
				}
				if r.URL.Path == "/api/v1/sessions/sync" {
					refreshes++
				}
				srv.Handler().ServeHTTP(w, r)
			}))
			ts.Listener = ln
			ts.Start()
			t.Cleanup(ts.Close)
			out, _, err := httpSessionUsageData(t.Context(), ts.URL, "", sessionUsageQuery{SessionID: "session0", Wait: true, OwnOnly: tc.ownOnly, NoSync: tc.noSync})
			if tc.noSync {
				require.ErrorContains(t, err, "waiting for session usage")
				assert.Nil(t, out)
				assert.Zero(t, starts)
				assert.Zero(t, refreshes)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, out)
			assert.Equal(t, "session0", out.SessionID)
			assert.Equal(t, 12, out.TotalOutputTokens)
			assert.Equal(t, 1, starts)
			if tc.ownOnly {
				assert.Zero(t, refreshes)
			}
			assert.True(t, engine.StartupReconciled())
		})
	}
}

func TestSessionUsageWaitCancellation(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing=%v", missing), func(t *testing.T) {
			ts, _ := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "remote-session"})
			original := ts.Config.Handler
			statusSeen := make(chan struct{})
			var statusOnce sync.Once
			ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if missing && r.URL.Path == "/api/v1/session-ids/resolve" {
					writeJSONResponse(w, `{"ids":[],"raw_suffix":true,"trashed":false}`)
					return
				}
				if r.URL.Path == "/api/v1/sync/status" {
					statusOnce.Do(func() { close(statusSeen) })
					writeJSONResponse(w, `{"archive_stale":true}`)
					return
				}
				original.ServeHTTP(w, r)
			})
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				_, _, err := httpSessionUsageData(ctx, ts.URL, "", sessionUsageQuery{SessionID: "remote-session", Wait: true})
				done <- err
			}()
			<-statusSeen
			cancel()
			assert.ErrorIs(t, <-done, context.Canceled)
		})
	}
}

func TestSessionUsageArchiveOnlyWaitIncomplete(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		ownOnly, noSync, statusError bool
	}{
		{name: "own only pending", ownOnly: true},
		{name: "no sync pending", noSync: true},
		{name: "own only status error", ownOnly: true, statusError: true},
		{name: "no sync status error", noSync: true, statusError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stderr := captureStderr(t, func() {
				synctest.Test(t, func(t *testing.T) {
					previous := sessionUsageWaitTimeout
					sessionUsageWaitTimeout = 100 * time.Millisecond
					t.Cleanup(func() { sessionUsageWaitTimeout = previous })
					original, _ := newRemoteUsageHandler(t, remoteUsageSpec{canonicalID: "remote-session"})
					handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.URL.Path == "/api/v1/sync/status" {
							if tc.statusError {
								http.Error(w, "unavailable", http.StatusServiceUnavailable)
							} else {
								writeJSONResponse(w, `{"archive_stale":true}`)
							}
							return
						}
						original.ServeHTTP(w, r)
					})
					// Serve requests in memory so the virtual deadline cannot expire
					// while the operating system is scheduling the session lookup.
					previousTransport := http.DefaultTransport
					http.DefaultTransport = sessionUsageHandlerTransport{handler}
					t.Cleanup(func() { http.DefaultTransport = previousTransport })
					started := time.Now()
					out, code, err := httpSessionUsageData(t.Context(), "http://usage.test", "", sessionUsageQuery{SessionID: "remote-session", Wait: true, OwnOnly: tc.ownOnly, NoSync: tc.noSync})
					assert.Equal(t, sessionUsageWaitTimeout, time.Since(started))
					require.NoError(t, err)
					require.NotNil(t, out)
					assert.Equal(t, tokenUseExitOK, code)
					assert.Equal(t, 42, out.TotalOutputTokens)
					assert.True(t, out.WaitIncomplete)
					assert.False(t, out.RefreshIncomplete)
					data, err := json.Marshal(out)
					require.NoError(t, err)
					assert.Contains(t, string(data), `"wait_incomplete":true`)
					var human strings.Builder
					require.NoError(t, renderSessionUsageHuman(&human, out))
					assert.NotContains(t, human.String(), "Waiting for ingestion did not finish")
				})
			})
			assert.Contains(t, stderr, "waiting for ingestion did not finish")
			assert.Contains(t, stderr, "saved totals may be out of date")
		})
	}
}

func TestSessionUsageWaitDoesNotResolveKnownIDTwiceWhenClear(t *testing.T) {
	ts, requests := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "remote-session"})
	original := ts.Config.Handler
	ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/sync/status" {
			writeJSONResponse(w, `{}`)
			return
		}
		original.ServeHTTP(w, r)
	})
	out, _, err := httpSessionUsageData(t.Context(), ts.URL, "", sessionUsageQuery{SessionID: "remote-session", Wait: true})
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, 42, out.TotalOutputTokens)
	resolveRequests := 0
	for _, path := range requests.RequestPath {
		if path == "/api/v1/session-ids/resolve" {
			resolveRequests++
		}
	}
	assert.Equal(t, 1, resolveRequests)
}

func TestSessionUsageWaitKnownSessionRefreshesDuringCatchup(t *testing.T) {
	ts, reqs := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "remote-session"})
	original := ts.Config.Handler
	ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/sync/status" {
			writeJSONResponse(w, `{"sync_pending":true}`)
			return
		}
		original.ServeHTTP(w, r)
	})
	out, code, err := httpSessionUsageData(t.Context(), ts.URL, "", sessionUsageQuery{SessionID: "remote-session", Wait: true})
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, tokenUseExitOK, code)
	assert.Equal(t, 42, out.TotalOutputTokens)
	assert.False(t, out.RefreshIncomplete)
	assert.Equal(t, "remote-session", reqs.SyncInput.ID)
	assert.Equal(t, 1, strings.Count(strings.Join(reqs.RequestPath, ","), "/api/v1/sessions/sync"))
}

func TestSessionUsageWaitContinuesAfterStartupFailure(t *testing.T) {
	shortenSessionUsagePoll(t)
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing=%v", missing), func(t *testing.T) {
			ts, reqs := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "remote-session"})
			original := ts.Config.Handler
			startupFailed := make(chan struct{})
			starts := 0
			ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/sync/status":
					// Keep startup pending until the failed request reaches the server.
					// Clearing it on a poll count can cancel that request before it arrives.
					select {
					case <-startupFailed:
						writeJSONResponse(w, `{}`)
					default:
						writeJSONResponse(w, `{"startup_pending":true}`)
					}
					return
				case "/api/v1/sync":
					starts++
					http.Error(w, "startup failed", http.StatusServiceUnavailable)
					close(startupFailed)
					return
				case "/api/v1/session-ids/resolve":
					if missing {
						select {
						case <-startupFailed:
						default:
							writeJSONResponse(w, `{"ids":[],"raw_suffix":true,"trashed":false}`)
							return
						}
					}
				}
				original.ServeHTTP(w, r)
			})
			out, code, err := httpSessionUsageData(t.Context(), ts.URL, "", sessionUsageQuery{SessionID: "remote-session", Wait: true})
			require.NoError(t, err)
			require.NotNil(t, out)
			assert.Equal(t, tokenUseExitOK, code)
			assert.Equal(t, 42, out.TotalOutputTokens)
			assert.False(t, out.RefreshIncomplete)
			assert.Equal(t, 1, starts)
			assert.Equal(t, "remote-session", reqs.SyncInput.ID)
		})
	}
}

func TestSessionUsageWaitStartupFailureAtDeadline(t *testing.T) {
	previous := sessionUsageWaitTimeout
	sessionUsageWaitTimeout = 100 * time.Millisecond
	t.Cleanup(func() { sessionUsageWaitTimeout = previous })
	for _, missing := range []bool{false, true} {
		t.Run(fmt.Sprintf("missing=%v", missing), func(t *testing.T) {
			ts, _ := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "remote-session"})
			original := ts.Config.Handler
			starts := 0
			ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/sync/status":
					writeJSONResponse(w, `{"startup_pending":true}`)
					return
				case "/api/v1/sync":
					starts++
					http.Error(w, "startup failed", http.StatusServiceUnavailable)
					return
				case "/api/v1/session-ids/resolve":
					if missing {
						writeJSONResponse(w, `{"ids":[],"raw_suffix":true,"trashed":false}`)
						return
					}
				}
				original.ServeHTTP(w, r)
			})
			stderr := captureStderr(t, func() {
				out, code, err := httpSessionUsageData(t.Context(), ts.URL, "", sessionUsageQuery{SessionID: "remote-session", Wait: true})
				if missing {
					require.ErrorContains(t, err, "startup failed")
					require.ErrorContains(t, err, "then retry")
					assert.Nil(t, out)
					return
				}
				require.NoError(t, err)
				require.NotNil(t, out)
				assert.Equal(t, tokenUseExitOK, code)
				assert.Equal(t, 42, out.TotalOutputTokens)
				assert.True(t, out.RefreshIncomplete)
			})
			if !missing {
				assert.Contains(t, stderr, "startup failed")
			}
			assert.Equal(t, 1, starts)
		})
	}
}

func TestSessionUsageWaitProceedsWhenStartupCompletesDuringDrain(t *testing.T) {
	shortenSessionUsagePoll(t)
	ts, _ := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "remote-session"})
	original := ts.Config.Handler
	started := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sync/status":
			select {
			case <-started:
				writeJSONResponse(w, `{"sync_pending":true}`)
			default:
				writeJSONResponse(w, `{"startup_pending":true}`)
			}
			return
		case "/api/v1/sync":
			_, _ = io.Copy(io.Discard, r.Body)
			close(started)
			select {
			case <-r.Context().Done():
				close(canceled)
			case <-release:
			}
			return
		}
		original.ServeHTTP(w, r)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	out, code, err := httpSessionUsageData(ctx, ts.URL, "", sessionUsageQuery{SessionID: "remote-session", Wait: true})
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, tokenUseExitOK, code)
	assert.Equal(t, 42, out.TotalOutputTokens)
	assert.False(t, out.RefreshIncomplete)
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "server did not observe startup request cancellation")
	}
}

func TestSessionUsageWaitCapsStartedRefresh(t *testing.T) {
	previous := sessionUsageWaitTimeout
	sessionUsageWaitTimeout = 100 * time.Millisecond
	t.Cleanup(func() { sessionUsageWaitTimeout = previous })
	ts, _ := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "remote-session"})
	original := ts.Config.Handler
	canceled := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	ts.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sync/status":
			writeJSONResponse(w, `{}`)
			return
		case "/api/v1/sessions/sync":
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case <-r.Context().Done():
				close(canceled)
			case <-release:
			}
			return
		}
		original.ServeHTTP(w, r)
	})
	out, code, err := httpSessionUsageData(t.Context(), ts.URL, "", sessionUsageQuery{SessionID: "remote-session", Wait: true})
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, tokenUseExitOK, code)
	assert.Equal(t, 42, out.TotalOutputTokens)
	assert.True(t, out.RefreshIncomplete)
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "server did not observe refresh cancellation")
	}
}

func TestSessionSyncLocalRelativePath(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("session.jsonl", []byte("{}"), 0o644))
	want, err := filepath.Abs("session.jsonl")
	require.NoError(t, err)
	assert.Equal(t, want, classifySyncArg("./session.jsonl").Path)
}

func TestSessionSyncLocalSymlinkParent(t *testing.T) {
	if os.PathSeparator == '\\' {
		t.Skip("Windows normalizes parent steps before following symlinks")
	}
	t.Chdir(t.TempDir())
	require.NoError(t, os.MkdirAll("target/child", 0o755))
	require.NoError(t, os.Symlink("target/child", "link"))
	require.NoError(t, os.WriteFile("target/session.jsonl", []byte("{}"), 0o644))
	target, err := filepath.Abs("target/session.jsonl")
	require.NoError(t, err)
	want, err := filepath.EvalSymlinks(target)
	require.NoError(t, err)
	assert.Equal(t, want, classifySyncArg("link/../session.jsonl").Path)
}
