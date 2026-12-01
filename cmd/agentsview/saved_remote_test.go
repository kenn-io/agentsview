package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

func TestRemoteReadRejectsConflictingLocalAndServer(t *testing.T) {
	newAgentDataDir(t)
	_, err := executeCommand(newRootCommand(), "session", "list", "--local", "--server", "http://127.0.0.1:1")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--local")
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
	assert.Contains(t, out, "hosted reader endpoint")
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
