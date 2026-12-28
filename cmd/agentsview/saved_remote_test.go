package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/service"
)

func runSavedRemoteCLI(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := 0
	if err := executeCLIWithLegacyFlagCompat(args, &stdout, &stderr); err != nil {
		code = cli.ReportError(err, &stderr)
	}
	return stdout.String(), stderr.String(), code
}

func clearSavedRemoteEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"AGENTSVIEW_REMOTE_URL", "AGENTSVIEW_REMOTE_TOKEN_FILE", "AGENTSVIEW_SERVER_TOKEN",
		"AGENTSVIEW_MEMORY_MODE", "AGENTSVIEW_MEMORY_SERVER", "AGENTSVIEW_MEMORY_SERVER_TOKEN_FILE",
		"AGENTSVIEW_MEMORY_PG", "AGENTSVIEW_MEMORY_TARGET",
	} {
		t.Setenv(name, "")
	}
}

func countingHub(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if handler != nil {
			handler(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func TestSavedRemoteReadRouting(t *testing.T) {
	t.Run("session list and get", func(t *testing.T) {
		dir := clitest.NewAgentDataDir(t)
		daemontest.SeedSession(t, dir, "local-session", "local")
		clearSavedRemoteEnv(t)
		hub, hits := countingHub(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/api/v1/sessions":
				_, _ = w.Write([]byte(`{"sessions":[{"id":"remote-session","project":"remote","agent":"claude"}],"total":1}`))
			case "/api/v1/sessions/remote-session":
				_, _ = w.Write([]byte(`{"id":"remote-session","project":"remote","agent":"claude"}`))
			case "/api/v1/machines":
				_, _ = w.Write([]byte(`{"machines":[]}`))
			default:
				http.NotFound(w, r)
			}
		})
		clitest.WriteTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\n")
		out, err := clitest.ExecuteCommand(newRootCommand(), "session", "list", "--json")
		require.NoError(t, err)
		got := decodeCLIJSON[cliSessionList](t, out)
		require.Len(t, got.Sessions, 1)
		assert.Equal(t, "remote-session", got.Sessions[0]["id"])
		out, err = clitest.ExecuteCommand(newRootCommand(), "session", "get", "remote-session", "--json")
		require.NoError(t, err)
		assert.Contains(t, out, "remote-session")
		assert.GreaterOrEqual(t, hits.Load(), int64(2))
	})

	// The key resolve prints must come from the archive that session list and
	// search will read, or those filters reject it as unknown.
	t.Run("project resolve", func(t *testing.T) {
		dir := clitest.NewAgentDataDir(t)
		clearSavedRemoteEnv(t)
		hub, hits := countingHub(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/version":
				clitest.WriteJSONResponse(w, fmt.Sprintf(`{"api_version":%d}`, service.ProjectKeyAPIVersion))
			case "/api/v1/projects/resolve":
				clitest.WriteJSONResponse(w, `{"cwd":"/work/remote","project":"remote-project","project_key":"pl1:sha256:remote","source":"inferred","has_sessions":true,"resolution":"unknown"}`)
			default:
				http.NotFound(w, r)
			}
		})
		clitest.WriteTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\n")
		out, err := clitest.ExecuteCommand(newRootCommand(), "project", "resolve", t.TempDir(), "--json")
		require.NoError(t, err)
		assert.Contains(t, out, `"project_key": "pl1:sha256:remote"`)
		assert.Equal(t, int64(2), hits.Load())
	})

	// --branch needs a project to scope it; a project key supplies one, so
	// the plain branch name goes to the server with the key.
	t.Run("project key with branch", func(t *testing.T) {
		for _, args := range [][]string{
			{"session", "list", "--project-key", "pl1:sha256:remote", "--branch", "main", "--json"},
			{"session", "search", "deploy", "--project-key", "pl1:sha256:remote", "--branch", "main", "--json"},
		} {
			t.Run(args[1], func(t *testing.T) {
				dir := clitest.NewAgentDataDir(t)
				clearSavedRemoteEnv(t)
				var query url.Values
				hub, _ := countingHub(t, func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/api/v1/version":
						clitest.WriteJSONResponse(w, fmt.Sprintf(`{"api_version":%d}`, service.ProjectKeyAPIVersion))
					case "/api/v1/sessions":
						query = r.URL.Query()
						clitest.WriteJSONResponse(w, `{"sessions":[],"total":0}`)
					case "/api/v1/search/content":
						query = r.URL.Query()
						clitest.WriteJSONResponse(w, `{"matches":[],"revision_bound":false,"active_filter_applied":false,"coverage":{}}`)
					case "/api/v1/machines":
						clitest.WriteJSONResponse(w, `{"machines":[]}`)
					default:
						http.NotFound(w, r)
					}
				})
				clitest.WriteTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\n")
				_, err := clitest.ExecuteCommand(newRootCommand(), args...)
				require.NoError(t, err)
				assert.Equal(t, "pl1:sha256:remote", query.Get("project_key"))
				assert.Equal(t, "main", query.Get("git_branch"))
			})
		}
	})

	t.Run("recall list and insight list", func(t *testing.T) {
		dir := clitest.NewAgentDataDir(t)
		clearSavedRemoteEnv(t)
		hub, hits := countingHub(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/recall/entries":
				clitest.WriteJSONResponse(w, `{"entries":[],"trusted_only":false}`)
			case "/api/v1/insights":
				clitest.WriteJSONResponse(w, `{"insights":[]}`)
			default:
				http.NotFound(w, r)
			}
		})
		clitest.WriteTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\n")
		_, err := clitest.ExecuteCommand(newRootCommand(), "recall", "list", "--json")
		require.NoError(t, err)
		_, err = clitest.ExecuteCommand(newRootCommand(), "insight", "list", "--json")
		require.NoError(t, err)
		assert.Equal(t, int64(2), hits.Load())
	})

	t.Run("mcp resolves saved remote and accepts newer hub API", func(t *testing.T) {
		dir := clitest.NewAgentDataDir(t)
		clearSavedRemoteEnv(t)
		hub, hits := countingHub(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/version":
				clitest.WriteJSONResponse(w, `{"api_version":999}`)
			case "/api/v1/sessions":
				clitest.WriteJSONResponse(w, `{"sessions":[{"id":"remote-session","agent":"claude"}],"total":1}`)
			default:
				http.NotFound(w, r)
			}
		})
		clitest.WriteTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\n")
		cmd := newMCPCommand()
		cmd.SetContext(t.Context())
		svc, cleanup, err := resolveMCPService(cmd)
		require.NoError(t, err)
		defer cleanup()
		result, err := svc.List(t.Context(), service.ListFilter{Limit: 10})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 1)
		assert.Equal(t, "remote-session", result.Sessions[0].ID)
		assert.Equal(t, int64(2), hits.Load())
	})
}

func TestSavedRemoteCredentialAndURLValidation(t *testing.T) {
	t.Run("rejects URL with credentials", func(t *testing.T) {
		dir := clitest.NewAgentDataDir(t)
		clearSavedRemoteEnv(t)
		endpoint := url.URL{Scheme: "http", Host: "127.0.0.1:1", User: url.UserPassword("user", "password")}
		clitest.WriteTestConfig(t, dir, "[remote]\nurl = '"+endpoint.String()+"'\n")
		_, err := clitest.ExecuteCommand(newRootCommand(), "session", "list", "--json")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "credentials")
	})

	t.Run("prefers token_file over AGENTSVIEW_SERVER_TOKEN", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("fixture relies on POSIX permission bits Windows does not enforce")
		}
		dir := clitest.NewAgentDataDir(t)
		require.NoError(t, os.Chmod(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "token"), []byte("remote-secret\n"), 0o600))
		clearSavedRemoteEnv(t)
		t.Setenv("AGENTSVIEW_SERVER_TOKEN", "wrong-secret")
		var authorization string
		hub, _ := countingHub(t, func(w http.ResponseWriter, r *http.Request) {
			authorization = r.Header.Get("Authorization")
			clitest.WriteJSONResponse(w, `{"sessions":[],"total":0}`)
		})
		clitest.WriteTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\ntoken_file = 'token'\n")
		_, err := clitest.ExecuteCommand(newRootCommand(), "session", "list", "--json")
		require.NoError(t, err)
		assert.Equal(t, "Bearer remote-secret", authorization)
	})
}

func TestSavedRemoteSelectorConflictRefusedBeforeDispatch(t *testing.T) {
	isolateDirectCLISources(t)
	dir := clitest.NewAgentDataDir(t)
	clearSavedRemoteEnv(t)
	hub, hits := countingHub(t, nil)
	clitest.WriteTestConfig(t, dir, "[remote\nurl = '"+hub.URL+"'\n")
	missingToken := filepath.Join(dir, "missing-token")
	for _, args := range [][]string{
		{"session", "list", "--local", "--server", hub.URL, "--server-token-file", missingToken},
		{"session", "list", "--local", "--pg=false"},
		{"session", "health", "--local", "--server", hub.URL},
		{"session", "health", "--local", "--pg"},
		{"session", "health", "--local", "--pg=false"},
		{"recall", "list", "--local", "--server", hub.URL},
		{"insight", "list", "--local", "--server", hub.URL},
		{"mcp", "--local", "--server", hub.URL},
	} {
		stdout, stderr, code := runSavedRemoteCLI(t, args...)
		assert.Equal(t, cli.UsageExitCode, code, stderr)
		assert.Empty(t, stdout)
		assert.Contains(t, stderr, cli.LocalSelectorConflictText)
		assert.NotContains(t, stderr, "config.toml")
	}
	assert.Zero(t, hits.Load())
}

func TestSavedRemoteOrphanTokenFile(t *testing.T) {
	for _, tc := range []struct {
		name      string
		saved     bool
		args      []string
		wantLocal bool
		wantError string
	}{
		{name: "saved target refuses orphan", saved: true, args: []string{"session", "list", "--server-token-file", "missing", "--json"}, wantError: "--server-token-file requires --server"},
		{name: "saved target refuses orphan on recall", saved: true, args: []string{"recall", "list", "--server-token-file", "missing", "--json"}, wantError: "--server-token-file requires --server"},
		{name: "local ignores unused credential", saved: true, args: []string{"session", "list", "--local", "--server-token-file", "missing", "--json"}, wantLocal: true},
		{name: "no saved target keeps local contract", args: []string{"session", "list", "--server-token-file", "missing", "--json"}, wantLocal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDirectCLISources(t)
			dir := clitest.NewAgentDataDir(t)
			daemontest.SeedSession(t, dir, "local-session", "local")
			clearSavedRemoteEnv(t)
			t.Setenv("AGENTSVIEW_PG_URL", "")
			hub, hits := countingHub(t, nil)
			if tc.saved {
				clitest.WriteTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\ntoken_file = 'also-missing'\n")
			}
			stdout, stderr, code := runSavedRemoteCLI(t, tc.args...)
			assert.Zero(t, hits.Load())
			if tc.wantLocal {
				require.Zero(t, code, stderr)
				got := decodeCLIJSON[cliSessionList](t, stdout)
				require.Len(t, got.Sessions, 1)
				assert.Equal(t, "local-session", got.Sessions[0]["id"])
				return
			}
			assert.Equal(t, cli.UsageExitCode, code)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, tc.wantError)
		})
	}
}

func TestSavedRemoteRecallReadsDoNotRecord(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		explicit bool
		want     bool
	}{
		{name: "saved query", args: []string{"recall", "query", "needle", "--json"}, want: true},
		{name: "saved brief", args: []string{"recall", "brief", "needle", "--json"}, want: true},
		{name: "explicit query keeps recording", args: []string{"recall", "query", "needle", "--json"}, explicit: true},
		{name: "explicit brief keeps recording", args: []string{"recall", "brief", "needle", "--json"}, explicit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDirectCLISources(t)
			dir := clitest.NewAgentDataDir(t)
			clearSavedRemoteEnv(t)
			var bodies []map[string]any
			hub, _ := countingHub(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/version" {
					clitest.WriteJSONResponse(w, `{"api_version":4}`)
					return
				}
				var body map[string]any
				assert.NoError(t, json.UnmarshalRead(r.Body, &body))
				bodies = append(bodies, body)
				clitest.WriteJSONResponse(w, `{"query_id":"q","entries":[],"trusted_only":true}`)
			})
			args := slices.Clone(tc.args)
			if tc.explicit {
				args = append(args, "--server", hub.URL)
			} else {
				clitest.WriteTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\n")
			}
			_, stderr, code := runSavedRemoteCLI(t, args...)
			require.Zero(t, code, stderr)
			require.Len(t, bodies, 1)
			assert.Equal(t, tc.want, bodies[0]["skip_recording"] == true)
		})
	}
}

func TestSavedRemoteRecallRefusesServerThatWouldRecord(t *testing.T) {
	isolateDirectCLISources(t)
	dir := clitest.NewAgentDataDir(t)
	clearSavedRemoteEnv(t)
	queries := 0
	hub, _ := countingHub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/version" {
			clitest.WriteJSONResponse(w, `{"api_version":3}`)
			return
		}
		queries++
		clitest.WriteJSONResponse(w, `{"query_id":"q","entries":[],"trusted_only":true}`)
	})
	clitest.WriteTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\n")
	stdout, stderr, code := runSavedRemoteCLI(t, "recall", "query", "needle", "--json")
	assert.NotZero(t, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "does not support non-recording recall queries")
	assert.Zero(t, queries)
}

func TestSavedRemoteMemoryHostedReaderTargetPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       []string
		env        map[string]string
		wantServer string
		wantMode   memorySessionStartMode
		wantPG     bool
		wantTarget string
	}{
		{name: "explicit mode prefers memory server env", args: []string{"--mode", "hosted-reader"}, env: map[string]string{"AGENTSVIEW_MEMORY_SERVER": "https://memory.example"}, wantServer: "https://memory.example", wantMode: memoryModeHostedReader},
		{name: "explicit server wins over env and saved", args: []string{"--mode", "hosted-reader", "--server", "https://flag.example"}, env: map[string]string{"AGENTSVIEW_MEMORY_SERVER": "https://memory.example"}, wantServer: "https://flag.example", wantMode: memoryModeHostedReader},
		{name: "explicit mode without env uses saved", args: []string{"--mode", "hosted-reader"}, wantServer: "https://hub.example", wantMode: memoryModeHostedReader},
		{name: "local mode ignores saved target", args: []string{"--mode", "local"}, wantMode: memoryModeLocal},
		{name: "explicit mode prefers named memory pg target", args: []string{"--mode", "hosted-reader"}, env: map[string]string{"AGENTSVIEW_MEMORY_PG": "true", "AGENTSVIEW_MEMORY_TARGET": "team"}, wantMode: memoryModeHostedReader, wantPG: true, wantTarget: "team"},
		{name: "explicit contributor ignores memory target env", args: []string{"--mode", "hosted-contributor"}, env: map[string]string{"AGENTSVIEW_MEMORY_TARGET": "team"}, wantMode: memoryModeHostedContributor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := clitest.NewAgentDataDir(t)
			clearSavedRemoteEnv(t)
			for name, value := range tc.env {
				t.Setenv(name, value)
			}
			clitest.WriteTestConfig(t, dir, "[remote]\nurl = 'https://hub.example'\n")
			original := runMemorySessionStart
			t.Cleanup(func() { runMemorySessionStart = original })
			var got memorySessionStartRequest
			runMemorySessionStart = func(_ context.Context, req memorySessionStartRequest) error { got = req; return nil }
			_, err := clitest.ExecuteCommand(newRootCommand(), append([]string{"memory", "session-start"}, tc.args...)...)
			require.NoError(t, err)
			assert.Equal(t, tc.wantMode, got.Mode)
			assert.Equal(t, tc.wantServer, got.Server)
			assert.Equal(t, tc.wantPG, got.PG)
			assert.Equal(t, tc.wantTarget, got.Target)
		})
	}

	t.Run("saved remote error hints omit nonexistent local flag", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			config string
			args   []string
		}{
			{
				name:   "invalid remote url",
				config: "[remote]\nurl = 'http://hub.example'\n",
				args:   []string{"memory", "session-start", "--mode", "hosted-reader"},
			},
			{
				name:   "orphan server token file",
				config: "[remote]\nurl = 'https://hub.example'\n",
				args:   []string{"memory", "session-start", "--mode", "hosted-reader", "--server-token-file", "missing"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := clitest.NewAgentDataDir(t)
				clearSavedRemoteEnv(t)
				clitest.WriteTestConfig(t, dir, tc.config)
				stdout, stderr, code := runSavedRemoteCLI(t, tc.args...)
				assert.NotZero(t, code)
				assert.Empty(t, stdout)
				assert.NotContains(t, stderr, "--local")
			})
		}
	})
}

func TestRemoteReadSessionUsageDoesNotSync(t *testing.T) {
	for _, tc := range []struct {
		name        string
		wait, newer bool
	}{{"plain", false, false}, {"wait", true, false}, {"wait rejects newer API", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDirectCLISources(t)
			dir := clitest.NewAgentDataDir(t)
			clearSavedRemoteEnv(t)
			spec := clitest.RemoteUsageSpec{CanonicalID: "remote-session"}
			if tc.newer {
				spec.APIVersion = server.APIVersion + 1
			}
			handler, requests := clitest.NewRemoteUsageHandler(t, spec)
			statusCalls := 0
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/sync/status" {
					statusCalls++
					if statusCalls == 1 {
						clitest.WriteJSONResponse(w, `{"startup_pending":true}`)
					} else {
						clitest.WriteJSONResponse(w, `{"startup_pending":false}`)
					}
					return
				}
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(hub.Close)
			clitest.WriteTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\n")
			args := []string{"session", "usage", "remote-session"}
			if tc.wait {
				args = append(args, "--wait")
			}
			cmd := sessionUsageCommand(t, args...)
			cmd.SetContext(t.Context())
			out, code, err := sessionUsageDataForCommand(cmd, "remote-session")
			if tc.newer {
				require.ErrorContains(t, err, "newer than this client supports")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, out)
			assert.Equal(t, cli.TokenUseExitOK, code)
			assert.Equal(t, 42, out.TotalOutputTokens)
			if tc.wait {
				assert.GreaterOrEqual(t, statusCalls, 2)
			}
			assert.NotContains(t, requests.RequestPath, "/api/v1/sync")
			assert.NotContains(t, requests.RequestPath, "/api/v1/sessions/sync")
		})
	}
}
