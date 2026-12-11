package server

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/chromehost"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/importer"
	"go.kenn.io/kit/stacktest"
)

func testChromeConnection(t *testing.T, srv *Server) (string, net.Conn) {
	t.Helper()
	// t.TempDir embeds the test and subtest names, which pushes the socket
	// past macOS's 104-byte path limit.
	dir, err := os.MkdirTemp("", "av") //nolint:usetesting // Keep the socket path below macOS's limit.
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	socket := filepath.Join(dir, "chrome", "host.sock")
	ctx, cancel := context.WithCancel(t.Context())
	// Stop the host before removing dir: its cleanup deletes the socket
	// directory, and Windows denies a second concurrent delete.
	t.Cleanup(func() {
		cancel()
		srv.chrome.shutdown()
	})
	require.NoError(t, srv.ServeChromeHost(ctx, socket))
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", socket)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.Eventually(t, func() bool { return srv.chrome.Connected() }, 5*time.Second, 10*time.Millisecond)
	return socket, conn
}

func readChromeRequest(t *testing.T, conn net.Conn) (string, string) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	body, err := chromehost.ReadFrame(conn)
	if timeout, ok := errors.AsType[net.Error](err); ok && timeout.Timeout() {
		stacktest.Dump(t)
	}
	require.NoError(t, err)
	var request struct {
		Version  int    `json:"version"`
		ID       string `json:"id"`
		Platform string `json:"platform"`
		Path     string `json:"path"`
	}
	require.NoError(t, json.Unmarshal(body, &request))
	require.NotEmpty(t, request.ID)
	require.Equal(t, chromehost.Version, request.Version)
	require.Equal(t, "claude-ai", request.Platform)
	return request.ID, request.Path
}

func writeChromeReply(t *testing.T, conn net.Conn, id string, status int, body string) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"version": chromehost.Version, "id": id, "status": status, "body": body})
	require.NoError(t, err)
	require.NoError(t, chromehost.WriteFrame(conn, payload))
}

func TestChromeHostSyncPrivateReplies(t *testing.T) {
	srv := testServer(t, 5*time.Second)
	_, conn := testChromeConnection(t, srv)
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/import/claude-ai/sync?browser=chrome", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		srv.mux.ServeHTTP(response, req)
	}()
	for i, fixture := range []struct{ path, file string }{
		{"/api/organizations", "organizations.json"},
		{"/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations_v2?limit=50&offset=0", "list_all.json"},
		{"/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations/22222222-2222-4222-8222-222222222222?tree=True&rendering_mode=messages&consistency=strong&render_all_tools=true&include_inline_comparison=true", "detail.json"},
		{"/api/organizations/11111111-1111-4111-8111-111111111111/chat_conversations/22222222-2222-4222-8222-222222222223?tree=True&rendering_mode=messages&consistency=strong&render_all_tools=true&include_inline_comparison=true", "detail.json"},
	} {
		id, path := readChromeRequest(t, conn)
		require.Equal(t, fixture.path, path)
		if i == 0 {
			second := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/import/claude-ai/sync?browser=chrome", nil)
			req.RemoteAddr = "127.0.0.1:1234"
			srv.mux.ServeHTTP(second, req)
			assert.Equal(t, http.StatusConflict, second.Code)
			assert.JSONEq(t, `{"code":"chrome_sync_running","error":"Chrome Sync is already running"}`, second.Body.String())
		}
		body, err := os.ReadFile(filepath.Join("../importer/testdata/claude_ai_sync", fixture.file))
		require.NoError(t, err)
		if strings.Contains(path, "22222222-2222-4222-8222-222222222223?") {
			body = []byte(strings.ReplaceAll(string(body), "22222222-2222-4222-8222-222222222222", "22222222-2222-4222-8222-222222222223"))
		}
		writeChromeReply(t, conn, id, 200, string(body))
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		require.FailNow(t, "Sync did not finish")
	}
	require.Equal(t, http.StatusOK, response.Code)
	assert.NotContains(t, response.Body.String(), "event: fetch")
	assert.NotContains(t, response.Body.String(), "Chosen reply")
	assert.NotContains(t, response.Body.String(), "Hello")
	var stats importer.ImportStats
	readImportEvents(t, response.Body, func(event, data string) {
		require.NotEqual(t, "error", event, data)
		if event == "done" {
			require.NoError(t, json.Unmarshal([]byte(data), &stats))
		}
	})
	assert.Equal(t, 2, stats.Imported)
}

func TestChromeHostAbsent(t *testing.T) {
	srv := testServer(t, 5*time.Second)
	response := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/import/claude-ai/sync?browser=chrome", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	srv.mux.ServeHTTP(response, req)
	assert.Equal(t, http.StatusConflict, response.Code)
	assert.JSONEq(t, `{"code":"chrome_host_required","error":"Run agentsview source chrome setup, restart AgentsView, and keep Chrome open, then Sync again"}`, response.Body.String())
}

func TestBrowserSyncRejectsUnknownPlatform(t *testing.T) {
	for _, platform := range []string{"claude", "codex", "unknown"} {
		t.Run(platform, func(t *testing.T) {
			srv := testServer(t, 5*time.Second)
			response := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/import/"+platform+"/sync?browser=chrome", nil)
			req.RemoteAddr = "127.0.0.1:1234"
			srv.mux.ServeHTTP(response, req)
			assert.Equal(t, http.StatusUnprocessableEntity, response.Code)
			assert.Contains(t, response.Body.String(), "unsupported sync platform: "+platform)
		})
	}
}

// Only Claude.ai has a client relay; other platforms sync through Chrome.
func TestBrowserSyncRequiresChromeWithoutRelay(t *testing.T) {
	srv := testServer(t, 5*time.Second)
	response := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/import/chatgpt/sync", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	srv.mux.ServeHTTP(response, req)
	assert.Equal(t, http.StatusBadRequest, response.Code)
	assert.Contains(t, response.Body.String(), "ChatGPT Sync requires browser=chrome")
}

func TestClaudeAISyncRefusesInvalidOrganizations(t *testing.T) {
	srv := testServer(t, 5*time.Second)
	srv.cfg.ClaudeAI = config.ClaudeAIConfig{Err: &config.ClaudeAIConfigError{Path: "config.toml", Key: "organizations", Reason: "expected an array of organization UUIDs"}}
	response := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/import/claude-ai/sync?browser=chrome", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	srv.mux.ServeHTTP(response, req)
	assert.Equal(t, http.StatusConflict, response.Code)
	assert.JSONEq(t, `{"code":"claude_ai_config_invalid","error":"config.toml has an invalid value for \"organizations\" under [agents.claude-ai]: expected an array of organization UUIDs. Claude.ai Sync stays off until this is fixed."}`, response.Body.String())
}

func TestClaudeAIChromeStatus(t *testing.T) {
	for _, tt := range []struct {
		name      string
		connected bool
		want      string
	}{
		{"disconnected", false, `{"connected":false}`},
		{"connected", true, `{"connected":true}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := testServer(t, 5*time.Second)
			if tt.connected {
				testChromeConnection(t, srv)
			}
			response := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/import/claude-ai/chrome", nil)
			req.RemoteAddr = "127.0.0.1:1234"
			srv.mux.ServeHTTP(response, req)
			assert.Equal(t, http.StatusOK, response.Code)
			assert.JSONEq(t, tt.want, response.Body.String())
		})
	}
}

func TestClaudeAIChromeStatusMissingProgram(t *testing.T) {
	srv := testServer(t, 5*time.Second)
	srv.cfg.DataDir = t.TempDir()
	program := filepath.Join(srv.cfg.DataDir, "agentsview")
	launcher := chromehost.LauncherPath(srv.cfg.DataDir)
	socket, err := chromehost.SocketPath(srv.cfg.DataDir)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(launcher), 0o700))
	require.NoError(t, os.WriteFile(launcher, []byte(chromehost.BuildLauncher(program, socket+"-old", runtime.GOOS)), 0o600))
	for _, tt := range []struct {
		existing bool
		want     string
	}{
		{false, `{"connected":false,"launcher_program_missing":true}`},
		{true, `{"connected":false}`},
	} {
		if tt.existing {
			require.NoError(t, os.WriteFile(program, nil, 0o600))
		}
		response := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/import/claude-ai/chrome", nil)
		req.RemoteAddr = "127.0.0.1:1234"
		srv.mux.ServeHTTP(response, req)
		assert.Equal(t, http.StatusOK, response.Code)
		assert.JSONEq(t, tt.want, response.Body.String())
	}
}

type chromeStatusStore struct {
	db.Store
	readOnly bool
}

func (s chromeStatusStore) ReadOnly() bool { return s.readOnly }

func TestClaudeAIChromeStatusArchiveChecks(t *testing.T) {
	for _, tt := range []struct {
		name     string
		readOnly bool
		want     string
	}{
		{"read only", true, "import not available in read-only mode"},
		{"non local archive", false, "sync requires a local archive"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := testServer(t, 5*time.Second)
			srv.db = chromeStatusStore{Store: srv.db, readOnly: tt.readOnly}
			response := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/import/claude-ai/chrome", nil)
			req.RemoteAddr = "127.0.0.1:1234"
			srv.mux.ServeHTTP(response, req)
			assert.Equal(t, http.StatusNotImplemented, response.Code)
			assert.Contains(t, response.Body.String(), tt.want)
		})
	}
}

func TestClaudeAIChromeSetup(t *testing.T) {
	for _, tt := range []struct {
		name     string
		opts     []Option
		readOnly bool
		status   int
		want     string
	}{
		{"folder", []Option{WithChromeSetup(func() (string, error) { return "/data/chrome/extension", nil })}, false, http.StatusOK, `"folder":"/data/chrome/extension"`},
		{"failed", []Option{WithChromeSetup(func() (string, error) { return "", errors.New("extension assets missing") })}, false, http.StatusInternalServerError, "extension assets missing"},
		{"unavailable", nil, false, http.StatusNotImplemented, "Chrome setup is not available from this server"},
		{"read only", []Option{WithChromeSetup(func() (string, error) { return "/data/chrome/extension", nil })}, true, http.StatusNotImplemented, "Chrome setup is not available from this server"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := testServer(t, 5*time.Second, tt.opts...)
			if tt.readOnly {
				srv.db = chromeStatusStore{Store: srv.db, readOnly: true}
			}
			response := httptest.NewRecorder()
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/import/claude-ai/chrome", nil)
			req.RemoteAddr = "127.0.0.1:1234"
			srv.mux.ServeHTTP(response, req)
			assert.Equal(t, tt.status, response.Code)
			assert.Contains(t, response.Body.String(), tt.want)
		})
	}
}

func TestChromeHostLocalOnly(t *testing.T) {
	for _, tt := range []struct {
		name, method, route, remote, forwarded, body string
		requireAuth                                  bool
		status                                       int
	}{
		{"remote auth", http.MethodPost, "/api/v1/import/claude-ai/sync?browser=chrome", "192.0.2.10:1234", "", "Chrome Sync requires a local connection", true, http.StatusForbidden},
		{"bind all", http.MethodPost, "/api/v1/import/claude-ai/sync?browser=chrome", "192.0.2.10:1234", "", "Chrome Sync requires a local connection", false, http.StatusForbidden},
		{"forwarded", http.MethodPost, "/api/v1/import/claude-ai/sync?browser=chrome", "127.0.0.1:1234", "for=192.0.2.10", "Chrome Sync requires a local connection", true, http.StatusForbidden},
		{"repeated browser", http.MethodPost, "/api/v1/import/claude-ai/sync?browser&browser=chrome", "192.0.2.10:1234", "", `expected value to be one of \"chrome\" (query.browser: true)`, true, http.StatusBadRequest},
		{"status", http.MethodGet, "/api/v1/import/claude-ai/chrome", "192.0.2.10:1234", "", "Chrome Sync requires a local connection", true, http.StatusForbidden},
		{"setup", http.MethodPost, "/api/v1/import/claude-ai/chrome", "192.0.2.10:1234", "", "Chrome Sync requires a local connection", true, http.StatusForbidden},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := testServer(t, 5*time.Second)
			srv.cfg.Host = "0.0.0.0"
			srv.cfg.RequireAuth = tt.requireAuth
			srv.cfg.AuthToken = "test-token"
			_, conn := testChromeConnection(t, srv)
			req := httptest.NewRequestWithContext(t.Context(), tt.method, tt.route, nil)
			req.RemoteAddr = tt.remote
			req.Host = "127.0.0.1:0"
			req.Header.Set("Origin", "http://127.0.0.1:0")
			req.Header.Set("Authorization", "Bearer test-token")
			req.Header.Set("Forwarded", tt.forwarded)
			response := httptest.NewRecorder()
			srv.Handler().ServeHTTP(response, req)
			assert.Equal(t, tt.status, response.Code)
			assert.Contains(t, response.Body.String(), tt.body)
			assert.True(t, srv.chrome.Connected())
			require.NoError(t, conn.SetReadDeadline(time.Now()))
			_, err := chromehost.ReadFrame(conn)
			require.Error(t, err)
			networkErr, ok := errors.AsType[net.Error](err)
			require.True(t, ok)
			assert.True(t, networkErr.Timeout(), "refused requests must not use Chrome")
		})
	}
}

func TestChromeHostIncompatibleReply(t *testing.T) {
	for _, reply := range []struct{ name, body string }{
		{"missing revision", `{"status":0,"error":"Unsupported Claude fetch path"}`},
		{"wrong revision", `{"version":3,"status":600,"body":"private"}`},
	} {
		t.Run(reply.name, func(t *testing.T) {
			srv := testServer(t, 5*time.Second)
			_, conn := testChromeConnection(t, srv)
			response := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/import/claude-ai/sync?browser=chrome", nil)
				req.RemoteAddr = "127.0.0.1:1234"
				srv.mux.ServeHTTP(response, req)
			}()
			id, path := readChromeRequest(t, conn)
			require.Equal(t, "/api/organizations", path)
			body, err := os.ReadFile("../importer/testdata/claude_ai_sync/organizations.json")
			require.NoError(t, err)
			writeChromeReply(t, conn, id, 200, string(body))
			id, path = readChromeRequest(t, conn)
			require.Contains(t, path, "/chat_conversations_v2?")
			body, err = os.ReadFile("../importer/testdata/claude_ai_sync/list_all.json")
			require.NoError(t, err)
			writeChromeReply(t, conn, id, 200, string(body))
			id, path = readChromeRequest(t, conn)
			require.Contains(t, path, "/chat_conversations/22222222-2222-4222-8222-222222222222?")
			payload := `{"id":"` + id + `",` + reply.body[1:]
			require.NoError(t, chromehost.WriteFrame(conn, []byte(payload)))
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				require.FailNow(t, "incompatible host did not stop Sync")
			}
			assert.Contains(t, response.Body.String(), "Restart AgentsView if you upgraded it, run agentsview source chrome setup, reload the extension at chrome://extensions, then Sync again.")
			assert.Contains(t, response.Body.String(), `"code":"chrome_host_update_required"`)
			assert.NotContains(t, response.Body.String(), "event: done")
			assert.NotContains(t, response.Body.String(), "private")
			stats, err := srv.db.GetStats(t.Context(), false, false)
			require.NoError(t, err)
			assert.Zero(t, stats.SessionCount)
		})
	}
}

func TestChromeHostDisconnect(t *testing.T) {
	for _, mode := range []string{"negative status", "status above 599", "EOF"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// Exercise reply handling without the Windows socket read/close race
				// documented in Go's net.TestCloseWrite (go.dev/issue/49352).
				serverConn, conn := net.Pipe()
				defer serverConn.Close()
				defer conn.Close()
				current := &chromeConnection{Conn: serverConn, pending: make(map[string]chan browserSyncResult)}
				host := &chromeHost{connection: current}
				go host.read(current)
				finished := make(chan error, 1)
				go func() { _, err := host.fetch(t.Context(), "claude-ai", "/api/organizations"); finished <- err }()
				_, path := readChromeRequest(t, conn)
				require.Equal(t, "/api/organizations", path)
				switch mode {
				case "negative status":
					writeChromeReply(t, conn, "ignored", -1, "[]")
				case "status above 599":
					writeChromeReply(t, conn, "ignored", 600, "[]")
				case "EOF":
					require.NoError(t, conn.Close())
				}
				select {
				case err := <-finished:
					if mode == "negative status" || mode == "status above 599" {
						require.EqualError(t, err, "invalid Chrome reply status")
					} else {
						require.ErrorContains(t, err, "disconnected")
					}
				case <-time.After(5 * time.Second):
					require.FailNow(t, "pending fetch did not fail")
				}
				assert.False(t, host.Connected())
			})
		})
	}
}

func TestChromeHostFrameReply(t *testing.T) {
	srv := testServer(t, 5*time.Second)
	_, conn := testChromeConnection(t, srv)
	finished := make(chan importer.BrowserResponse, 1)
	go func() {
		response, _ := srv.chrome.fetch(t.Context(), "claude-ai", "/api/organizations")
		finished <- response
	}()
	id, _ := readChromeRequest(t, conn)
	writeChromeReply(t, conn, "foreign-id", 200, "private")
	writeChromeReply(t, conn, id, 413, "")
	select {
	case reply := <-finished:
		assert.Equal(t, 413, reply.Status)
		assert.Empty(t, strings.TrimSpace(string(reply.Body)))
	case <-time.After(5 * time.Second):
		require.FailNow(t, "fetch did not finish")
	}
}

func TestChromeHostKeepsLiveConnection(t *testing.T) {
	srv := testServer(t, 5*time.Second)
	socket, conn := testChromeConnection(t, srv)
	for attempt := range 2 {
		finished := make(chan error, 1)
		go func() {
			response, err := srv.chrome.fetch(t.Context(), "claude-ai", "/api/organizations")
			if err == nil {
				assert.Equal(t, "[]", string(response.Body))
			}
			finished <- err
		}()
		id, path := readChromeRequest(t, conn)
		require.Equal(t, "/api/organizations", path)
		if attempt == 0 {
			second, err := (&net.Dialer{}).DialContext(t.Context(), "unix", socket)
			require.NoError(t, err)
			defer second.Close()
			// Windows AF_UNIX can miss an early close until the pending read is cancelled.
			for deadline := time.Now().Add(5 * time.Second); ; {
				require.NoError(t, second.SetReadDeadline(time.Now().Add(time.Second)))
				_, err = chromehost.ReadFrame(second)
				if !errors.Is(err, os.ErrDeadlineExceeded) || time.Now().After(deadline) {
					break
				}
			}
			require.ErrorIs(t, err, io.EOF)
		}
		writeChromeReply(t, conn, id, 200, "[]")
		select {
		case err := <-finished:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			require.FailNow(t, "fetch did not finish", "attempt %d", attempt+1)
		}
	}
}

type chromeAcceptListener struct {
	net.Listener
	conn  net.Conn
	calls int
}

func (l *chromeAcceptListener) Accept() (net.Conn, error) {
	l.calls++
	switch l.calls {
	case 1:
		return nil, &net.OpError{Op: "accept", Err: &temporaryChromeAcceptError{}}
	case 2:
		return l.conn, nil
	default:
		return nil, net.ErrClosed
	}
}

type temporaryChromeAcceptError struct{}

func (*temporaryChromeAcceptError) Error() string   { return "temporary accept failure" }
func (*temporaryChromeAcceptError) Timeout() bool   { return false }
func (*temporaryChromeAcceptError) Temporary() bool { return true }

func TestChromeHostAcceptRetries(t *testing.T) {
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	defer log.SetOutput(previous)
	synctest.Test(t, func(t *testing.T) {
		conn, peer := net.Pipe()
		defer peer.Close()
		srv := &Server{}
		listener := &chromeAcceptListener{conn: conn}
		srv.acceptChromeHost(t.Context(), listener)
		assert.True(t, srv.chrome.Connected())
		assert.Equal(t, 3, listener.calls)
		assert.Contains(t, output.String(), "temporary accept failure")
		assert.NotContains(t, output.String(), net.ErrClosed.Error())
	})
}

// Concurrent calls to ServeChromeHost all return nil, and the endpoint keeps
// accepting connections afterward.
func TestChromeHostServeConcurrent(t *testing.T) {
	srv := testServer(t, 5*time.Second)
	dir, err := os.MkdirTemp("", "av") //nolint:usetesting // Keep the socket path below macOS's limit.
	require.NoError(t, err)
	t.Cleanup(func() {
		srv.chrome.shutdown()
		require.NoError(t, os.RemoveAll(dir))
	})
	socket := filepath.Join(dir, "chrome", "host.sock")
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	const n = 5
	errs := make(chan error, n)
	for range n {
		go func() { errs <- srv.ServeChromeHost(ctx, socket) }()
	}
	for range n {
		require.NoError(t, <-errs)
	}
	again, err := (&net.Dialer{}).DialContext(t.Context(), "unix", socket)
	require.NoError(t, err)
	require.NoError(t, again.Close())
}

// A second Set up Chrome click returns nil and leaves the connected extension
// alone: the first endpoint keeps its socket and connection.
func TestChromeHostServeTwice(t *testing.T) {
	srv := testServer(t, 5*time.Second)
	socket, conn := testChromeConnection(t, srv)
	require.NoError(t, srv.ServeChromeHost(t.Context(), socket))
	// The extension still answers requests over its original connection.
	finished := make(chan error, 1)
	go func() {
		response, err := srv.chrome.fetch(t.Context(), "claude-ai", "/api/organizations")
		if err == nil {
			assert.Equal(t, "[]", string(response.Body))
		}
		finished <- err
	}()
	id, path := readChromeRequest(t, conn)
	require.Equal(t, "/api/organizations", path)
	writeChromeReply(t, conn, id, 200, "[]")
	select {
	case err := <-finished:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "fetch did not finish over the existing connection")
	}
}

func TestChromeHostCloseRemovesEndpointFiles(t *testing.T) {
	for _, tt := range []struct {
		name                   string
		existing, cancelServer bool
	}{
		{"shutdown removes created dir", false, false},
		{"context cancel removes created dir", false, true},
		{"shutdown keeps existing dir", true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := testServer(t, 5*time.Second)
			root, err := os.MkdirTemp("", "av") //nolint:usetesting // Keep the socket path below macOS's limit.
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, os.RemoveAll(root)) })
			dir := filepath.Join(root, "chrome")
			kept := filepath.Join(dir, "extension")
			if tt.existing {
				require.NoError(t, os.MkdirAll(kept, 0o700))
			}
			socket := filepath.Join(dir, "host.sock")
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			require.NoError(t, srv.ServeChromeHost(ctx, socket))
			conn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", socket)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			require.FileExists(t, socket+".lock")

			if tt.cancelServer {
				cancel()
			} else {
				require.NoError(t, srv.Shutdown(t.Context()))
			}

			if tt.cancelServer {
				// Cleanup removes the lock file, then the created directory.
				require.Eventually(t, func() bool {
					_, err := os.Lstat(dir)
					return errors.Is(err, os.ErrNotExist)
				}, 5*time.Second, 10*time.Millisecond)
			}
			assert.NoFileExists(t, socket+".lock")
			assert.NoFileExists(t, socket)
			if tt.existing {
				assert.DirExists(t, kept)
			} else {
				assert.NoDirExists(t, dir)
			}
			_, err = (&net.Dialer{}).DialContext(t.Context(), "unix", socket)
			assert.Error(t, err)
		})
	}
}

// An extension older than the server replies unsupported for a platform it
// does not know, or "Unsupported browser fetch path" for a newer request shape
// on a known platform. Only that request fails; the connection stays for what
// the extension serves.
func TestChromeHostUnsupportedPlatformReply(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reply map[string]any
	}{
		{
			name:  "unsupported platform",
			reply: map[string]any{"status": 0, "unsupported": true},
		},
		{
			name:  "unsupported path shape",
			reply: map[string]any{"status": 0, "error": "Unsupported browser fetch path"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := testServer(t, 5*time.Second)
			_, conn := testChromeConnection(t, srv)
			finished := make(chan error, 1)
			go func() { _, err := srv.chrome.fetch(t.Context(), "claude-ai", "/api/organizations"); finished <- err }()
			id, _ := readChromeRequest(t, conn)
			frame := map[string]any{"version": chromehost.Version, "id": id}
			maps.Copy(frame, tc.reply)
			payload, err := json.Marshal(frame)
			require.NoError(t, err)
			require.NoError(t, chromehost.WriteFrame(conn, payload))
			select {
			case err := <-finished:
				require.ErrorIs(t, err, chromehost.ErrCompatibility)
			case <-time.After(5 * time.Second):
				require.FailNow(t, "fetch did not finish")
			}
			assert.True(t, srv.chrome.Connected())

			next := make(chan importer.BrowserResponse, 1)
			go func() {
				response, _ := srv.chrome.fetch(t.Context(), "claude-ai", "/api/organizations")
				next <- response
			}()
			id, _ = readChromeRequest(t, conn)
			writeChromeReply(t, conn, id, 200, "[]")
			select {
			case reply := <-next:
				assert.Equal(t, 200, reply.Status)
			case <-time.After(5 * time.Second):
				require.FailNow(t, "connection stopped serving after an unsupported reply")
			}
		})
	}
}
