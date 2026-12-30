package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/agenttools"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/testutil"
)

func TestSavedRemoteReadRouting(t *testing.T) {
	t.Run("session list and get", func(t *testing.T) {
		dir := clitest.NewAgentDataDir(t)
		daemontest.SeedSession(t, dir, "local-session", "local")
		clitest.ClearSavedRemoteEnv(t)
		hub, hits := clitest.CountingHub(t, func(w http.ResponseWriter, r *http.Request) {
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
		got := clitest.DecodeCLIJSON[clitest.CLISessionList](t, out)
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
		clitest.ClearSavedRemoteEnv(t)
		hub, hits := clitest.CountingHub(t, func(w http.ResponseWriter, r *http.Request) {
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
				clitest.ClearSavedRemoteEnv(t)
				var query url.Values
				hub, _ := clitest.CountingHub(t, func(w http.ResponseWriter, r *http.Request) {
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
		clitest.ClearSavedRemoteEnv(t)
		hub, hits := clitest.CountingHub(t, func(w http.ResponseWriter, r *http.Request) {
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
		clitest.ClearSavedRemoteEnv(t)
		hub, hits := clitest.CountingHub(t, func(w http.ResponseWriter, r *http.Request) {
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
		cmd := agenttools.NewMCPCommand()
		cmd.SetContext(t.Context())
		svc, cleanup, err := agenttools.ResolveMCPService(cmd)
		require.NoError(t, err)
		defer cleanup()
		result, err := svc.List(t.Context(), service.ListFilter{Limit: 10})
		require.NoError(t, err)
		require.Len(t, result.Sessions, 1)
		assert.Equal(t, "remote-session", result.Sessions[0].ID)
		assert.Equal(t, int64(2), hits.Load())
	})
}

func TestSavedRemoteMemoryHostedReaderTargetPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       []string
		env        map[string]string
		wantServer string
		wantMode   agenttools.MemorySessionStartMode
		wantPG     bool
		wantTarget string
	}{
		{name: "explicit mode prefers memory server env", args: []string{"--mode", "hosted-reader"}, env: map[string]string{"AGENTSVIEW_MEMORY_SERVER": "https://memory.example"}, wantServer: "https://memory.example", wantMode: agenttools.MemoryModeHostedReader},
		{name: "explicit server wins over env and saved", args: []string{"--mode", "hosted-reader", "--server", "https://flag.example"}, env: map[string]string{"AGENTSVIEW_MEMORY_SERVER": "https://memory.example"}, wantServer: "https://flag.example", wantMode: agenttools.MemoryModeHostedReader},
		{name: "explicit mode without env uses saved", args: []string{"--mode", "hosted-reader"}, wantServer: "https://hub.example", wantMode: agenttools.MemoryModeHostedReader},
		{name: "local mode ignores saved target", args: []string{"--mode", "local"}, wantMode: agenttools.MemoryModeLocal},
		{name: "explicit mode prefers named memory pg target", args: []string{"--mode", "hosted-reader"}, env: map[string]string{"AGENTSVIEW_MEMORY_PG": "true", "AGENTSVIEW_MEMORY_TARGET": "team"}, wantMode: agenttools.MemoryModeHostedReader, wantPG: true, wantTarget: "team"},
		{name: "explicit contributor ignores memory target env", args: []string{"--mode", "hosted-contributor"}, env: map[string]string{"AGENTSVIEW_MEMORY_TARGET": "team"}, wantMode: agenttools.MemoryModeHostedContributor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := clitest.NewAgentDataDir(t)
			clitest.ClearSavedRemoteEnv(t)
			for name, value := range tc.env {
				t.Setenv(name, value)
			}
			clitest.WriteTestConfig(t, dir, "[remote]\nurl = 'https://hub.example'\n")
			original := agenttools.RunMemorySessionStart
			t.Cleanup(func() { agenttools.RunMemorySessionStart = original })
			var got agenttools.MemorySessionStartRequest
			agenttools.RunMemorySessionStart = func(_ context.Context, req agenttools.MemorySessionStartRequest) error { got = req; return nil }
			_, err := clitest.ExecuteCommand(newRootCommand(), append([]string{"memory", "session-start"}, tc.args...)...)
			require.NoError(t, err)
			assert.Equal(t, tc.wantMode, got.Mode)
			assert.Equal(t, tc.wantServer, got.Server.URL)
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
				name:   "missing override token file",
				config: "[remote]\nurl = 'https://hub.example'\n",
				args:   []string{"memory", "session-start", "--mode", "hosted-reader", "--server-token-file", "missing"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := clitest.NewAgentDataDir(t)
				clitest.ClearSavedRemoteEnv(t)
				clitest.WriteTestConfig(t, dir, tc.config)
				stdout, stderr, code := runSavedRemoteCLI(t, tc.args...)
				assert.NotZero(t, code)
				assert.Empty(t, stdout)
				assert.NotContains(t, stderr, "--local")
			})
		}
	})
}

func runSavedRemoteCLI(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := 0
	if err := executeCLIWithLegacyFlagCompat(args, &stdout, &stderr); err != nil {
		code = cli.ReportError(err, &stderr)
	}
	return stdout.String(), stderr.String(), code
}

func TestSavedRemoteSelectorConflictRefusedBeforeDispatch(t *testing.T) {
	clitest.IsolateDirectCLISources(t)
	dir := clitest.NewAgentDataDir(t)
	clitest.ClearSavedRemoteEnv(t)
	hub, hits := clitest.CountingHub(t, nil)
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

func TestLocalReadIgnoresUnusedTokenFile(t *testing.T) {
	for _, local := range []bool{false, true} {
		t.Run(fmt.Sprintf("local=%t", local), func(t *testing.T) {
			clitest.IsolateDirectCLISources(t)
			dir := clitest.NewAgentDataDir(t)
			daemontest.SeedSession(t, dir, "local-session", "local")
			clitest.ClearSavedRemoteEnv(t)
			args := []string{"session", "list", "--server-token-file", "missing", "--json"}
			if local {
				clitest.WriteTestConfig(t, dir, "[remote]\nurl = 'https://hub.example'\ntoken_file = 'also-missing'\n")
				args = append(args, "--local")
			}
			stdout, stderr, code := runSavedRemoteCLI(t, args...)
			require.Zero(t, code, stderr)
			got := clitest.DecodeCLIJSON[clitest.CLISessionList](t, stdout)
			require.Len(t, got.Sessions, 1)
			assert.Equal(t, "local-session", got.Sessions[0]["id"])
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
			clitest.IsolateDirectCLISources(t)
			dir := clitest.NewAgentDataDir(t)
			clitest.ClearSavedRemoteEnv(t)
			var bodies []map[string]any
			hub, _ := clitest.CountingHub(t, func(w http.ResponseWriter, r *http.Request) {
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
	clitest.IsolateDirectCLISources(t)
	dir := clitest.NewAgentDataDir(t)
	clitest.ClearSavedRemoteEnv(t)
	queries := 0
	hub, _ := clitest.CountingHub(t, func(w http.ResponseWriter, r *http.Request) {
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

func TestSavedRemoteTokenOverrides(t *testing.T) {
	for _, cmd := range [][]string{{"session", "list"}, {"recall", "list"}, {"insight", "list"}, {"mcp"}} {
		t.Run(cmd[0], func(t *testing.T) {
			dir := clitest.NewAgentDataDir(t)
			clitest.ClearSavedRemoteEnv(t)
			tokenPath := filepath.Join(testutil.PrivateTempDir(t), "override")
			testutil.WritePrivateFile(t, tokenPath, "override-value\n")
			t.Setenv("AGENTSVIEW_SERVER_TOKEN", "lower-priority")
			hub, hits := clitest.CountingHub(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer override-value", r.Header.Get("Authorization"))
				switch r.URL.Path {
				case "/api/v1/version":
					clitest.WriteJSONResponse(w, `{"api_version":77}`)
				case "/api/v1/sessions":
					clitest.WriteJSONResponse(w, `{"sessions":[],"total":0}`)
				case "/api/v1/insights":
					clitest.WriteJSONResponse(w, `{"insights":[]}`)
				case "/api/v1/recall/entries":
					clitest.WriteJSONResponse(w, `{"entries":[],"trusted_only":false}`)
				default:
					http.NotFound(w, r)
				}
			})
			clitest.WriteTestConfig(t, dir, "[remote]\nurl='"+hub.URL+"'\ncredential_provider=['missing-helper']\n")
			flags := []string{"--server-token-file", tokenPath}
			if cmd[0] == "mcp" {
				mcp := agenttools.NewMCPCommand()
				mcp.SetContext(t.Context())
				require.NoError(t, mcp.ParseFlags(flags))
				_, cleanup, err := agenttools.ResolveMCPService(mcp)
				require.NoError(t, err)
				t.Cleanup(cleanup)
			} else {
				_, err := clitest.ExecuteCommand(newRootCommand(), append(cmd, flags...)...)
				require.NoError(t, err)
			}
			assert.Positive(t, hits.Load())
			clitest.AssertNoLocalSessionsDB(t, dir)
		})
	}
}

func TestSavedRemoteTLSAndExplicitIsolation(t *testing.T) {
	dir := clitest.NewAgentDataDir(t)
	clitest.ClearSavedRemoteEnv(t)
	t.Setenv("HUB_TOKEN", "saved-secret")
	var hits atomic.Int32
	hub := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		assert.Equal(t, "Bearer saved-secret", r.Header.Get("Authorization"))
		switch r.URL.Path {
		case "/archive/api/v1/version":
			clitest.WriteJSONResponse(w, `{"api_version":77}`)
		case "/archive/api/v1/sessions":
			clitest.WriteJSONResponse(w, `{"sessions":[{"id":"saved","agent":"claude"}],"total":1}`)
		case "/archive/api/v1/insights":
			clitest.WriteJSONResponse(w, `{"insights":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hub.Close)
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: hub.Certificate().Raw})
	clitest.WriteTestConfig(t, dir, fmt.Sprintf("[remote]\nurl='%s/archive'\ntoken_env='HUB_TOKEN'\ncertificate='''\n%s'''\n", hub.URL, cert))
	for _, args := range [][]string{{"session", "list", "--json"}, {"insight", "list", "--json"}, {"memory", "session-start", "--mode", "hosted-reader"}} {
		_, err := clitest.ExecuteCommand(newRootCommand(), args...)
		require.NoError(t, err, args)
	}
	mcp := agenttools.NewMCPCommand()
	mcp.SetContext(t.Context())
	svc, cleanup, err := agenttools.ResolveMCPService(mcp)
	require.NoError(t, err)
	t.Cleanup(cleanup)
	res, err := svc.List(t.Context(), service.ListFilter{Limit: 1})
	require.NoError(t, err)
	require.Len(t, res.Sessions, 1)
	assert.Equal(t, "saved", res.Sessions[0].ID)
	assert.GreaterOrEqual(t, hits.Load(), int32(5))

	// An explicit URL gets neither the saved roots nor the saved token.
	_, err = clitest.ExecuteCommand(newRootCommand(), "session", "list", "--server", hub.URL+"/archive")
	require.ErrorContains(t, err, "certificate")
	explicit, explicitHits := clitest.CountingHub(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(t, r.Header.Get("Authorization"))
		clitest.WriteJSONResponse(w, `{"sessions":[],"total":0}`)
	})
	_, err = clitest.ExecuteCommand(newRootCommand(), "session", "list", "--server", explicit.URL, "--json")
	require.NoError(t, err)
	assert.Positive(t, explicitHits.Load())
	clitest.AssertNoLocalSessionsDB(t, dir)
}

func TestSavedRemoteExportAndEmptyURLStayLocal(t *testing.T) {
	clitest.IsolateDirectCLISources(t)
	dir := clitest.NewAgentDataDir(t)
	clitest.ClearSavedRemoteEnv(t)
	src := filepath.Join(dir, "session.jsonl")
	const body = "{\"type\":\"user\",\"content\":\"local\"}\n"
	require.NoError(t, os.WriteFile(src, []byte(body), 0o600))
	daemontest.SeedSessionWithOpts(t, dir, "local-session", "local", func(s *db.Session) { s.FilePath = &src })
	hub, hits := clitest.CountingHub(t, nil)
	clitest.WriteTestConfig(t, dir, "[remote]\nurl='"+hub.URL+"'\ncredential_provider=['missing-helper']\n")
	out, err := clitest.ExecuteCommand(newRootCommand(), "session", "export", "local-session")
	require.NoError(t, err)
	assert.Equal(t, body, out)
	t.Setenv("AGENTSVIEW_REMOTE_URL", "")
	out, err = clitest.ExecuteCommand(newRootCommand(), "session", "list", "--json")
	require.NoError(t, err)
	assert.Contains(t, out, "local-session")
	assert.Zero(t, hits.Load())
}
