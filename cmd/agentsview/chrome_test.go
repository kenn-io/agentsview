package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/chromehost"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/safefileio"
)

func chromeTestExecutable(t *testing.T) string {
	t.Helper()
	executable := filepath.Join(t.TempDir(), "bin with spaces", "agentsview")
	program := "#!/bin/sh\nprintf '%s\\n' \"$@\"\n"
	if runtime.GOOS == "windows" {
		executable += ".cmd"
		program = "@echo off\r\necho %~1\r\necho %~2\r\necho %~3\r\n"
	}
	require.NoError(t, os.MkdirAll(filepath.Dir(executable), 0o700))
	require.NoError(t, os.WriteFile(executable, []byte(program), 0o700))
	return executable
}

func chromeTestAssets() fstest.MapFS {
	return fstest.MapFS{
		"chrome-extension/manifest.json": {Data: []byte(`{"key":"dGVzdA=="}`)},
		"chrome-extension/worker.js":     {Data: []byte("worker")},
	}
}

func TestChromeSetup(t *testing.T) {
	t.Setenv("CHROME_CONFIG_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	executable := chromeTestExecutable(t)
	assets := chromeTestAssets()
	var registered string
	folder, err := setupChrome(dir, home, executable, assets, func(path string) error { registered = path; return nil })
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "chrome", "extension"), folder)
	worker, err := os.ReadFile(filepath.Join(folder, "worker.js"))
	require.NoError(t, err)
	assert.Equal(t, "worker", string(worker))
	body, err := os.ReadFile(registered)
	require.NoError(t, err)
	var manifest struct {
		Name           string   `json:"name"`
		Path           string   `json:"path"`
		Type           string   `json:"type"`
		AllowedOrigins []string `json:"allowed_origins"`
	}
	require.NoError(t, json.Unmarshal(body, &manifest))
	assert.Equal(t, "io.kenn.agentsview", manifest.Name)
	assert.Equal(t, "stdio", manifest.Type)
	assert.Equal(t, []string{"chrome-extension://jpignaibiiemhngfjkcpokkamffknabf/"}, manifest.AllowedOrigins)
	assert.True(t, filepath.IsAbs(manifest.Path))
	command := exec.CommandContext(t.Context(), manifest.Path)
	if runtime.GOOS == "windows" {
		command = exec.CommandContext(t.Context(), "cmd", "/c", manifest.Path)
	}
	command.Dir = t.TempDir()
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s", output)
	socket, err := chromehost.SocketPath(dir)
	require.NoError(t, err)
	assert.Equal(t, []string{"chrome-host", "--socket", socket}, strings.FieldsFunc(strings.TrimSpace(string(output)), func(r rune) bool { return r == '\r' || r == '\n' }))
	if runtime.GOOS == "darwin" {
		assert.Equal(t, filepath.Join(home, "Library/Application Support/Google/Chrome/NativeMessagingHosts/io.kenn.agentsview.json"), registered)
	}
	if runtime.GOOS == "windows" {
		assert.Equal(t, filepath.Join(dir, "chrome", "io.kenn.agentsview.json"), registered)
	}
	_, err = setupChrome(dir, home, executable, fstest.MapFS{}, func(string) error { return nil })
	require.Error(t, err)
	worker, err = os.ReadFile(filepath.Join(folder, "worker.js"))
	require.NoError(t, err)
	assert.Equal(t, "worker", string(worker))
}

func TestChromeSetupExecutablePermissionError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory permissions require Unix semantics")
	}
	t.Setenv("APPIMAGE", "")
	dir := t.TempDir()
	parent := filepath.Join(dir, "restricted")
	require.NoError(t, os.Mkdir(parent, 0o700))
	executable := filepath.Join(parent, "agentsview")
	require.NoError(t, os.WriteFile(executable, nil, 0o700))
	require.NoError(t, os.Chmod(parent, 0))
	t.Cleanup(func() { assert.NoError(t, os.Chmod(parent, 0o700)) })
	_, statErr := os.Stat(executable)
	if !os.IsPermission(statErr) {
		t.Skip("filesystem does not enforce directory permissions")
	}

	dataDir := filepath.Join(dir, "data")
	_, err := setupChrome(dataDir, dir, executable, chromeTestAssets(), func(string) error {
		t.Fatal("unexpected registration")
		return nil
	})
	assert.ErrorIs(t, err, os.ErrPermission)
	assert.ErrorContains(t, err, executable)
	_, err = os.Stat(dataDir)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func TestChromeSetupAppImage(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("AppImage is a Linux format")
	}
	t.Setenv("CHROME_CONFIG_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	assets := chromeTestAssets()
	t.Run("uses APPIMAGE when APPDIR is a symlink", func(t *testing.T) {
		root, err := filepath.EvalSymlinks(t.TempDir())
		require.NoError(t, err)
		appdir := filepath.Join(root, "app")
		require.NoError(t, os.Mkdir(appdir, 0o700))
		link := filepath.Join(root, "app-link")
		require.NoError(t, os.Symlink(appdir, link))
		executable := filepath.Join(appdir, "usr", "bin", "agentsview")
		appimage := filepath.Join(root, "agentsview.AppImage")
		require.NoError(t, os.WriteFile(appimage, nil, 0o700))
		t.Setenv("APPIMAGE", appimage)
		t.Setenv("APPDIR", link)
		dir := t.TempDir()
		_, err = setupChrome(dir, t.TempDir(), executable, assets, func(string) error { return nil })
		require.NoError(t, err)
		content, err := os.ReadFile(chromehost.LauncherPath(dir))
		require.NoError(t, err)
		assert.Contains(t, string(content), appimage)
		assert.NotContains(t, string(content), executable)
	})
	t.Run("keeps own path when executable is outside APPDIR", func(t *testing.T) {
		root := t.TempDir()
		appdir := filepath.Join(root, "app")
		require.NoError(t, os.Mkdir(appdir, 0o700))
		executable := filepath.Join(root, "app-other", "agentsview")
		require.NoError(t, os.MkdirAll(filepath.Dir(executable), 0o700))
		require.NoError(t, os.WriteFile(executable, nil, 0o700))
		t.Setenv("APPIMAGE", filepath.Join(t.TempDir(), "agentsview.AppImage"))
		t.Setenv("APPDIR", appdir)
		dir := t.TempDir()
		_, err := setupChrome(dir, t.TempDir(), executable, assets, func(string) error { return nil })
		require.NoError(t, err)
		content, err := os.ReadFile(chromehost.LauncherPath(dir))
		require.NoError(t, err)
		assert.Contains(t, string(content), executable)
	})
	t.Run("rejects missing AppImage before writing", func(t *testing.T) {
		appdir := t.TempDir()
		t.Setenv("APPIMAGE", filepath.Join(t.TempDir(), "missing.AppImage"))
		t.Setenv("APPDIR", appdir)
		dir := t.TempDir()
		_, err := setupChrome(dir, t.TempDir(), filepath.Join(appdir, "agentsview"), assets, func(string) error { t.Fatal("unexpected registration"); return nil })
		require.ErrorContains(t, err, "AgentsView is running from a program that no longer exists")
		_, err = os.Stat(filepath.Join(dir, "chrome"))
		assert.ErrorIs(t, err, os.ErrNotExist)
	})
}

func TestWarnStaleChromeLauncherMissingProgram(t *testing.T) {
	dir := t.TempDir()
	path := chromehost.LauncherPath(dir)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	program := filepath.Join(dir, "missing")
	require.NoError(t, os.WriteFile(path, []byte(chromehost.BuildLauncher(program, "socket", runtime.GOOS)), 0o600))
	var output bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })
	warnStaleChromeLauncher(dir, "socket")
	assert.Contains(t, output.String(), "points to "+program+", which no longer exists")
	assert.Contains(t, output.String(), "agentsview source chrome setup")
	assert.NotContains(t, output.String(), "different socket")
	output.Reset()
	warnStaleChromeLauncher(dir, "other socket")
	assert.Contains(t, output.String(), "different socket")
	assert.Contains(t, output.String(), "points to "+program+", which no longer exists")
}

func TestChromeHostRelay(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, safefileio.EnsurePrivateDir(dir))
	socket := filepath.Join(dir, "host.sock")
	listener, err := daemon.Listen(t.Context(), daemon.Endpoint{Network: daemon.NetworkUnix, Address: socket})
	require.NoError(t, err)
	defer listener.Close()
	input, writeInput := io.Pipe()
	defer input.Close()
	defer writeInput.Close()
	readOutput, output := io.Pipe()
	defer readOutput.Close()
	defer output.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- relayChromeHost(ctx, socket, input, output) }()
	first, err := listener.Accept()
	require.NoError(t, err)
	require.NoError(t, first.Close())
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	var conn net.Conn
	select {
	case conn = <-accepted:
	case <-ctx.Done():
		require.FailNow(t, "refused relay did not reconnect")
	}
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
	request := []byte(`{"id":"a","path":"/api/organizations"}`)
	require.NoError(t, chromehost.WriteFrame(conn, request))
	got, err := chromehost.ReadFrame(readOutput)
	require.NoError(t, err)
	assert.Equal(t, request, got)
	answer := []byte(`{"id":"a","status":200,"body":"[]"}`)
	require.NoError(t, chromehost.WriteFrame(writeInput, answer))
	got, err = chromehost.ReadFrame(conn)
	require.NoError(t, err)
	assert.Equal(t, answer, got)
	require.NoError(t, writeInput.Close())
	select {
	case err := <-finished:
		require.NoError(t, err)
	case <-ctx.Done():
		require.FailNow(t, "relay did not exit on stdin EOF")
	}
}

func TestChromeHostRelayEOFWhileServerDown(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "missing")
	require.NoError(t, relayChromeHost(t.Context(), filepath.Join(dir, "host.sock"), strings.NewReader(""), io.Discard))
}

func TestChromeHostSocketReader(t *testing.T) {
	var wire bytes.Buffer
	frames := [][]byte{[]byte(`{"id":"a"}`), []byte(`{"id":"b"}`)}
	for _, frame := range frames {
		require.NoError(t, chromehost.WriteFrame(&wire, frame))
	}
	conn := &chromeHostTimeoutConn{data: bytes.NewReader(wire.Bytes())}
	reader := chromeHostSocketReader{conn}
	for _, want := range frames {
		got, err := chromehost.ReadFrame(reader)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	_, err := chromehost.ReadFrame(reader)
	require.ErrorIs(t, err, io.EOF)
	conn.deadlineErr = net.ErrClosed
	_, err = chromehost.ReadFrame(reader)
	require.ErrorIs(t, err, net.ErrClosed)
}

type chromeHostTimeoutConn struct {
	net.Conn
	data        *bytes.Reader
	timeout     bool
	deadlineErr error
}

func (c *chromeHostTimeoutConn) SetReadDeadline(time.Time) error { return c.deadlineErr }

func (c *chromeHostTimeoutConn) Read(p []byte) (int, error) {
	c.timeout = !c.timeout
	if c.timeout {
		return 0, os.ErrDeadlineExceeded
	}
	n, err := c.data.Read(p[:min(len(p), 2)])
	if err == nil {
		err = os.ErrDeadlineExceeded
	}
	return n, err
}

func TestChromeHostRelayRefusesLoosePermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix directory permissions")
	}
	for _, mode := range []os.FileMode{0o750, 0o707} {
		t.Run(mode.String(), func(t *testing.T) {
			// t.TempDir embeds the test and subtest names, which pushes the
			// socket past macOS's 104-byte path limit.
			dir, err := os.MkdirTemp("", "av") //nolint:usetesting // Keep the socket path below macOS's limit.
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
			require.NoError(t, os.Chmod(dir, mode))
			socket := filepath.Join(dir, "host.sock")
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
			require.NoError(t, err)
			defer listener.Close()
			input, writeInput := io.Pipe()
			defer input.Close()
			defer writeInput.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			stderr := captureStderr(t, func() {
				err := relayChromeHost(ctx, socket, input, io.Discard)
				require.ErrorContains(t, err, "not mode 0700")
			})
			assert.Contains(t, stderr, "refusing chrome host socket")
			assert.Contains(t, stderr, "not mode 0700")
			require.NoError(t, listener.SetDeadline(time.Now()))
			conn, err := listener.AcceptUnix()
			if conn != nil {
				defer conn.Close()
			}
			require.Error(t, err)
			var netErr net.Error
			require.ErrorAs(t, err, &netErr)
			assert.True(t, netErr.Timeout())
		})
	}
}

func TestServeChromeHostRequiresSetup(t *testing.T) {
	for _, mode := range []string{
		"disabled",
		"enabled",
		// Setup from the Import window on a running server starts the host,
		// so Chrome connects without a restart.
		"set up while serving",
	} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("CHROME_CONFIG_HOME", "")
			t.Setenv("XDG_CONFIG_HOME", "")
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			// t.TempDir embeds the test and subtest names, which pushes the socket
			// past macOS's 104-byte path limit and onto the home-directory fallback.
			dir, err := os.MkdirTemp("", "av") //nolint:usetesting // Keep the socket path below macOS's limit.
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
			assets := fstest.MapFS{"chrome-extension/manifest.json": {Data: []byte(`{"key":"dGVzdA=="}`)}}
			executable := chromeTestExecutable(t)
			if mode == "enabled" {
				_, err := setupChrome(dir, home, executable, assets, func(string) error { return nil })
				require.NoError(t, err)
			}
			socket, err := chromehost.SocketPath(dir)
			require.NoError(t, err)
			require.Equal(t, filepath.Join(dir, "chrome", "host.sock"), socket)
			listener, err := server.ListenAvailablePort(t.Context(), "127.0.0.1", 0)
			require.NoError(t, err)
			defer listener.Close()
			cfg := config.Config{Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port, DataDir: dir}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var srv *server.Server
			setup := chromeSetupServing(ctx, dir, func() *server.Server { return srv }, func(dataDir string) (string, error) {
				return setupChrome(dataDir, home, executable, assets, func(string) error { return nil })
			})
			srv = server.New(cfg, dbtest.OpenTestDB(t), nil, server.WithChromeSetup(setup))
			run, err := startServerWithOptionalCaddy(ctx, cfg, srv, serveRuntimeOptions{Mode: "serve", Listener: listener})
			require.NoError(t, err)
			defer func() {
				require.NoError(t, srv.Shutdown(t.Context()))
				require.ErrorIs(t, <-run.ServeErrCh, http.ErrServerClosed)
			}()
			if mode == "disabled" {
				_, err := os.Lstat(filepath.Join(dir, "chrome"))
				assert.ErrorIs(t, err, os.ErrNotExist, "serve must not create the Chrome socket directory before setup")
				return
			}
			if mode == "set up while serving" {
				_, err := setup()
				require.NoError(t, err)
			}
			conn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", socket)
			require.NoError(t, err)
			require.NoError(t, conn.Close())
		})
	}
}

func TestChromeLongDataDirSetupAndServe(t *testing.T) {
	root, err := os.MkdirTemp("", "av") //nolint:usetesting // Keep the socket path below macOS's limit.
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(root)) })
	t.Setenv("XDG_RUNTIME_DIR", root)
	dir := filepath.Join(t.TempDir(), strings.Repeat("data", 25))
	socket, err := chromehost.SocketPath(dir)
	require.NoError(t, err)
	assert.Equal(t, root, filepath.Dir(filepath.Dir(socket)))
	t.Setenv("CHROME_CONFIG_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	assets := fstest.MapFS{"chrome-extension/manifest.json": {Data: []byte(`{"key":"dGVzdA=="}`)}}
	_, err = setupChrome(dir, t.TempDir(), chromeTestExecutable(t), assets, func(string) error { return nil })
	require.NoError(t, err)
	listener, err := server.ListenAvailablePort(t.Context(), "127.0.0.1", 0)
	require.NoError(t, err)
	defer listener.Close()
	cfg := config.Config{Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port, DataDir: dir}
	srv := server.New(cfg, dbtest.OpenTestDB(t), nil)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	run, err := startServerWithOptionalCaddy(ctx, cfg, srv, serveRuntimeOptions{Mode: "serve", Listener: listener})
	require.NoError(t, err)
	conn, err := (&net.Dialer{}).DialContext(t.Context(), "unix", socket)
	require.NoError(t, err)
	defer conn.Close()

	require.NoError(t, srv.Shutdown(t.Context()))
	require.ErrorIs(t, <-run.ServeErrCh, http.ErrServerClosed)
	assert.NoDirExists(t, filepath.Dir(socket), "shutdown must remove the fallback socket directory")
}

func TestChromeSyncResults(t *testing.T) {
	for _, tt := range []struct {
		name, body, wantError string
		status                int
		imported              int
	}{
		{"done", "event: progress\ndata: {}\n\nevent: done\ndata: {\"imported\":2,\"updated\":1,\"skipped\":3,\"errors\":0}\n\n", "", 200, 2},
		{"running", `{"code":"chrome_sync_running","error":"Chrome Sync is already running"}`, "Chrome Sync is already running", 409, 0},
		{"invalid body", "unavailable", "HTTP 503: unavailable", 503, 0},
		{"error", "event: error\ndata: {\"error\":\"Sign in required\"}\n\n", "Sign in required", 200, 0},
		{"partial failure", "event:progress\ndata:{\"imported\":2,\"updated\":1,\"skipped\":3,\"errors\":1}\n\nevent:error\ndata:{\"error\":\"Sign in required\"}\n\n", "Sign in required", 200, 2},
		{"partial EOF", "event: progress\ndata: {\"imported\":2}\n\n", "missing done event", 200, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tt.status == 200 {
					w.Header().Set("Content-Type", "text/event-stream")
				} else {
					w.Header().Set("Content-Type", "application/json")
				}
				w.WriteHeader(tt.status)
				_, err := io.WriteString(w, tt.body)
				assert.NoError(t, err)
			}))
			defer ts.Close()
			api, err := apiclient.NewHTTPClient(ts.URL+"/base/", "test-token", ts.Client())
			require.NoError(t, err)
			browser := apiclient.Chrome
			response, err := api.PostAPIV1ImportPlatformSyncStreamWithResponse(t.Context(), &apiclient.PostAPIV1ImportPlatformSyncRequestOptions{
				PathParams: &apiclient.PostAPIV1ImportPlatformSyncPath{Platform: "claude-ai"},
				Query:      &apiclient.PostAPIV1ImportPlatformSyncQuery{Browser: &browser},
			})
			if tt.status == http.StatusOK {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			require.NotNil(t, response)
			defer response.HTTPResponse.Body.Close()
			stats, err := readChromeSync(response)
			if tt.wantError != "" {
				if tt.status == http.StatusConflict {
					require.EqualError(t, err, tt.wantError)
				} else {
					require.ErrorContains(t, err, tt.wantError)
				}
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.imported, stats.Imported)
		})
	}
}

func TestChromeSyncCommand(t *testing.T) {
	for _, tt := range []struct {
		name, platform, body string
		cancel               bool
	}{
		{"partial failure", "claude-ai", "event: progress\ndata: {\"imported\":2,\"updated\":1,\"skipped\":3,\"errors\":1}\n\nevent: error\ndata: {\"error\":\"Sign in required\"}\n\n", false},
		{"chatgpt", "chatgpt", "event: progress\ndata: {\"imported\":2,\"updated\":1,\"skipped\":3,\"errors\":1}\n\nevent: error\ndata: {\"error\":\"Sign in required\"}\n\n", false},
		{"cancel", "claude-ai", "", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dataDir := testDataDir(t)
			t.Setenv("AGENTSVIEW_AUTH_TOKEN", "")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			ts := daemonRouteTestServer(t, map[string]http.HandlerFunc{
				"/api/v1/import/" + tt.platform + "/sync": func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, http.MethodPost, r.Method)
					assert.Equal(t, "chrome", r.URL.Query().Get("browser"))
					if !assert.Equal(t, "http://"+r.Host, r.Header.Get("Origin")) {
						http.Error(w, "Forbidden", http.StatusForbidden)
						return
					}
					w.Header().Set("Content-Type", "text/event-stream")
					if tt.cancel {
						w.WriteHeader(http.StatusOK)
						w.(http.Flusher).Flush()
						cancel()
						<-r.Context().Done()
						return
					}
					_, err := io.WriteString(w, tt.body)
					assert.NoError(t, err)
				},
			})
			registerTestRuntime(t, dataDir, ts.URL, false)
			output := captureStderr(t, func() {
				cmd := newImportCommand()
				cmd.SetArgs([]string{"--type", tt.platform, "--sync"})
				err := cmd.ExecuteContext(ctx)
				if tt.cancel {
					require.ErrorIs(t, err, context.Canceled)
				}
			})
			if !tt.cancel {
				assert.Contains(t, output, "Done: 6 processed (2 new, 1 updated, 3 skipped)")
				assert.Contains(t, output, "1 errors")
			}
		})
	}
}

// TestImportGrokWebNeedsSync checks that grok-web without --sync names
// --sync, with or without a path, instead of calling the type unknown.
func TestImportGrokWebNeedsSync(t *testing.T) {
	for _, args := range [][]string{nil, {"grok-export.zip"}} {
		cmd := newImportCommand()
		require.NoError(t, cmd.ParseFlags([]string{"--type", "grok-web"}))
		assert.EqualError(t, cmd.ValidateArgs(args), "grok-web imports only through Chrome: use --type grok-web --sync")
	}
}

func TestChromeImportArguments(t *testing.T) {
	for _, tt := range []struct {
		name        string
		flags, args []string
		valid       bool
	}{
		{"sync", []string{"--type", "claude-ai", "--sync"}, nil, true},
		{"file", []string{"--type", "claude-ai"}, []string{"conversations.json"}, true},
		{"sync path", []string{"--type", "claude-ai", "--sync"}, []string{"conversations.json"}, false},
		{"sync chatgpt", []string{"--type", "chatgpt", "--sync"}, nil, true},
		{"sync gemini-apps", []string{"--type", "gemini-apps", "--sync"}, nil, true},
		{"sync grok-web", []string{"--type", "grok-web", "--sync"}, nil, true},
		{"sync provider", []string{"--type", "codex", "--sync"}, nil, false},
		{"sync replace", []string{"--type", "claude-ai", "--sync", "--replace", "claude-ai:chat"}, nil, false},
		{"missing path", []string{"--type", "claude-ai"}, nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cmd := newImportCommand()
			require.NoError(t, cmd.ParseFlags(tt.flags))
			err := cmd.ValidateArgs(tt.args)
			if tt.valid {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
		})
	}
}

func chromeTestAssetsFromFiles(files map[string]string) fstest.MapFS {
	assets := fstest.MapFS{}
	for name, data := range files {
		assets["chrome-extension/"+name] = &fstest.MapFile{Data: []byte(data)}
	}
	return assets
}

func TestChromeSetupKeepsPreviousExtensionOnWriteFailure(t *testing.T) {
	t.Setenv("CHROME_CONFIG_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	executable := chromeTestExecutable(t)
	register := func(string) error { return nil }
	v1 := map[string]string{"manifest.json": `{"key":"dGVzdA=="}`, "a.js": "a1", "lib/a.js": "l1"}
	folder, err := setupChrome(dir, home, executable, chromeTestAssetsFromFiles(v1), register)
	require.NoError(t, err)

	v2 := map[string]string{
		"manifest.json":                  `{"key":"dGVzdA==","v":2}`,
		"a.js":                           "a2",
		strings.Repeat("z", 256) + ".js": "too long",
	}
	_, err = setupChrome(dir, home, executable, chromeTestAssetsFromFiles(v2), register)
	require.Error(t, err)
	for name, want := range v1 {
		got, err := os.ReadFile(filepath.Join(folder, name))
		require.NoError(t, err)
		assert.Equal(t, want, string(got), name)
	}
	entries, err := os.ReadDir(filepath.Join(dir, "chrome"))
	require.NoError(t, err)
	for _, entry := range entries {
		assert.False(t, strings.HasPrefix(entry.Name(), ".extension-"), entry.Name())
	}
}

func TestPublishChromeExtension(t *testing.T) {
	needsUnixPerms := func(t *testing.T) {
		t.Helper()
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("needs Unix directory permissions")
		}
	}
	// stage writes files under dir/name, creating parent folders.
	stage := func(t *testing.T, dir string, files map[string]string) {
		t.Helper()
		for name, data := range files {
			path := filepath.Join(dir, name)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte(data), 0o600))
		}
	}
	read := func(t *testing.T, path string) string {
		t.Helper()
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		return string(got)
	}
	setup := func(t *testing.T, previous, next map[string]string) (tmp, folder string) {
		t.Helper()
		dir := t.TempDir()
		folder = filepath.Join(dir, "extension")
		tmp = filepath.Join(dir, ".extension-x")
		require.NoError(t, os.Mkdir(tmp, 0o700))
		stage(t, folder, previous)
		stage(t, filepath.Join(tmp, "new"), next)
		return tmp, folder
	}

	t.Run("replaces the previous extension", func(t *testing.T) {
		tmp, folder := setup(t,
			map[string]string{"a.js": "a1", "old_only.js": "old"},
			map[string]string{"a.js": "a2"})
		require.NoError(t, publishChromeExtension(tmp, folder))
		entries, err := os.ReadDir(folder)
		require.NoError(t, err)
		var names []string
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		assert.Equal(t, []string{"a.js"}, names)
		assert.Equal(t, "a2", read(t, filepath.Join(folder, "a.js")))
		assert.NoDirExists(t, tmp)
	})

	t.Run("restores the previous extension when the new one is missing", func(t *testing.T) {
		// Setup always creates tmp/new, so a missing one only injects the failure.
		tmp, folder := setup(t, map[string]string{"a.js": "v1"}, nil)
		require.Error(t, publishChromeExtension(tmp, folder))
		assert.Equal(t, "v1", read(t, filepath.Join(folder, "a.js")))
		assert.NoDirExists(t, tmp)
	})

	t.Run("finishes when the old extension cannot be deleted", func(t *testing.T) {
		needsUnixPerms(t)
		tmp, folder := setup(t,
			map[string]string{"lib/a.js": "a1"},
			map[string]string{"lib/a.js": "a2"})
		require.NoError(t, os.Chmod(filepath.Join(folder, "lib"), 0o500))
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(tmp, "old", "lib"), 0o700) })
		require.NoError(t, publishChromeExtension(tmp, folder))
		assert.Equal(t, "a2", read(t, filepath.Join(folder, "lib", "a.js")))
	})

	t.Run("names the extension when it cannot move", func(t *testing.T) {
		needsUnixPerms(t)
		tmp, folder := setup(t,
			map[string]string{"a.js": "a1"},
			map[string]string{"a.js": "a2"})
		require.NoError(t, os.Chmod(folder, 0o500))
		t.Cleanup(func() { _ = os.Chmod(folder, 0o700) })
		err := publishChromeExtension(tmp, folder)
		require.ErrorIs(t, err, fs.ErrPermission)
		assert.True(t, strings.HasPrefix(err.Error(), "replace extension "+folder), err.Error())
		assert.NotContains(t, err.Error(), ".extension-")
		assert.NoDirExists(t, tmp)
	})
}
