package main

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	oapiruntime "github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/service"
)

func TestRemoteReadSessionList(t *testing.T) {
	dir := newAgentDataDir(t)
	seedSession(t, dir, "local-session", "local")
	t.Setenv("AGENTSVIEW_REMOTE_URL", "")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "")
	t.Setenv("AGENTSVIEW_SERVER_TOKEN", "")
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/sessions" {
			calls++
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sessions":[{"id":"remote-session","project":"remote","agent":"claude"}],"total":1}`))
	}))
	defer server.Close()
	writeTestConfig(t, dir, "[remote]\nurl = '"+server.URL+"'\n")
	out, err := executeCommand(newRootCommand(), "session", "list", "--json")
	require.NoError(t, err)
	got := decodeCLIJSON[cliSessionList](t, out)
	require.Len(t, got.Sessions, 1)
	assert.Equal(t, "remote-session", got.Sessions[0]["id"])
	assert.Equal(t, 1, calls)
}

func TestRemoteReadRejectsUnsafeURL(t *testing.T) {
	dir := newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_REMOTE_URL", "")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "")
	endpoint := url.URL{Scheme: "http", Host: "127.0.0.1:1", User: url.UserPassword("user", "password")}
	writeTestConfig(t, dir, "[remote]\nurl = '"+endpoint.String()+"'\n")
	_, err := executeCommand(newRootCommand(), "session", "list", "--json")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "credentials")
}

func TestRemoteReadCredential(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture relies on POSIX permission bits Windows does not enforce")
	}
	dir := newAgentDataDir(t)
	require.NoError(t, os.Chmod(dir, 0o700))
	token := filepath.Join(dir, "token")
	require.NoError(t, os.WriteFile(token, []byte("remote-secret\n"), 0o600))
	t.Setenv("AGENTSVIEW_REMOTE_URL", "")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "")
	t.Setenv("AGENTSVIEW_SERVER_TOKEN", "wrong-secret")
	var authorization string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization = r.Header.Get("Authorization")
		http.Error(w, "unavailable", http.StatusInternalServerError)
	}))
	defer origin.Close()
	writeTestConfig(t, dir, "[remote]\nurl = '"+origin.URL+"'\ntoken_file = 'token'\n")
	_, err := executeCommand(newRootCommand(), "session", "list", "--json")
	require.Error(t, err)
	assert.Equal(t, "Bearer remote-secret", authorization)
}

func TestRemoteReadSessionGet(t *testing.T) {
	dir := newAgentDataDir(t)
	seedSession(t, dir, "local-session", "local")
	t.Setenv("AGENTSVIEW_REMOTE_URL", "")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "")
	t.Setenv("AGENTSVIEW_SERVER_TOKEN", "")
	server, requests := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "remote-session"})
	writeTestConfig(t, dir, "[remote]\nurl = '"+server.URL+"'\n")
	out, err := executeCommand(newRootCommand(), "session", "get", "remote-session", "--json")
	require.NoError(t, err)
	assert.Contains(t, out, "remote-session")
	assert.Contains(t, requests.RequestPath, "/api/v1/sessions/remote-session")
}

func TestRemoteReadRecall(t *testing.T) {
	dir := newAgentDataDir(t)
	seedSession(t, dir, "local-session", "local")
	t.Setenv("AGENTSVIEW_REMOTE_URL", "")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "")
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		assert.Equal(t, "/api/v1/recall/entries", r.URL.Path)
		writeJSONResponse(w, `{"entries":[],"trusted_only":false}`)
	}))
	defer server.Close()
	writeTestConfig(t, dir, "[remote]\nurl = '"+server.URL+"'\n")
	_, err := executeCommand(newRootCommand(), "recall", "list", "--json")
	require.NoError(t, err)
	assert.Equal(t, 1, hits)
}

func TestRemoteReadMCP(t *testing.T) {
	dir := newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_REMOTE_URL", "")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "")
	t.Setenv("AGENTSVIEW_SERVER_TOKEN", "")
	hits := 0
	var closed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if closed.Load() {
			panic(http.ErrAbortHandler)
		}
		hits++
		switch strings.TrimPrefix(r.URL.Path, savedRemoteSecretPath) {
		case "/api/v1/version":
			writeJSONResponse(w, `{"api_version":4}`)
		case "/api/v1/sessions":
			writeJSONResponse(w, `{"sessions":[{"id":"remote-session","agent":"claude"}],"total":1}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	writeTestConfig(t, dir, "[remote]\nurl = '"+server.URL+savedRemoteSecretPath+"'\n")
	cmd := newMCPCommand()
	cmd.SetContext(t.Context())
	svc, cleanup, err := resolveMCPService(cmd)
	require.NoError(t, err)
	defer cleanup()
	result, err := svc.List(t.Context(), service.ListFilter{Limit: 10})
	require.NoError(t, err)
	require.Len(t, result.Sessions, 1)
	assert.Equal(t, "remote-session", result.Sessions[0].ID)
	assert.Equal(t, 2, hits)
	closed.Store(true)
	_, err = svc.List(t.Context(), service.ListFilter{Limit: 10})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "private-path-secret")
}

func TestRemoteReadDoctor(t *testing.T) {
	dir := newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_REMOTE_URL", "")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/version", r.URL.Path)
		writeJSONResponse(w, `{"api_version":4}`)
	}))
	defer server.Close()
	writeTestConfig(t, dir, "[remote]\nurl = '"+server.URL+"'\n")
	out, err := executeCommand(newRootCommand(), "doctor", "remote")
	require.NoError(t, err)
	assert.Contains(t, out, "[remote]")
	assert.Contains(t, out, "Probe: available")
}

func TestRemoteReadMemoryHookHidesServerPath(t *testing.T) {
	dir := newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_REMOTE_URL", "")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "")
	t.Setenv("AGENTSVIEW_MEMORY_MODE", "hosted-reader")
	t.Setenv("AGENTSVIEW_MEMORY_SERVER", "")
	t.Setenv("AGENTSVIEW_MEMORY_PG", "")
	t.Setenv("AGENTSVIEW_MEMORY_TARGET", "")
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	writeTestConfig(t, dir, "[remote]\nurl = '"+server.URL+"/private-path'\n")
	out, err := executeCommand(newRootCommand(), "memory", "session-start", "--hook")
	require.NoError(t, err)
	assert.Contains(t, out, "agentsview memory hook: hosted reader endpoint: cannot reach server")
	assert.NotContains(t, out, "private-path")
}

func TestRemoteReadDoctorRejectsConflictingTargets(t *testing.T) {
	newAgentDataDir(t)
	_, err := executeCommand(newRootCommand(), "doctor", "remote", "--server", "http://127.0.0.1:1", "--pg")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "mutually exclusive")
}

// runSavedRemoteCLI runs the public CLI boundary: execution, classification
// and the diagnostic writer, exactly as main does.
func runSavedRemoteCLI(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := 0
	if err := executeCLIWithLegacyFlagCompat(args, &stdout, &stderr); err != nil {
		code = reportCLIError(err, &stderr)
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

// countingHub counts every request so a test can prove nothing was dispatched.
func countingHub(t *testing.T, handler http.HandlerFunc) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if handler != nil {
			handler(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server, &hits
}

func TestSavedRemoteSelectorConflictRefusedBeforeDispatch(t *testing.T) {
	isolateDirectCLISources(t)
	dir := newAgentDataDir(t)
	clearSavedRemoteEnv(t)
	hub, hits := countingHub(t, nil)
	// Unparseable configuration and an unreadable credential prove the conflict
	// is refused before either is read.
	writeTestConfig(t, dir, "[remote\nurl = '"+hub.URL+"'\n")
	missingToken := filepath.Join(dir, "missing-token")
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"session read with server and token", []string{"session", "list", "--local", "--server", hub.URL, "--server-token-file", missingToken}},
		{"session read with pg false", []string{"session", "list", "--local", "--pg=false"}},
		{"recall read", []string{"recall", "list", "--local", "--server", hub.URL}},
		{"insight read", []string{"insight", "list", "--local", "--server", hub.URL}},
		{"mcp server", []string{"mcp", "--local", "--server", hub.URL}},
		{"doctor remote", []string{"doctor", "remote", "--local", "--server", hub.URL}},
	} {
		formats := []string{"human", "json"}
		if tc.args[0] == "mcp" || tc.args[0] == "doctor" {
			formats = formats[:1]
		}
		for _, format := range formats {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				args := tc.args
				if format == "json" && tc.args[0] != "mcp" && tc.args[0] != "doctor" {
					args = append(slices.Clone(args), "--json")
				}
				stdout, stderr, code := runSavedRemoteCLI(t, args...)
				assert.Equal(t, cliUsageExitCode, code, stderr)
				assert.Empty(t, stdout)
				assert.Contains(t, stderr, "--local cannot be combined with --server or --pg")
				assert.NotContains(t, stderr, "config.toml")
				assert.NotContains(t, stderr, "server-token-file")
				assert.Zero(t, hits.Load())
			})
		}
	}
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
		{name: "saved target refuses orphan on insight", saved: true, args: []string{"insight", "list", "--server-token-file", "missing", "--json"}, wantError: "--server-token-file requires --server"},
		{name: "local ignores unused credential", saved: true, args: []string{"session", "list", "--local", "--server-token-file", "missing", "--json"}, wantLocal: true},
		{name: "pg choice remains actionable", saved: true, args: []string{"session", "list", "--pg", "--server-token-file", "missing"}, wantError: "pg url not configured"},
		{name: "no saved target keeps local contract", args: []string{"session", "list", "--server-token-file", "missing", "--json"}, wantLocal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDirectCLISources(t)
			dir := newAgentDataDir(t)
			seedSession(t, dir, "local-session", "local")
			clearSavedRemoteEnv(t)
			t.Setenv("AGENTSVIEW_PG_URL", "")
			hub, hits := countingHub(t, nil)
			if tc.saved {
				writeTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\ntoken_file = 'also-missing'\n")
			}
			stdout, stderr, code := runSavedRemoteCLI(t, tc.args...)
			assert.Zero(t, hits.Load())
			assert.NotContains(t, stderr, "reading --server-token-file")
			assert.NotContains(t, stderr, "cannot use secret file")
			if tc.wantLocal {
				require.Zero(t, code, stderr)
				got := decodeCLIJSON[cliSessionList](t, stdout)
				require.Len(t, got.Sessions, 1)
				assert.Equal(t, "local-session", got.Sessions[0]["id"])
				return
			}
			if tc.name == "pg choice remains actionable" {
				assert.NotZero(t, code)
			} else {
				assert.Equal(t, cliUsageExitCode, code)
			}
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, tc.wantError)
		})
	}
}

const savedRemoteSecretPath = "/private-path-secret"

// TestSavedRemotePublicErrorsHidePathAndBody drives each saved-target read
// through the real diagnostic writer, human and JSON, and checks that neither
// the saved URL's path nor a response body reaches the user.
func TestSavedRemotePublicErrorsHidePathAndBody(t *testing.T) {
	failures := []struct {
		name, kind, message string
		code                int
		status              int
		body                string
		closed              bool
	}{
		{name: "unreachable", closed: true, code: cliUnavailableExitCode, kind: "unavailable", message: "cannot reach server"},
		{name: "unauthorized", status: http.StatusUnauthorized, body: `{"error":"private-response"}`, code: 1, kind: "authentication", message: "server rejected authentication"},
		{name: "forbidden policy", status: http.StatusForbidden, body: `{"error":"private-response"}`, code: 1, kind: "forbidden", message: "server refused the request"},
		{name: "server error", status: http.StatusInternalServerError, body: `{"error":"private-response"}`, code: 1, kind: "error", message: "server error (HTTP 500)"},
		{name: "plain bad request", status: http.StatusBadRequest, body: "private-response", code: cliValidationExitCode, kind: "validation", message: "server rejected the request"},
		{name: "actionable recall validation", status: http.StatusBadRequest, body: `{"error":"invalid recall cursor"}`, code: cliValidationExitCode, kind: "validation", message: "invalid recall cursor"},
		{name: "short json bad request", status: http.StatusBadRequest, body: `{"error":"private-response"}`, code: cliValidationExitCode, kind: "validation", message: "server rejected the request"},
	}
	commands := [][]string{
		{"session", "list"},
		{"session", "get", "codex:x"},
		{"session", "messages", "codex:x"},
		{"recall", "list"},
		{"insight", "list"},
		{"insight", "get", "7"},
	}
	for _, failure := range failures {
		for _, command := range commands {
			if failure.name == "actionable recall validation" && command[0] != "recall" {
				continue
			}
			if (command[1] == "get" || command[1] == "messages") && failure.name != "server error" {
				continue
			}
			for _, format := range []string{"human", "json"} {
				t.Run(failure.name+"/"+strings.Join(command, " ")+"/"+format, func(t *testing.T) {
					isolateDirectCLISources(t)
					dir := newAgentDataDir(t)
					clearSavedRemoteEnv(t)
					hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if strings.HasPrefix(failure.body, "{") {
							w.Header().Set("Content-Type", "application/json")
						}
						w.WriteHeader(failure.status)
						_, _ = w.Write([]byte(failure.body))
					}))
					if failure.closed {
						hub.Close()
					} else {
						t.Cleanup(hub.Close)
					}
					writeTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+savedRemoteSecretPath+"'\n")
					args := slices.Clone(command)
					if failure.name == "actionable recall validation" {
						args = append(args, "--cursor", "bad")
					}
					if format == "json" {
						args = append(args, "--json")
					}
					stdout, stderr, code := runSavedRemoteCLI(t, args...)
					assert.Equal(t, failure.code, code, stderr)
					assert.Empty(t, stdout)
					assert.NotContains(t, stderr, "private-path-secret")
					assert.NotContains(t, stderr, "private-response")
					if format == "json" {
						var diagnostic struct {
							Error   string `json:"error"`
							Message string `json:"message"`
						}
						require.NoError(t, json.Unmarshal([]byte(stderr), &diagnostic), stderr)
						assert.Equal(t, failure.kind, diagnostic.Error)
						assert.Equal(t, failure.message, diagnostic.Message)
					} else {
						assert.Contains(t, stderr, failure.message)
					}
				})
			}
		}
	}
}

func TestSavedRemoteDoctorHidesPath(t *testing.T) {
	isolateDirectCLISources(t)
	dir := newAgentDataDir(t)
	clearSavedRemoteEnv(t)
	hub := httptest.NewServer(http.NotFoundHandler())
	hub.Close()
	writeTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+savedRemoteSecretPath+"'\n")
	stdout, stderr, code := runSavedRemoteCLI(t, "doctor", "remote")
	assert.Equal(t, cliUnavailableExitCode, code)
	assert.Contains(t, stdout, "/REDACTED")
	assert.Contains(t, stderr, "cannot reach server")
	assert.NotContains(t, stdout+stderr, "private-path-secret")
}

func TestSavedRemoteUsageBatchErrorsUseCLIPresentation(t *testing.T) {
	for _, format := range []string{"human", "json"} {
		t.Run(format, func(t *testing.T) {
			isolateDirectCLISources(t)
			dir := newAgentDataDir(t)
			clearSavedRemoteEnv(t)
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"private-response"}`))
			}))
			t.Cleanup(hub.Close)
			writeTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+savedRemoteSecretPath+"'\n")
			args := []string{"session", "usage-batch", "codex:a", "codex:b", "--own-only"}
			if format == "json" {
				args = append(args, "--json")
			}
			stdout, stderr, code := runSavedRemoteCLI(t, args...)
			require.Zero(t, code, stderr)
			assert.NotContains(t, stdout+stderr, "private-path-secret")
			assert.NotContains(t, stdout+stderr, "private-response")
			if format == "json" {
				got := decodeCLIJSON[sessionUsageBatchOutput](t, stdout)
				require.Len(t, got.Results, 2)
				for _, result := range got.Results {
					assert.Equal(t, tokenUseExitErr, result.ExitCode)
					assert.Equal(t, "server error (HTTP 500)", result.Error)
				}
			} else {
				assert.Equal(t, 2, strings.Count(stdout, "server error (HTTP 500)"), stdout)
			}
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
			dir := newAgentDataDir(t)
			clearSavedRemoteEnv(t)
			var bodies []map[string]any
			hub, _ := countingHub(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/version" {
					writeJSONResponse(w, `{"api_version":4}`)
					return
				}
				if !assert.Equal(t, "/api/v1/recall/query", r.URL.Path) {
					http.NotFound(w, r)
					return
				}
				var body map[string]any
				assert.NoError(t, json.UnmarshalRead(r.Body, &body))
				bodies = append(bodies, body)
				writeJSONResponse(w, `{"query_id":"q","entries":[],"trusted_only":true}`)
			})
			args := slices.Clone(tc.args)
			if tc.explicit {
				args = append(args, "--server", hub.URL)
			} else {
				writeTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\n")
			}
			_, stderr, code := runSavedRemoteCLI(t, args...)
			require.Zero(t, code, stderr)
			require.Len(t, bodies, 1)
			assert.Equal(t, tc.want, bodies[0]["skip_recording"] == true)
		})
	}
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
		wantErr    string
	}{
		{name: "explicit mode prefers memory server env", args: []string{"--mode", "hosted-reader"}, env: map[string]string{"AGENTSVIEW_MEMORY_SERVER": "https://memory.example"}, wantServer: "https://memory.example", wantMode: memoryModeHostedReader},
		{name: "environment mode prefers memory server env", env: map[string]string{"AGENTSVIEW_MEMORY_MODE": "hosted-reader", "AGENTSVIEW_MEMORY_SERVER": "https://memory.example"}, wantServer: "https://memory.example", wantMode: memoryModeHostedReader},
		{name: "explicit server wins over env and saved", args: []string{"--mode", "hosted-reader", "--server", "https://flag.example"}, env: map[string]string{"AGENTSVIEW_MEMORY_SERVER": "https://memory.example"}, wantServer: "https://flag.example", wantMode: memoryModeHostedReader},
		{name: "explicit mode without env uses saved", args: []string{"--mode", "hosted-reader"}, wantServer: "https://hub.example", wantMode: memoryModeHostedReader},
		{name: "environment mode without target env uses saved", env: map[string]string{"AGENTSVIEW_MEMORY_MODE": "hosted-reader"}, wantServer: "https://hub.example", wantMode: memoryModeHostedReader},
		{name: "local mode ignores memory server env and saved target", args: []string{"--mode", "local"}, env: map[string]string{"AGENTSVIEW_MEMORY_SERVER": "https://memory.example"}, wantMode: memoryModeLocal},
		{name: "explicit mode prefers named memory pg target", args: []string{"--mode", "hosted-reader"}, env: map[string]string{"AGENTSVIEW_MEMORY_PG": "true", "AGENTSVIEW_MEMORY_TARGET": "team"}, wantMode: memoryModeHostedReader, wantPG: true, wantTarget: "team"},
		{name: "explicit pg flag wins over memory server env", args: []string{"--mode", "hosted-reader", "--pg"}, env: map[string]string{"AGENTSVIEW_MEMORY_SERVER": "https://memory.example"}, wantMode: memoryModeHostedReader, wantPG: true},
		{name: "explicit contributor ignores memory target env", args: []string{"--mode", "hosted-contributor"}, env: map[string]string{"AGENTSVIEW_MEMORY_TARGET": "team"}, wantMode: memoryModeHostedContributor},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := newAgentDataDir(t)
			clearSavedRemoteEnv(t)
			for name, value := range tc.env {
				t.Setenv(name, value)
			}
			writeTestConfig(t, dir, "[remote]\nurl = 'https://hub.example'\n")
			original := runMemorySessionStart
			t.Cleanup(func() { runMemorySessionStart = original })
			var got memorySessionStartRequest
			runMemorySessionStart = func(_ context.Context, req memorySessionStartRequest) error { got = req; return nil }
			_, err := executeCommand(newRootCommand(), append([]string{"memory", "session-start"}, tc.args...)...)
			require.NoError(t, err)
			assert.Equal(t, tc.wantMode, got.Mode)
			assert.Equal(t, tc.wantServer, got.Server)
			assert.Equal(t, tc.wantPG, got.PG)
			assert.Equal(t, tc.wantTarget, got.Target)
		})
	}
}

func TestSavedRemoteRecallRefusesServerThatWouldRecord(t *testing.T) {
	isolateDirectCLISources(t)
	dir := newAgentDataDir(t)
	clearSavedRemoteEnv(t)
	queries := 0
	hub, _ := countingHub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/version" {
			writeJSONResponse(w, `{"api_version":3}`)
			return
		}
		queries++
		writeJSONResponse(w, `{"query_id":"q","entries":[],"trusted_only":true}`)
	})
	writeTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\n")
	stdout, stderr, code := runSavedRemoteCLI(t, "recall", "query", "needle", "--json")
	assert.NotZero(t, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "does not support non-recording recall queries")
	assert.Zero(t, queries)
}

func TestRemoteReadSessionUsageDoesNotSync(t *testing.T) {
	for _, tc := range []struct {
		name        string
		wait, newer bool
	}{{"plain", false, false}, {"wait", true, false}, {"newer", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDirectCLISources(t)
			dir := newAgentDataDir(t)
			clearSavedRemoteEnv(t)
			spec := remoteUsageSpec{canonicalID: "remote-session"}
			if tc.newer {
				spec.apiVersion = server.APIVersion + 1
			}
			handler, requests := newRemoteUsageHandler(t, spec)
			statusCalls := 0
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/sync/status" {
					statusCalls++
					if statusCalls == 1 {
						writeJSONResponse(w, `{"startup_pending":true}`)
					} else {
						writeJSONResponse(w, `{"startup_pending":false}`)
					}
					return
				}
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(hub.Close)
			writeTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\n")
			args := []string{"session", "usage", "remote-session"}
			if tc.wait {
				args = append(args, "--wait")
			}
			cmd := sessionUsageCommand(t, args...)
			cmd.SetContext(t.Context())
			out, code, err := sessionUsageDataForCommand(cmd, "remote-session")
			if tc.newer {
				require.ErrorContains(t, err, "newer than this client supports")
				assert.Equal(t, []string{"/api/v1/version"}, requests.RequestPath)
				stdout, stderr, exit := runSavedRemoteCLI(t, "session", "usage", "remote-session", "--wait", "--json")
				assert.NotZero(t, exit)
				assert.Empty(t, stdout)
				assert.Contains(t, stderr, "newer than this client supports")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, out)
			assert.Equal(t, tokenUseExitOK, code)
			assert.Equal(t, 42, out.TotalOutputTokens)
			if tc.wait {
				assert.GreaterOrEqual(t, statusCalls, 2)
			}
			assert.NotContains(t, requests.RequestPath, "/api/v1/sync")
			assert.NotContains(t, requests.RequestPath, "/api/v1/sessions/sync")
		})
	}
}

// TestSavedRemoteInsightMalformedOKHidesResponseKey answers insight reads with
// a 200 body whose decoder error path names a response key. A saved target's
// diagnostic shows neither the key nor the decoder's offsets and keeps the
// typed decoder error; an explicit target keeps the decoder's full text.
func TestSavedRemoteInsightMalformedOKHidesResponseKey(t *testing.T) {
	const key = "private-key"
	for _, tc := range []struct {
		name    string
		args    []string
		body    string
		message string
		path    string
	}{
		{name: "list", args: []string{"insight", "list"}, body: `{"insights":[{"` + key + `" 1}]}`, message: "decoding insight list: response could not be decoded", path: "/insights/0/" + key},
		{name: "get", args: []string{"insight", "get", "7"}, body: `{"` + key + `" 1}`, message: "decoding insight: response could not be decoded", path: "/" + key},
	} {
		for _, target := range []string{"saved", "explicit"} {
			for _, format := range []string{"human", "json"} {
				t.Run(tc.name+"/"+target+"/"+format, func(t *testing.T) {
					isolateDirectCLISources(t)
					dir := newAgentDataDir(t)
					clearSavedRemoteEnv(t)
					hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						w.Header().Set("Content-Type", "application/json")
						_, _ = w.Write([]byte(tc.body))
					}))
					t.Cleanup(hub.Close)
					args := slices.Clone(tc.args)
					if target == "saved" {
						writeTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\n")
					} else {
						args = append(args, "--server", hub.URL)
					}
					if format == "json" {
						args = append(args, "--json")
					}

					var stdout, stderr bytes.Buffer
					err := executeCLIWithLegacyFlagCompat(args, &stdout, &stderr)
					require.Error(t, err)
					_, syntax := errors.AsType[*jsontext.SyntacticError](err)
					assert.True(t, syntax, "typed decoder error survives presentation: %v", err)
					assert.Equal(t, 1, reportCLIError(err, &stderr))
					assert.Empty(t, stdout.String())
					if target == "saved" {
						assert.Contains(t, stderr.String(), tc.message)
						assert.NotContains(t, stderr.String(), key)
						assert.NotContains(t, stderr.String(), "offset")
					} else {
						assert.Contains(t, stderr.String(), tc.path)
					}
				})
			}
		}
	}
}

// TestDecodeInsightResponseKeepsReadFailures proves a saved target's body read
// failure, such as a canceled request, keeps its own cause and text.
func TestDecodeInsightResponseKeepsReadFailures(t *testing.T) {
	ctx := context.WithValue(t.Context(), savedRemoteKey{}, config.RemoteConfig{URL: "https://hub.example"})
	var result insightListResponse
	err := decodeInsightResponse(ctx, io.MultiReader(strings.NewReader(`{"insights":[`), failingReader{context.Canceled}), "insight list", &result)
	require.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, err.Error(), "context canceled")
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

// TestSavedRemoteSyncStatusMalformedOKHidesResponseText polls sync status, as
// session usage --wait does, against a 200 answer the generated client cannot
// decode. A saved target's error names neither the response's key nor the
// decoder's detail and keeps the typed decode error; an explicit target keeps
// the decoder's full text.
func TestSavedRemoteSyncStatusMalformedOKHidesResponseText(t *testing.T) {
	t.Setenv("AGENTSVIEW_SIGNING_URL", "")
	const key = "private-key"
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"startup_pending":"` + key + `"}`))
	}))
	t.Cleanup(hub.Close)
	base := hub.URL + "/private-path"

	saved := context.WithValue(t.Context(), savedRemoteKey{}, config.RemoteConfig{URL: base})
	_, _, _, _, _, err := httpSessionSyncStatus(saved, base, "")
	require.Error(t, err)
	assert.Equal(t, "GET request: HTTP 200: response could not be decoded", err.Error())
	decode, ok := errors.AsType[*oapiruntime.ResponseDecodeError](err)
	require.True(t, ok, "typed decode error survives wrapping")
	assert.Equal(t, http.StatusOK, decode.StatusCode)

	_, _, _, _, _, err = httpSessionSyncStatus(t.Context(), base, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "startup_pending", "explicit targets keep the decoder's text")
}
