package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/db"
)

func isolateAgentHomes(t *testing.T, dir string) {
	t.Helper()
	for _, key := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "PI_CODING_AGENT_DIR"} {
		t.Setenv(key, dir)
	}
}

func TestRemoteArchiveCommandsReadOnlyServer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture relies on POSIX permission bits Windows does not enforce")
	}
	localDir := t.TempDir()
	require.NoError(t, os.Chmod(localDir, 0o700))
	isolateAgentHomes(t, localDir)
	t.Setenv("HOME", localDir)
	t.Setenv("AGENTSVIEW_DATA_DIR", localDir)
	t.Setenv("TZ", "UTC")
	for _, tc := range []struct {
		name, path, query, body string
		args                    []string
		probe                   bool
	}{
		{"daily", "/api/v1/usage/summary/stream", "from=2026-06-01&to=2026-06-02&timezone=UTC&agent=codex&no_default_range=true&breakdowns=false&session_counts=true&include_one_shot=true&include_automated=true", "event: done\ndata: {\"daily\":[],\"totals\":{}}\n\n", []string{"usage", "daily", "--format", "json", "--since", "2026-06-01", "--until", "2026-06-02", "--timezone", "UTC", "--agent", "codex", "--no-sync"}, false},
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
					fmt.Fprint(w, `{"api_version":999,"read_only":true,"session_stats_available":true}`)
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

func TestUsageStatuslineStaysLocalWithSavedRemote(t *testing.T) {
	clitest.IsolateDirectCLISources(t)
	dir := clitest.NewAgentDataDir(t)
	clitest.ClearSavedRemoteEnv(t)
	var localHits atomic.Int64
	localDaemon := runtimetest.SessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/usage/summary" {
			localHits.Add(1)
			clitest.WriteJSONResponse(w, `{"daily":[],"totals":{"totalCost":{"microdollars":123000}}}`)
			return
		}
		http.NotFound(w, r)
	})
	runtimetest.RegisterTestRuntime(t, dir, localDaemon.URL, false)
	hub, hubHits := clitest.CountingHub(t, nil)
	t.Setenv("AGENTSVIEW_REMOTE_URL", hub.URL)
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", filepath.Join(t.TempDir(), "missing"))
	stdout, stderr, code := runSavedRemoteCLI(t, "usage", "statusline", "--json")
	require.Zero(t, code, stderr)
	assert.Contains(t, stdout, "123000")
	assert.Equal(t, int64(1), localHits.Load(), "usage statusline must hit the local daemon")
	assert.Zero(t, hubHits.Load(), "usage statusline must not contact the saved remote")
}

func TestRemoteStatsCapabilityAndHubCredentials(t *testing.T) {
	t.Run("refuses server without stats capability", func(t *testing.T) {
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
	})

	t.Run("uses hub credentials without running local gh", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("HOME", dir)
		t.Setenv("AGENTSVIEW_DATA_DIR", dir)
		t.Setenv("TZ", "UTC")
		isolateAgentHomes(t, dir)
		marker := filepath.Join(dir, "gh-called")
		if runtime.GOOS == "windows" {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "gh.cmd"), []byte("@echo off\r\necho called > \"%~dp0gh-called\"\r\n"), 0o644))
		} else {
			require.NoError(t, os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\ntouch '"+marker+"'\n"), 0o700))
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/api/v1/version" {
				fmt.Fprint(w, `{"api_version":4,"session_stats_available":true}`)
				return
			}
			assert.Equal(t, "UTC", r.URL.Query().Get("timezone"))
			assert.Equal(t, "true", r.URL.Query().Get("include_github_outcomes"))
			assert.NotContains(t, r.URL.RawQuery, "workstation-secret")
			fmt.Fprint(w, `{}`)
		}))
		t.Cleanup(hub.Close)
		_, stderr, err := runScopedConfigCLI(t, []string{"AGENTSVIEW_REMOTE_URL=" + hub.URL, "AGENTSVIEW_GITHUB_TOKEN=workstation-secret"}, "stats", "--json", "--include-github-outcomes")
		require.NoError(t, err, stderr)
		assert.NoFileExists(t, marker)
		// Also run without AGENTSVIEW_GITHUB_TOKEN so accidental local
		// credential lookup would execute our controlled gh binary.
		_, stderr, err = runScopedConfigCLI(t, []string{"AGENTSVIEW_REMOTE_URL=" + hub.URL, "AGENTSVIEW_GITHUB_TOKEN="}, "stats", "--json", "--include-github-outcomes")
		require.NoError(t, err, stderr)
		assert.NoFileExists(t, marker)
	})
}

func TestRemoteLocalOnlyNoticePreservesOutput(t *testing.T) {
	clitest.SeedScopedConfigArchive(t)
	isolateAgentHomes(t, t.TempDir())
	database, err := archivedb.Wrap(db.Open(t.Context(), filepath.Join(os.Getenv("AGENTSVIEW_DATA_DIR"), "sessions.db")))
	require.NoError(t, err)
	clitest.SeedUsageDailyExportMetadataFixture(t, database, clitest.FallbackPricedModel(t))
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

func TestRemoteReportPrecedenceFailureAndConflicts(t *testing.T) {
	t.Run("offline bypasses saved remote while explicit server wins", func(t *testing.T) {
		clitest.SeedScopedConfigArchive(t)
		isolateAgentHomes(t, t.TempDir())
		hub, requests := clitest.CountingHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"projects":[{"name":"explicit-project","session_count":1}]}`)
		})
		env := []string{"AGENTSVIEW_REMOTE_URL=" + hub.URL, "AGENTSVIEW_REMOTE_TOKEN_FILE=" + filepath.Join(t.TempDir(), "missing")}
		const bypassed = "note: this command reads the local archive; the configured remote is not used"
		for _, args := range [][]string{{"usage", "daily", "--offline", "--json"}, {"activity", "report", "--offline", "--json"}} {
			stdout, stderr, err := runScopedConfigCLI(t, env, args...)
			require.NoError(t, err, stderr)
			assert.Zero(t, requests.Load())
			assert.Contains(t, stderr, bypassed, args)
			assert.NotContains(t, stdout, bypassed, args)
		}
		stdout, stderr, err := runScopedConfigCLI(t, env, "projects", "--server", hub.URL, "--json")
		require.NoError(t, err, stderr)
		assert.Contains(t, stdout, "explicit-project")
		assert.Equal(t, int64(1), requests.Load())
	})

	t.Run("hub failure does not fall back to local archive", func(t *testing.T) {
		clitest.IsolateDirectCLISources(t)
		dir := clitest.NewAgentDataDir(t)
		clitest.ClearSavedRemoteEnv(t)
		var localHits atomic.Int64
		localDaemon := runtimetest.SessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
			localHits.Add(1)
			switch r.URL.Path {
			case "/api/v1/usage/summary/stream":
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "event: done\ndata: {\"daily\":[],\"totals\":{}}\n\n")
			case "/api/v1/activity/report":
				clitest.WriteJSONResponse(w, `{}`)
			case "/api/v1/projects":
				clitest.WriteJSONResponse(w, `{"projects":[]}`)
			case "/api/v1/sessions":
				clitest.WriteJSONResponse(w, `{"sessions":[],"total":0}`)
			case "/api/v1/version":
				clitest.WriteJSONResponse(w, `{"api_version":4,"session_stats_available":true}`)
			case "/api/v1/session-stats":
				clitest.WriteJSONResponse(w, `{}`)
			default:
				http.NotFound(w, r)
			}
		})
		runtimetest.RegisterTestRuntime(t, dir, localDaemon.URL, false)
		hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "unavailable", http.StatusInternalServerError)
		}))
		t.Cleanup(hub.Close)
		t.Setenv("AGENTSVIEW_REMOTE_URL", hub.URL)
		for _, args := range [][]string{{"usage", "daily"}, {"activity", "report"}, {"projects"}, {"health"}, {"stats"}} {
			_, _, code := runSavedRemoteCLI(t, args...)
			assert.NotZero(t, code, args)
			assert.NoFileExists(t, filepath.Join(dir, "sessions.db"))
		}
		assert.Zero(t, localHits.Load(), "hub failure must not fall back to the local daemon")
	})

	t.Run("local conflicts with server before dispatch", func(t *testing.T) {
		clitest.IsolateDirectCLISources(t)
		dir := clitest.NewAgentDataDir(t)
		clitest.ClearSavedRemoteEnv(t)
		hub, hits := clitest.CountingHub(t, nil)
		clitest.WriteTestConfig(t, dir, "[remote\nurl = '"+hub.URL+"'\n")
		for _, report := range [][]string{{"usage", "daily"}, {"activity", "report"}, {"projects"}, {"health"}, {"stats"}} {
			args := append(append([]string{}, report...), "--local", "--server", hub.URL)
			stdout, stderr, code := runSavedRemoteCLI(t, args...)
			assert.Equal(t, cli.UsageExitCode, code, args)
			assert.Empty(t, stdout, args)
			assert.Contains(t, stderr, cli.LocalSelectorConflictText, args)
			assert.NotContains(t, stderr, "config.toml", args)
		}
		assert.Zero(t, hits.Load())
		assert.NoFileExists(t, filepath.Join(dir, "sessions.db"))
	})
}
