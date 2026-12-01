package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func TestRemoteReadLocalOverride(t *testing.T) {
	dir := newAgentDataDir(t)
	seedSession(t, dir, "local-session", "local")
	t.Setenv("AGENTSVIEW_REMOTE_URL", "")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "")
	writeTestConfig(t, dir, "[remote]\nurl = 'https://hub.example'\ntoken_file = 'missing'\n")
	out, err := executeCommand(newRootCommand(), "session", "list", "--local", "--json")
	require.NoError(t, err)
	got := decodeCLIJSON[cliSessionList](t, out)
	require.Len(t, got.Sessions, 1)
	assert.Equal(t, "local-session", got.Sessions[0]["id"])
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

func TestRemoteReadCredentialAndRedirect(t *testing.T) {
	dir := newAgentDataDir(t)
	require.NoError(t, os.Chmod(dir, 0700))
	token := filepath.Join(dir, "token")
	require.NoError(t, os.WriteFile(token, []byte("remote-secret\n"), 0600))
	t.Setenv("AGENTSVIEW_REMOTE_URL", "")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "")
	t.Setenv("AGENTSVIEW_SERVER_TOKEN", "wrong-secret")
	redirected := 0
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected++ }))
	defer destination.Close()
	var authorization string
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization = r.Header.Get("Authorization")
		http.Redirect(w, r, destination.URL, http.StatusFound)
	}))
	defer origin.Close()
	writeTestConfig(t, dir, "[remote]\nurl = '"+origin.URL+"'\ntoken_file = 'token'\n")
	_, err := executeCommand(newRootCommand(), "session", "list", "--json")
	require.Error(t, err)
	assert.Equal(t, "Bearer remote-secret", authorization)
	assert.Zero(t, redirected)
}

func TestRemoteReadInsightNotFound(t *testing.T) {
	dir := newAgentDataDir(t)
	seedSession(t, dir, "local-session", "local")
	t.Setenv("AGENTSVIEW_REMOTE_URL", "")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "")
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		assert.Equal(t, "/api/v1/insights/7", r.URL.Path)
		http.NotFound(w, r)
	}))
	defer server.Close()
	writeTestConfig(t, dir, "[remote]\nurl = '"+server.URL+"'\n")
	_, err := executeCommand(newRootCommand(), "insight", "get", "7")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "insight 7 not found")
	assert.Equal(t, 1, requests)
}

func TestRemoteReadSessionUsageDoesNotSync(t *testing.T) {
	dir := newAgentDataDir(t)
	seedSession(t, dir, "local-session", "local")
	t.Setenv("AGENTSVIEW_REMOTE_URL", "")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "")
	t.Setenv("AGENTSVIEW_SERVER_TOKEN", "")
	server, requests := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "remote-session"})
	writeTestConfig(t, dir, "[remote]\nurl = '"+server.URL+"'\n")
	cmd := sessionUsageCommand(t, "session", "usage", "remote-session")
	cmd.SetContext(t.Context())
	out, code, err := sessionUsageDataForCommand(cmd, "remote-session")
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, tokenUseExitOK, code)
	assert.Equal(t, 42, out.TotalOutputTokens)
	assert.NotContains(t, requests.RequestPath, "/api/v1/sessions/sync")
	assert.NotContains(t, requests.RequestPath, "/api/v1/sync")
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		switch r.URL.Path {
		case "/api/v1/version":
			writeJSONResponse(w, `{"api_version":4}`)
		case "/api/v1/sessions":
			writeJSONResponse(w, `{"sessions":[{"id":"remote-session","agent":"claude"}],"total":1}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	writeTestConfig(t, dir, "[remote]\nurl = '"+server.URL+"'\n")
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
}

func TestRemoteReadMemoryHostedReader(t *testing.T) {
	dir := newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_REMOTE_URL", "")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "")
	t.Setenv("AGENTSVIEW_MEMORY_MODE", "hosted-reader")
	t.Setenv("AGENTSVIEW_MEMORY_SERVER", "")
	t.Setenv("AGENTSVIEW_MEMORY_PG", "")
	t.Setenv("AGENTSVIEW_MEMORY_TARGET", "")
	writeTestConfig(t, dir, "[remote]\nurl = 'https://hub.example'\n")
	original := runMemorySessionStart
	t.Cleanup(func() { runMemorySessionStart = original })
	var got memorySessionStartRequest
	runMemorySessionStart = func(_ context.Context, req memorySessionStartRequest) error { got = req; return nil }
	_, err := executeCommand(newRootCommand(), "memory", "session-start")
	require.NoError(t, err)
	assert.Equal(t, memoryModeHostedReader, got.Mode)
	assert.Equal(t, "https://hub.example", got.Server)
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
	assert.NotContains(t, out, "private")
}

func TestRemoteReadInsightDoesNotExposeServerErrorBody(t *testing.T) {
	dir := newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_REMOTE_URL", "")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "private-response", http.StatusUnauthorized)
	}))
	defer server.Close()
	writeTestConfig(t, dir, "[remote]\nurl = '"+server.URL+"'\n")
	_, err := executeCommand(newRootCommand(), "insight", "get", "7")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "private-response")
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

func TestRemoteReadUsageWaitDoesNotStartSync(t *testing.T) {
	dir := newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_REMOTE_URL", "")
	t.Setenv("AGENTSVIEW_REMOTE_TOKEN_FILE", "")
	t.Setenv("AGENTSVIEW_SERVER_TOKEN", "")
	handler, requests := newRemoteUsageHandler(t, remoteUsageSpec{canonicalID: "remote-session"})
	statusCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	defer server.Close()
	writeTestConfig(t, dir, "[remote]\nurl = '"+server.URL+"'\n")
	cmd := sessionUsageCommand(t, "session", "usage", "remote-session", "--wait")
	cmd.SetContext(t.Context())
	out, code, err := sessionUsageDataForCommand(cmd, "remote-session")
	require.NoError(t, err)
	require.NotNil(t, out)
	assert.Equal(t, tokenUseExitOK, code)
	assert.GreaterOrEqual(t, statusCalls, 2)
	assert.NotContains(t, requests.RequestPath, "/api/v1/sync")
	assert.NotContains(t, requests.RequestPath, "/api/v1/sessions/sync")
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
	jsonl := filepath.Join(dir, "accepted.jsonl")
	require.NoError(t, os.WriteFile(jsonl, []byte("{}\n"), 0o600))
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"session read with server", []string{"session", "list", "--local", "--server", hub.URL}},
		{"session read with pg", []string{"session", "list", "--local", "--pg"}},
		{"session read with pg false", []string{"session", "list", "--local", "--pg=false"}},
		{"session sync", []string{"session", "sync", "codex:x", "--local", "--server", hub.URL, "--server-token-file", missingToken}},
		{"session usage batch", []string{"session", "usage-batch", "codex:x", "--local", "--server", hub.URL}},
		{"session watch", []string{"session", "watch", "codex:x", "--local", "--server", hub.URL}},
		{"recall read", []string{"recall", "list", "--local", "--server", hub.URL}},
		{"recall import", []string{"recall", "import", jsonl, "--local", "--server", hub.URL}},
		{"insight read", []string{"insight", "list", "--local", "--server", hub.URL}},
		{"insight generate", []string{"insight", "generate", "--local", "--server", hub.URL}},
		{"mcp server", []string{"mcp", "--local", "--server", hub.URL}},
		{"mcp pg", []string{"mcp", "--local", "--pg"}},
		{"doctor remote", []string{"doctor", "remote", "--local", "--server", hub.URL}},
	} {
		for _, format := range []string{"human", "json"} {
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
		{name: "no saved target keeps local contract", args: []string{"session", "list", "--server-token-file", "missing", "--json"}, wantLocal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDirectCLISources(t)
			dir := newAgentDataDir(t)
			seedSession(t, dir, "local-session", "local")
			clearSavedRemoteEnv(t)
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
			assert.Equal(t, cliUsageExitCode, code)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, tc.wantError)
		})
	}
}

func TestSavedRemoteOrphanTokenFileKeepsPGChoice(t *testing.T) {
	isolateDirectCLISources(t)
	dir := newAgentDataDir(t)
	clearSavedRemoteEnv(t)
	t.Setenv("AGENTSVIEW_PG_URL", "")
	hub, hits := countingHub(t, nil)
	writeTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\n")
	_, stderr, code := runSavedRemoteCLI(t, "session", "list", "--pg", "--server-token-file", "missing")
	assert.NotZero(t, code)
	assert.Contains(t, stderr, "pg url not configured")
	assert.Zero(t, hits.Load())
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
		{name: "short json bad request", status: http.StatusBadRequest, body: `{"error":"private-response"}`, code: cliValidationExitCode, kind: "validation", message: "server rejected the request"},
		{name: "path-only secret in bad request", status: http.StatusBadRequest, body: `{"error":"private-path-secret"}`, code: cliValidationExitCode, kind: "validation", message: "server rejected the request"},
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

func TestSavedRemoteValidationKeepsActionableMessage(t *testing.T) {
	isolateDirectCLISources(t)
	dir := newAgentDataDir(t)
	clearSavedRemoteEnv(t)
	hub, _ := countingHub(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid recall cursor"}`))
	})
	writeTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\n")
	_, stderr, code := runSavedRemoteCLI(t, "recall", "list", "--cursor", "bad", "--json")
	assert.Equal(t, cliValidationExitCode, code)
	var diagnostic struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	require.NoError(t, json.Unmarshal([]byte(stderr), &diagnostic), stderr)
	assert.Equal(t, "validation", diagnostic.Error)
	assert.Equal(t, "invalid recall cursor", diagnostic.Message)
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
	for _, tc := range []struct {
		name, message string
		closed        bool
		status        int
	}{
		{name: "network", closed: true, message: "cannot reach server"},
		{name: "status", status: http.StatusInternalServerError, message: "server error (HTTP 500)"},
		{name: "authentication", status: http.StatusUnauthorized, message: "server rejected authentication"},
	} {
		for _, format := range []string{"human", "json"} {
			t.Run(tc.name+"/"+format, func(t *testing.T) {
				isolateDirectCLISources(t)
				dir := newAgentDataDir(t)
				clearSavedRemoteEnv(t)
				hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(`{"error":"private-response"}`))
				}))
				if tc.closed {
					hub.Close()
				} else {
					t.Cleanup(hub.Close)
				}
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
						assert.Equal(t, tc.message, result.Error)
					}
				} else {
					assert.Equal(t, 2, strings.Count(stdout, tc.message), stdout)
				}
			})
		}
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

func TestSavedRemoteUsageRejectsNewerServer(t *testing.T) {
	isolateDirectCLISources(t)
	dir := newAgentDataDir(t)
	clearSavedRemoteEnv(t)
	hub, requests := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "codex:remote", apiVersion: server.APIVersion + 1})
	writeTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\n")
	stdout, stderr, code := runSavedRemoteCLI(t, "session", "usage", "codex:remote", "--json")
	assert.NotZero(t, code)
	assert.Empty(t, stdout)
	assert.Contains(t, stderr, "newer than this client supports")
	assert.Equal(t, []string{"/api/v1/version"}, requests.RequestPath)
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
		{name: "local mode ignores memory server env", args: []string{"--mode", "local"}, env: map[string]string{"AGENTSVIEW_MEMORY_SERVER": "https://memory.example"}, wantMode: memoryModeLocal},
		{name: "explicit mode prefers memory pg env", args: []string{"--mode", "hosted-reader"}, env: map[string]string{"AGENTSVIEW_MEMORY_PG": "true"}, wantMode: memoryModeHostedReader, wantPG: true},
		{name: "explicit mode prefers named memory pg target", args: []string{"--mode", "hosted-reader"}, env: map[string]string{"AGENTSVIEW_MEMORY_PG": "true", "AGENTSVIEW_MEMORY_TARGET": "team"}, wantMode: memoryModeHostedReader, wantPG: true, wantTarget: "team"},
		{name: "environment mode prefers memory pg env", env: map[string]string{"AGENTSVIEW_MEMORY_MODE": "hosted-reader", "AGENTSVIEW_MEMORY_PG": "true", "AGENTSVIEW_MEMORY_TARGET": "team"}, wantMode: memoryModeHostedReader, wantPG: true, wantTarget: "team"},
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

func TestSavedRemoteMCPErrorsHidePath(t *testing.T) {
	newAgentDataDir(t)
	clearSavedRemoteEnv(t)
	dir := os.Getenv("AGENTSVIEW_DATA_DIR")
	var closed atomic.Bool
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if closed.Load() {
			panic(http.ErrAbortHandler)
		}
		writeJSONResponse(w, `{"api_version":4}`)
	}))
	defer hub.Close()
	writeTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+savedRemoteSecretPath+"'\n")
	cmd := newMCPCommand()
	cmd.SetContext(t.Context())
	svc, cleanup, err := resolveMCPService(cmd)
	require.NoError(t, err)
	defer cleanup()
	closed.Store(true)
	_, err = svc.List(t.Context(), service.ListFilter{Limit: 10})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "private-path-secret")
	_, isURLError := errors.AsType[*url.Error](err)
	assert.True(t, isURLError, "keeps the transport error identity")
}

func TestSavedRemoteWhitespaceEnvKeepsSavedTarget(t *testing.T) {
	isolateDirectCLISources(t)
	dir := newAgentDataDir(t)
	seedSession(t, dir, "local-session", "local")
	clearSavedRemoteEnv(t)
	t.Setenv("AGENTSVIEW_REMOTE_URL", "   ")
	hub, hits := countingHub(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSONResponse(w, `{"sessions":[{"id":"remote-session","agent":"claude"}],"total":1}`)
	})
	writeTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\n")
	stdout, stderr, code := runSavedRemoteCLI(t, "session", "list", "--json")
	require.Zero(t, code, stderr)
	got := decodeCLIJSON[cliSessionList](t, stdout)
	require.Len(t, got.Sessions, 1)
	assert.Equal(t, "remote-session", got.Sessions[0]["id"])
	assert.Positive(t, hits.Load())
}

func TestSavedRemoteRecallRefusesServerThatWouldRecord(t *testing.T) {
	for _, command := range [][]string{{"recall", "query", "needle"}, {"recall", "brief", "needle"}} {
		t.Run(command[1], func(t *testing.T) {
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
			stdout, stderr, code := runSavedRemoteCLI(t, append(command, "--json")...)
			assert.NotZero(t, code)
			assert.Empty(t, stdout)
			assert.Contains(t, stderr, "does not support non-recording recall queries")
			assert.Zero(t, queries)
		})
	}
}

func TestSavedRemoteCompactionsKeepCredentialOnOrigin(t *testing.T) {
	isolateDirectCLISources(t)
	dir := newAgentDataDir(t)
	clearSavedRemoteEnv(t)
	t.Setenv("AGENTSVIEW_SERVER_TOKEN", "synthetic-secret")
	var leaked atomic.Int64
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Add(1)
		}
		writeJSONResponse(w, `{"api_version":20}`)
	}))
	defer other.Close()
	hub, _ := countingHub(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
	})
	writeTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\n")
	stdout, stderr, code := runSavedRemoteCLI(t, "session", "compactions", "--active-since", "2024-06-01T00:00:00Z", "--json")
	assert.NotZero(t, code)
	assert.Empty(t, stdout)
	assert.Zero(t, leaked.Load(), stderr)
}
