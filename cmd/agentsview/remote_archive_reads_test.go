package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/export"
)

// The command boundary owns endpoint, filter and credential handoff. Lower-layer
// report tests cover aggregation and formatting against seeded archives.
func TestRemoteArchiveCommandsReadOnlyServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture relies on POSIX permission bits Windows does not enforce")
	}
	localDir := t.TempDir()
	isolateAgentHomes(t, localDir)
	t.Setenv("HOME", localDir)
	t.Setenv("AGENTSVIEW_DATA_DIR", localDir)
	t.Setenv("TZ", "UTC")
	today := time.Now().UTC().Format(time.DateOnly)
	for _, tc := range []struct {
		name, path, query, body string
		args                    []string
		probe                   bool
	}{
		{"daily", "/api/v1/usage/summary/stream", "from=2026-06-01&to=2026-06-02&timezone=UTC&agent=codex&no_default_range=true&breakdowns=false&session_counts=true&include_one_shot=true&include_automated=true", "event: done\ndata: {\"daily\":[],\"totals\":{}}\n\n", []string{"usage", "daily", "--format", "json", "--since", "2026-06-01", "--until", "2026-06-02", "--timezone", "UTC", "--agent", "codex", "--no-sync"}, false},
		{"statusline", "/api/v1/usage/summary", "from=" + today + "&to=" + today + "&timezone=UTC&agent=claude&no_default_range=true&breakdowns=false&session_counts=false&include_one_shot=true&include_automated=true", `{"daily":[],"totals":{}}`, []string{"usage", "statusline", "--format", "json", "--agent", "claude", "--no-sync"}, false},
		{"activity", "/api/v1/activity/report", "date=2026-06-01&timezone=UTC&agent=codex&project=demo&preset=day&bucket=1h", `{}`, []string{"activity", "report", "--format", "json", "--date", "2026-06-01", "--timezone", "UTC", "--agent", "codex", "--project", "demo", "--preset", "day", "--bucket", "1h", "--no-sync"}, false},
		{"projects", "/api/v1/projects", "include_one_shot=true&include_automated=true", `{"projects":[]}`, []string{"projects", "--format", "json"}, false},
		{"health", "/api/v1/sessions", "limit=7&include_one_shot=true&include_automated=true", `{"sessions":[]}`, []string{"health", "--format", "json", "--limit", "7"}, false},
		{"stats", "/api/v1/session-stats", "since=2026-06-01&until=2026-06-02&agent=codex&timezone=UTC&include_project=demo&include_one_shot=false&include_automated=false&include_git_outcomes=false&include_github_outcomes=false&outcomes_only=false", `{}`, []string{"stats", "--format", "json", "--since", "2026-06-01", "--until", "2026-06-02", "--agent", "codex", "--timezone", "UTC", "--include-project", "demo"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantQuery, err := url.ParseQuery(tc.query)
			require.NoError(t, err)
			var paths []string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "Bearer hub-token", r.Header.Get("Authorization"))
				w.Header().Set("Content-Type", "application/json")
				if tc.probe && r.URL.Path == "/api/v1/version" {
					assert.Empty(t, r.URL.RawQuery)
					fmt.Fprint(w, `{"api_version":4,"read_only":true,"session_stats_available":true}`)
					return
				}
				assert.Equal(t, tc.path, r.URL.Path)
				assert.Equal(t, wantQuery, r.URL.Query())
				if tc.name == "daily" {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				fmt.Fprint(w, tc.body)
			}))
			defer ts.Close()
			tokenPath := filepath.Join(localDir, "hub-token")
			require.NoError(t, os.WriteFile(tokenPath, []byte("hub-token\n"), 0o600))
			// This misplaced local vector option is rejected by full config loading.
			require.NoError(t, os.WriteFile(filepath.Join(localDir, "config.toml"), []byte("auth_token='wrong-local-token'\n[remote]\nurl='"+ts.URL+"'\ntoken_file='"+tokenPath+"'\n[vector.embeddings]\nmax_batch_tokens=123\n"), 0o600))
			stdout, stderr, err := runScopedConfigCLI(t, nil, tc.args...)
			require.NoError(t, err, stderr)
			assert.NotEmpty(t, stdout)
			ts.Close()
			wantPaths := []string{tc.path}
			if tc.probe {
				wantPaths = append([]string{"/api/v1/version"}, wantPaths...)
			}
			assert.Equal(t, wantPaths, paths)
			assert.NoFileExists(t, filepath.Join(localDir, "sessions.db"))
		})
	}
}

func TestRemoteStatsCapabilityRefusesFallback(t *testing.T) {
	t.Setenv("AGENTSVIEW_DATA_DIR", t.TempDir())
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/version", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"api_version":4,"read_only":true,"session_stats_available":false}`))
	}))
	t.Cleanup(ts.Close)
	_, stderr, err := runScopedConfigCLI(t, []string{"AGENTSVIEW_REMOTE_URL=" + ts.URL}, "stats", "--format", "json")
	require.Error(t, err)
	assert.Contains(t, stderr, "not available from this server")
	assert.Contains(t, stderr, "--local")
}

func TestRemoteLocalOnlyNoticePreservesOutput(t *testing.T) {
	seedScopedConfigArchive(t)
	isolateAgentHomes(t, t.TempDir())
	database, err := db.Open(t.Context(), filepath.Join(os.Getenv("AGENTSVIEW_DATA_DIR"), "sessions.db"))
	require.NoError(t, err)
	seedUsageDailyExportMetadataFixture(t, database, fallbackPricedModel(t))
	require.NoError(t, database.Close())
	for _, args := range [][]string{{"export", "sessions", "--format", "json"}, {"token-use", "usage-meta-fallback-cost"}} {
		t.Run(args[0], func(t *testing.T) {
			stdout, _, err := runScopedConfigCLI(t, nil, args...)
			require.NoError(t, err)
			remote, stderr, err := runScopedConfigCLI(t, []string{"AGENTSVIEW_REMOTE_URL=https://hub.example", "AGENTSVIEW_REMOTE_TOKEN_FILE=" + filepath.Join(t.TempDir(), "missing")}, args...)
			require.NoError(t, err, stderr)
			assert.Equal(t, stdout, remote)
			assert.Contains(t, stderr, "local archive")
		})
	}
}

func isolateAgentHomes(t *testing.T, dir string) {
	t.Helper()
	for _, key := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR"} {
		t.Setenv(key, dir)
	}
}

func TestRemoteReportTargetPrecedence(t *testing.T) {
	seedScopedConfigArchive(t)
	isolateAgentHomes(t, t.TempDir())
	// HTTP handlers run concurrently with the command under test, so each
	// command's request count must be read atomically after it returns.
	var requests atomic.Int64
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal(t, "/api/v1/usage/summary", r.URL.Path)
		fmt.Fprint(w, `{"daily":[],"totals":{"inputTokens":37}}`)
	}))
	t.Cleanup(hub.Close)
	env := []string{"AGENTSVIEW_REMOTE_URL=" + hub.URL, "AGENTSVIEW_REMOTE_TOKEN_FILE=" + filepath.Join(t.TempDir(), "missing")}
	const bypassed = "note: this command reads the local archive; the configured remote is not used"
	_, stderr, err := runScopedConfigCLI(t, env, "usage", "statusline", "--local", "--offline", "--json")
	require.NoError(t, err, stderr)
	assert.Zero(t, requests.Load())
	assert.NotContains(t, stderr, bypassed)
	for _, args := range [][]string{
		{"usage", "statusline", "--offline", "--json"},
		{"usage", "daily", "--offline", "--json"},
		{"activity", "report", "--offline", "--json"},
	} {
		stdout, stderr, err := runScopedConfigCLI(t, env, args...)
		require.NoError(t, err, stderr)
		assert.Zero(t, requests.Load())
		assert.Contains(t, stderr, bypassed, args)
		assert.NotContains(t, stdout, bypassed, args)
	}
	_, stderr, err = runScopedConfigCLI(t, env, "usage", "statusline", "--server", hub.URL, "--offline", "--json")
	require.NoError(t, err, stderr)
	assert.Equal(t, int64(1), requests.Load())
	assert.NotContains(t, stderr, bypassed)
	_, stderr, err = runScopedConfigCLI(t, env, "stats", "--pg")
	require.Error(t, err)
	assert.Contains(t, stderr, "not available from PostgreSQL")
	assert.Equal(t, int64(1), requests.Load())
}

func TestRemoteReportFailureDoesNotFallBack(t *testing.T) {
	isolateDirectCLISources(t)
	dir := newAgentDataDir(t)
	clearSavedRemoteEnv(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "private-response-marker", http.StatusInternalServerError)
	}))
	t.Cleanup(hub.Close)
	t.Setenv("AGENTSVIEW_REMOTE_URL", hub.URL)
	for _, args := range [][]string{{"usage", "daily"}, {"usage", "statusline"}, {"activity", "report"}, {"projects"}, {"health"}, {"stats"}} {
		t.Run(args[len(args)-1], func(t *testing.T) {
			_, stderr, code := runSavedRemoteCLI(t, args...)
			assert.NotZero(t, code)
			assert.Contains(t, stderr, "server error (HTTP 500)")
			assert.Contains(t, stderr, "hub logs")
			assert.NotContains(t, stderr, "private-response-marker")
			assert.NotContains(t, stderr, "/api/v1")
			assert.NoFileExists(t, filepath.Join(dir, "sessions.db"))
		})
	}
}

func TestRemoteStatsUsesHubCredentials(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	t.Setenv("TZ", "UTC")
	isolateAgentHomes(t, dir)
	marker := filepath.Join(dir, "gh-called")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o700))
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/version" {
			fmt.Fprint(w, `{"api_version":4,"session_stats_available":true}`)
			return
		}
		assert.Equal(t, "/api/v1/session-stats", r.URL.Path)
		assert.Equal(t, "UTC", r.URL.Query().Get("timezone"))
		assert.Equal(t, "true", r.URL.Query().Get("include_github_outcomes"))
		assert.NotContains(t, r.URL.RawQuery, "workstation-secret")
		assert.NotContains(t, r.Header.Get("Authorization"), "workstation-secret")
		fmt.Fprint(w, `{}`)
	}))
	t.Cleanup(hub.Close)
	_, stderr, err := runScopedConfigCLI(t, []string{"AGENTSVIEW_REMOTE_URL=" + hub.URL, "AGENTSVIEW_GITHUB_TOKEN=workstation-secret"}, "stats", "--json", "--include-github-outcomes")
	require.NoError(t, err, stderr)
	assert.NoFileExists(t, marker)
	_, stderr, err = runScopedConfigCLI(t, []string{"AGENTSVIEW_REMOTE_URL=" + hub.URL}, "stats", "--json", "--include-github-outcomes")
	require.NoError(t, err, stderr)
	assert.NoFileExists(t, marker)
}

func TestRemoteReportsExplicitPostgres(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	t.Setenv("AGENTSVIEW_REMOTE_URL", "https://hub.example")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", filepath.Join(dir, "missing"))
	t.Setenv("AGENTSVIEW_PG_URL", "postgres://reader@localhost/archive")
	isolateAgentHomes(t, dir)
	database := seedExportSessionsArchiveAt(t, filepath.Join(t.TempDir(), "sessions.db"))
	seedUsageDailyExportMetadataFixture(t, database, fallbackPricedModel(t))
	stub := stubPGReadStore(t, database)
	cmd := newUsageDailyCommand()
	cmd.SetContext(t.Context())
	require.NoError(t, cmd.Flags().Set("pg", "true"))
	backend, cleanup, err := resolveArchiveQueryBackend(t.Context(), archiveQueryPolicy{Command: cmd, Offline: true})
	require.NoError(t, err)
	defer cleanup()
	report, err := backend.DailyUsage(t.Context(), dailyUsageQuery{NoDefaultRange: true})
	require.NoError(t, err)
	assert.Equal(t, 300, report.Totals.InputTokens)
	activity, err := backend.ActivityReport(t.Context(), ActivityReportConfig{Date: "2026-06-01", Timezone: "UTC"})
	require.NoError(t, err)
	assert.NotEmpty(t, activity.BySession)
	projectCmd := newProjectsCommand()
	projectCmd.SetContext(t.Context())
	require.NoError(t, projectCmd.Flags().Set("pg", "true"))
	projects, err := readProjects(projectCmd)
	require.NoError(t, err)
	assert.NotEmpty(t, projects)
	assert.True(t, stub.Opened)
	assert.NoFileExists(t, filepath.Join(dir, "sessions.db"))
}

type reportContextKey struct{}

// TestRemoteReportPostgresSetupUsesReportContext proves a --pg report opens
// its store under the report's context, so the statusline timeout and the
// interrupt handler bound PostgreSQL setup, not only the reads after it.
func TestRemoteReportPostgresSetupUsesReportContext(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	t.Setenv("AGENTSVIEW_PG_URL", "postgres://reader@localhost/archive")
	isolateAgentHomes(t, dir)
	database := seedExportSessionsArchiveAt(t, filepath.Join(t.TempDir(), "sessions.db"))
	orig := openPGReadStore
	t.Cleanup(func() { openPGReadStore = orig })
	opened, setupContext := false, any(nil)
	openPGReadStore = func(ctx context.Context, _ config.Config, _ config.PGConfig) (db.Store, func(), error) {
		opened, setupContext = true, ctx.Value(reportContextKey{})
		return database, func() {}, nil
	}
	cmd := newUsageDailyCommand()
	cmd.SetContext(t.Context())
	require.NoError(t, cmd.Flags().Set("pg", "true"))
	reportCtx := context.WithValue(t.Context(), reportContextKey{}, "report")
	_, cleanup, err := resolveArchiveQueryBackend(reportCtx, archiveQueryPolicy{Command: cmd})
	require.NoError(t, err)
	defer cleanup()
	require.True(t, opened)
	assert.Equal(t, "report", setupContext, "setup runs under the report's context")
}

// A report command takes its target from the same selector as the session
// reads: a token file without --server is refused while a remote is saved,
// even with --offline, an unused credential beside --local stays unread, and
// an explicit --server wins over the saved remote.
func TestRemoteReportSharedSelector(t *testing.T) {
	seedScopedConfigArchive(t)
	isolateAgentHomes(t, t.TempDir())
	saved, savedHits := countingHub(t, nil)
	explicit, explicitHits := countingHub(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/projects", r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"projects":[{"name":"explicit-project","session_count":1}]}`)
	})
	missing := filepath.Join(t.TempDir(), "missing-token")
	env := []string{"AGENTSVIEW_REMOTE_URL=" + saved.URL, "AGENTSVIEW_REMOTE_TOKEN_FILE=" + missing}
	reports := [][]string{
		{"usage", "daily"},
		{"usage", "statusline"},
		{"activity", "report"},
		{"projects"},
		{"health"},
		{"stats"},
	}
	for _, report := range reports {
		args := append(append([]string{}, report...), "--server-token-file", missing)
		variants := [][]string{args}
		if report[0] != "projects" && report[0] != "health" && report[0] != "stats" {
			variants = append(variants, append(append([]string{}, args...), "--offline"))
		}
		for _, args := range variants {
			_, stderr, err := runScopedConfigCLI(t, env, args...)
			require.Error(t, err, args)
			assert.Contains(t, stderr, "--server-token-file requires --server", args)
			assert.NotContains(t, stderr, "reading --server-token-file", args)
		}
	}
	assert.Zero(t, savedHits.Load())
	assert.Zero(t, explicitHits.Load())

	_, stderr, err := runScopedConfigCLI(t, env, "usage", "statusline", "--local", "--server-token-file", missing, "--json")
	require.NoError(t, err, stderr)
	assert.NotContains(t, stderr, "reading --server-token-file")

	stdout, stderr, err := runScopedConfigCLI(t, env, "projects", "--server", explicit.URL, "--json")
	require.NoError(t, err, stderr)
	assert.Contains(t, stdout, "explicit-project")
	assert.Equal(t, int64(1), explicitHits.Load())
	assert.Zero(t, savedHits.Load())
}

// reportStreamHub answers every report request with a progress stream that
// carries hub-chosen text in its progress and error events.
func reportStreamHub(t *testing.T) *httptest.Server {
	t.Helper()
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(r.URL.Path, "/usage/") {
			fmt.Fprint(w, "event: progress\ndata: {\"detail\":\"private-progress-marker\"}\n\n")
		} else {
			fmt.Fprint(w, "event: progress\ndata: {\"phase\":\"private-progress-marker\"}\n\n")
			fmt.Fprint(w, "event: progress\ndata: {\"phase\":\"scanning_activity\",\"rows_processed\":5}\n\n")
		}
		fmt.Fprint(w, "event: error\ndata: {\"error\":\"private-error-marker\"}\n\n")
	}))
	t.Cleanup(hub.Close)
	return hub
}

// A saved hub writes its report stream's progress and error text, so the CLI
// shows only locally written text for it. An explicit --server keeps showing
// the server's error, as it did before saved targets existed.
func TestRemoteReportStreamHidesSavedHubText(t *testing.T) {
	isolateDirectCLISources(t)
	dir := newAgentDataDir(t)
	clearSavedRemoteEnv(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	hub := reportStreamHub(t)
	t.Setenv("AGENTSVIEW_REMOTE_URL", hub.URL)
	for _, args := range [][]string{{"usage", "daily"}, {"activity", "report"}} {
		t.Run(args[0], func(t *testing.T) {
			_, stderr, code := runSavedRemoteCLI(t, args...)
			assert.NotZero(t, code)
			assert.Contains(t, stderr, "fatal: server reported an error while streaming the report")
			assert.Contains(t, stderr, "hint: retry the command and inspect the hub logs, or pass --local")
			assert.NotContains(t, stderr, "private-error-marker")
			assert.NotContains(t, stderr, "private-progress-marker")
			if args[0] == "activity" {
				assert.Contains(t, stderr, "activity: working\n")
				assert.Contains(t, stderr, "activity: scanning rows (5 processed)\n")
			}

			_, stderr, code = runSavedRemoteCLI(t, append(args, "--server", hub.URL)...)
			assert.NotZero(t, code)
			assert.Contains(t, stderr, "private-error-marker")
			assert.NoFileExists(t, filepath.Join(dir, "sessions.db"))
		})
	}
}

// A saved hub's 200 response that does not decode names neither its
// Content-Type nor its JSON keys: the generated client's decode error quotes
// the Content-Type, and a JSON pointer into a map such as projects quotes the
// key. An explicit --server keeps the decode error.
func TestRemoteReportUndecodableResponseHidesSavedHubText(t *testing.T) {
	isolateDirectCLISources(t)
	dir := newAgentDataDir(t)
	clearSavedRemoteEnv(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; private-type-marker=1")
		fmt.Fprint(w, `{"projects":{"private-key-marker":5}}`)
	}))
	t.Cleanup(hub.Close)
	t.Setenv("AGENTSVIEW_REMOTE_URL", hub.URL)
	for _, args := range [][]string{{"usage", "statusline"}, {"activity", "report"}, {"projects"}} {
		t.Run(args[len(args)-1], func(t *testing.T) {
			_, stderr, code := runSavedRemoteCLI(t, args...)
			assert.NotZero(t, code)
			assert.Contains(t, stderr, "fatal: server sent a report this client cannot read")
			assert.NotContains(t, stderr, "private-type-marker")
			assert.NotContains(t, stderr, "private-key-marker")

			_, stderr, code = runSavedRemoteCLI(t, append(args, "--server", hub.URL)...)
			assert.NotZero(t, code)
			assert.Contains(t, stderr, "cannot unmarshal")
			assert.NoFileExists(t, filepath.Join(dir, "sessions.db"))
		})
	}
}

// schemaVersionHub answers each report endpoint with schema_version version,
// left out when it is zero. The usage and activity bodies carry a marker so a
// rendered report is told apart from a refused one. Activity answers the
// initial report as a progress stream when sse is set.
func schemaVersionHub(t *testing.T, version int, sse bool) *httptest.Server {
	t.Helper()
	field := ""
	if version != 0 {
		field = fmt.Sprintf(`"schema_version":%d,`, version)
	}
	usage := `{` + field + `"daily":[],"totals":{"totalCost":{"microdollars":4137000}}}`
	report := `{` + field + `"report_id":"report-4137"}`
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/usage/summary/stream"):
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: done\ndata: "+usage+"\n\n")
		case strings.HasSuffix(path, "/usage/summary"):
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, usage)
		case strings.HasSuffix(path, "/sessions"):
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("include_report") == "true" {
				fmt.Fprint(w, `{"report_id":"report-4137","sessions":[],"total":0,"report":`+report+`}`)
			} else {
				fmt.Fprint(w, `{"report_id":"report-4137","sessions":[],"total":7}`)
			}
		case sse:
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: done\ndata: "+report+"\n\n")
		default:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, report)
		}
	}))
	t.Cleanup(hub.Close)
	return hub
}

// A saved hub that reports a newer schema than this client reads is refused
// with fixed text, on every usage and activity path that decodes a report: the
// usage stream the CLI always requests, the buffered statusline read, and the
// activity report as JSON, as a stream, and as the report a continued page
// includes. An absent, older or current version still renders, and so does any
// version from an explicit --server.
func TestRemoteReportSavedNewerSchema(t *testing.T) {
	isolateDirectCLISources(t)
	dir := newAgentDataDir(t)
	clearSavedRemoteEnv(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	usageVersion, activityVersion := export.UsageDailySchemaVersion, export.ActivityReportSchemaVersion
	for _, tc := range []struct {
		name    string
		args    []string
		sse     bool
		current int
		marker  string
	}{
		{"usage daily", []string{"usage", "daily", "--json"}, false, usageVersion, "4137000"},
		{"usage statusline", []string{"usage", "statusline", "--json"}, false, usageVersion, "4137000"},
		{"activity json", []string{"activity", "report", "--json"}, false, activityVersion, "report-4137"},
		{"activity stream", []string{"activity", "report", "--json"}, true, activityVersion, "report-4137"},
		{"activity continued", []string{"activity", "report", "--json", "--sessions-report-id", "report-4137"}, false, activityVersion, "report-4137"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, version := range []int{999, tc.current + 1} {
				hub := schemaVersionHub(t, version, tc.sse)
				t.Setenv("AGENTSVIEW_REMOTE_URL", hub.URL)
				stdout, stderr, code := runSavedRemoteCLI(t, tc.args...)
				assert.NotZero(t, code, version)
				assert.Empty(t, stdout, version)
				assert.Contains(t, stderr, "server sent a newer report format than this client reads", version)
				assert.Contains(t, stderr, "update agentsview, or pass --local", version)
				assert.NotContains(t, stderr, "999", version)
				assert.NotContains(t, stderr, tc.marker, version)
				assert.NotContains(t, stderr, "/api/v1", version)
				assert.NotContains(t, stderr, hub.URL, version)
				assert.NoFileExists(t, filepath.Join(dir, "sessions.db"))
			}
			for _, version := range []int{0, 1, tc.current} {
				hub := schemaVersionHub(t, version, tc.sse)
				t.Setenv("AGENTSVIEW_REMOTE_URL", hub.URL)
				stdout, stderr, code := runSavedRemoteCLI(t, tc.args...)
				assert.Zero(t, code, "version %d: %s", version, stderr)
				assert.Contains(t, stdout, tc.marker, version)
			}
			hub := schemaVersionHub(t, 999, tc.sse)
			t.Setenv("AGENTSVIEW_REMOTE_URL", hub.URL)
			stdout, stderr, code := runSavedRemoteCLI(t, append(append([]string{}, tc.args...), "--server", hub.URL)...)
			assert.Zero(t, code, stderr)
			assert.Contains(t, stdout, tc.marker)
		})
	}
}

// The page-only response a customized activity report fetches after the
// initial report carries no schema version, so it is never refused for lacking
// one: the initial report was already checked and keeps its own version.
func TestRemoteActivityPageOnlyResponseHasNoVersionCheck(t *testing.T) {
	isolateDirectCLISources(t)
	newAgentDataDir(t)
	clearSavedRemoteEnv(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	hub := schemaVersionHub(t, export.ActivityReportSchemaVersion, false)
	t.Setenv("AGENTSVIEW_REMOTE_URL", hub.URL)
	stdout, stderr, code := runSavedRemoteCLI(t, "activity", "report", "--json", "--sessions-limit", "1")
	require.Zero(t, code, stderr)
	assert.Contains(t, stdout, `"report_id": "report-4137"`)
	assert.Contains(t, stdout, `"sessions_total": 7`)
}

// The saved-hub usage stream reports a local progress label and hides the
// hub's error text while keeping it as the error's cause.
func TestRemoteUsageStreamSavedProgressAndCause(t *testing.T) {
	hub := reportStreamHub(t)
	ctx := context.WithValue(t.Context(), savedRemoteKey{}, config.RemoteConfig{URL: hub.URL})
	var progress []string
	_, err := fetchHTTPDailyUsage(ctx, transport{Mode: transportHTTP, URL: hub.URL}, "", dailyUsageQuery{
		Progress: func(detail string) { progress = append(progress, detail) },
	})
	require.Error(t, err)
	assert.Equal(t, []string{savedUsageProgress}, progress)
	require.ErrorContains(t, err, "private-error-marker")
	d, ok := errors.AsType[*cliDiagnosticError](err)
	require.True(t, ok)
	assert.Equal(t, savedReportStreamFailed, d.display)

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	wrapped := fmt.Errorf("usage summary: %w", context.Canceled)
	assert.Same(t, wrapped, savedReportError(canceled, wrapped, savedReportStreamFailed))
	// A hub error that raced the cancellation reports the cancellation, not
	// the hub's text.
	raced := savedReportError(canceled, errors.New("private-error-marker"), savedReportStreamFailed)
	require.ErrorIs(t, raced, context.Canceled)
	assert.NotContains(t, raced.Error(), "private-error-marker")
}

// A saved target's report requests stay on its origin: a redirect elsewhere is
// refused before the credential is sent there, and the error names neither the
// redirect target nor the request path.
func TestRemoteReportRefusesCrossOriginRedirect(t *testing.T) {
	isolateDirectCLISources(t)
	dir := newAgentDataDir(t)
	clearSavedRemoteEnv(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	other, otherHits := countingHub(t, nil)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/private-redirect-marker", http.StatusFound)
	}))
	t.Cleanup(hub.Close)
	t.Setenv("AGENTSVIEW_REMOTE_URL", hub.URL)
	for _, args := range [][]string{{"usage", "daily"}, {"usage", "statusline"}, {"activity", "report"}, {"projects"}, {"health"}, {"stats"}} {
		_, stderr, code := runSavedRemoteCLI(t, args...)
		assert.Equal(t, cliUnavailableExitCode, code, args)
		assert.Contains(t, stderr, "cannot reach server", args)
		assert.Contains(t, stderr, "[remote]", args)
		assert.NotContains(t, stderr, "private-redirect-marker", args)
		assert.NotContains(t, stderr, "/api/v1", args)
	}
	assert.Zero(t, otherHits.Load())
	assert.NoFileExists(t, filepath.Join(dir, "sessions.db"))
}

// Cobra refuses --local with an explicit target on every report command before
// the command reads configuration or a credential.
func TestRemoteReportLocalConflictRefusedBeforeDispatch(t *testing.T) {
	isolateDirectCLISources(t)
	dir := newAgentDataDir(t)
	clearSavedRemoteEnv(t)
	hub, hits := countingHub(t, nil)
	writeTestConfig(t, dir, "[remote\nurl = '"+hub.URL+"'\n")
	for _, report := range [][]string{
		{"usage", "daily"},
		{"usage", "statusline"},
		{"activity", "report"},
		{"projects"},
		{"health"},
		{"stats"},
	} {
		for _, target := range [][]string{{"--server", hub.URL}, {"--pg"}} {
			args := append(append(append([]string{}, report...), "--local"), target...)
			stdout, stderr, code := runSavedRemoteCLI(t, args...)
			assert.Equal(t, cliUsageExitCode, code, args)
			assert.Empty(t, stdout, args)
			assert.Contains(t, stderr, localSelectorConflictText, args)
			assert.NotContains(t, stderr, "config.toml", args)
		}
	}
	assert.Zero(t, hits.Load())
	assert.NoFileExists(t, filepath.Join(dir, "sessions.db"))
}

func TestRemoteActivityPostgresRejectsReportID(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("AGENTSVIEW_DATA_DIR", dir)
	t.Setenv("AGENTSVIEW_PG_URL", "postgres://reader@localhost/archive")
	isolateAgentHomes(t, dir)
	forbidPGReadStore(t)
	cmd := newActivityReportCommand()
	cmd.SetArgs([]string{"--pg", "--sessions-report-id", "generation-1", "--sessions-cursor", "page-2", "--json"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err := cmd.ExecuteContext(t.Context())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--sessions-report-id")
	assert.Contains(t, err.Error(), "--pg")
	diag, ok := errors.AsType[*cliDiagnosticError](err)
	require.True(t, ok, "%v", err)
	assert.Equal(t, "validation", diag.kind)
	assert.NoFileExists(t, filepath.Join(dir, "sessions.db"))
}
