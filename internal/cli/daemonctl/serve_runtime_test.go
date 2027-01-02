package daemonctl

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/managedcaddy"
	"go.kenn.io/agentsview/internal/server"
	"go.kenn.io/agentsview/internal/testutil"
)

func testBackendReadyConfig(ts *httptest.Server, token string) config.Config {
	return config.Config{
		Host:      "127.0.0.1",
		Port:      ts.Listener.Addr().(*net.TCPAddr).Port,
		AuthToken: token,
	}
}

// heldLoopbackPortWithFallback reserves two ports within the server's
// 100-port search range. Port 0 guarantees only one available port; its
// neighbours can all be unavailable on a shared CI runner.
func heldLoopbackPortWithFallback(t *testing.T) (net.Listener, int, net.Listener) {
	t.Helper()
	var held net.Listener
	var heldPort int
	// Start above the privileged port range so the fixture needs no elevated rights.
	for port := 1024; port <= 65535; port++ { //nolint:kennlint // benchtest: port search, stops at the first usable pair
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			continue
		}
		if held != nil {
			if port-heldPort < 100 {
				t.Cleanup(func() { _ = held.Close() })
				t.Cleanup(func() { _ = listener.Close() })
				return held, heldPort, listener
			}
			require.NoError(t, held.Close())
		}
		held, heldPort = listener, port
	}
	if held != nil {
		require.NoError(t, held.Close())
	}
	require.FailNow(t, "could not reserve two loopback ports within the server's search range")
	return nil, 0, nil
}

func TestPrepareServeRuntimeConfigPortPolicy(t *testing.T) {
	tests := []struct {
		name  string
		fn    func(*testing.T) (config.Config, ServeRuntimeOptions, func())
		check func(*testing.T, config.Config, config.Config, string)
	}{
		{
			name: "implicit collision keeps fallback and rewrites public URL",
			fn: func(t *testing.T) (config.Config, ServeRuntimeOptions, func()) {
				t.Helper()
				listener, port, fallback := heldLoopbackPortWithFallback(t)
				require.NoError(t, fallback.Close())
				publicURL := fmt.Sprintf(
					"https://viewer.example.test:%d", port,
				)
				cfg := config.Config{
					Host:          "127.0.0.1",
					Port:          port,
					PublicURL:     publicURL,
					PublicOrigins: []string{publicURL},
				}
				return cfg, ServeRuntimeOptions{RequestedPort: port}, func() {
					_ = listener.Close()
				}
			},
			check: func(t *testing.T, before, after config.Config, output string) {
				t.Helper()

				assert.NotEqual(t, before.Port, after.Port)
				assert.Equal(t, fmt.Sprintf(
					"https://viewer.example.test:%d", after.Port,
				), after.PublicURL)
				assert.Equal(t, []string{after.PublicURL}, after.PublicOrigins)
				assert.Contains(t, output, "in use, using")
			},
		},
		{
			name: "explicit zero selects an ephemeral port",
			fn: func(t *testing.T) (config.Config, ServeRuntimeOptions, func()) {
				t.Helper()
				return config.Config{
					Host:         "127.0.0.1",
					Port:         0,
					PortExplicit: true,
				}, ServeRuntimeOptions{}, func() {}
			},
			check: func(t *testing.T, _, after config.Config, output string) {
				t.Helper()

				assert.Positive(t, after.Port)
				assert.True(t, after.PortExplicit)
				assert.Contains(t, output, "Using available port")
			},
		},
		{
			name: "free explicit port stays unchanged",
			fn: func(t *testing.T) (config.Config, ServeRuntimeOptions, func()) {
				t.Helper()
				listener, port := clitest.HeldLoopbackPort(t)
				listener.Close()
				return config.Config{
					Host:         "127.0.0.1",
					Port:         port,
					PortExplicit: true,
				}, ServeRuntimeOptions{RequestedPort: port}, func() {}
			},
			check: func(t *testing.T, before, after config.Config, output string) {
				t.Helper()

				assert.Equal(t, before.Port, after.Port)
				assert.True(t, after.PortExplicit)
				assert.Empty(t, output)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before, opts, cleanup := tt.fn(t)
			defer cleanup()
			var (
				after config.Config
				err   error
			)
			output := clitest.CaptureStdout(t, func() {
				after, err = PrepareServeRuntimeConfig(t.Context(), before, opts)
			})
			require.NoError(t, err)
			tt.check(t, before, after, output)
		})
	}
}

func TestPrepareRunServeRuntimeConfigRestartPreservesConfiguredURLRewrite(t *testing.T) {
	_, runtimePort, fallback := heldLoopbackPortWithFallback(t)
	require.NoError(t, fallback.Close())
	configuredPort := runtimePort - 1
	publicURL := fmt.Sprintf("https://viewer.example.test:%d", configuredPort)

	got, rtOpts, err := PrepareRunServeRuntimeConfig(t.Context(), config.Config{
		Host:          "127.0.0.1",
		Port:          configuredPort,
		PublicURL:     publicURL,
		PublicOrigins: []string{publicURL},
	}, runtimePort, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rtOpts.Listener.Close() })
	assert.Equal(t, got.Port, rtOpts.Listener.Addr().(*net.TCPAddr).Port,
		"serve must keep the port it reports")
	assert.NotEqual(t, runtimePort, got.Port)
	assert.False(t, got.PortExplicit)
	assert.Equal(t, configuredPort, rtOpts.RequestedPort)
	assert.Equal(t, fmt.Sprintf(
		"https://viewer.example.test:%d", got.Port,
	), got.PublicURL)
	assert.Equal(t, []string{got.PublicURL}, got.PublicOrigins)
	assert.Equal(t, got.PublicURL, strings.TrimRight(managedcaddy.BrowserURL(got), "/"))

	// Release the chosen fallback so the subtest can use it too.
	require.NoError(t, rtOpts.Listener.Close())

	t.Run("explicit zero with a preferred port", func(t *testing.T) {
		url := "https://viewer.example.test:0"
		got, opts, err := PrepareRunServeRuntimeConfig(t.Context(), config.Config{
			Host: "127.0.0.1", Port: 0, PortExplicit: true,
			PublicURL: url, PublicOrigins: []string{url},
		}, runtimePort, nil)
		require.NoError(t, err)
		require.NoError(t, opts.Listener.Close())
		assert.NotEqual(t, runtimePort, got.Port)
		assert.Equal(t, fmt.Sprintf("https://viewer.example.test:%d", got.Port), got.PublicURL)
		assert.Equal(t, []string{got.PublicURL}, got.PublicOrigins)
	})
}

func TestWaitForBackendReadyRejectsUnrelatedHTTPListener(t *testing.T) {
	authHeaders := make(chan string, 1)
	ts := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			select {
			case authHeaders <- r.Header.Get("Authorization"):
			default:
			}
			_, _ = w.Write([]byte("hello"))
		},
	))
	defer ts.Close()

	err := waitForBackendReady(
		t.Context(), testBackendReadyConfig(ts, "persistent-token"),
		server.New(config.Config{}, nil, nil), "", 300*time.Millisecond, nil, //nolint:kennlint // deadlinetest: the foreign listener never presents valid readiness proof, so the deadline must end the wait
	)
	require.Error(t, err,
		"an unrelated HTTP listener must not satisfy backend readiness")
	select {
	case auth := <-authHeaders:
		require.Empty(t, auth,
			"readiness must not disclose the persistent bearer token")
	case <-time.After(time.Second):
		require.Fail(t, "unrelated listener did not receive a readiness request")
	}
}

func TestWaitForBackendReadyRejectsCounterfeitStartupProof(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		},
	))
	defer ts.Close()

	err := waitForBackendReady(
		t.Context(), testBackendReadyConfig(ts, ""),
		server.New(config.Config{}, nil, nil), "", 300*time.Millisecond, nil, //nolint:kennlint // deadlinetest: the foreign listener never presents valid readiness proof, so the deadline must end the wait
	)
	require.Error(t, err,
		"a listener without the server-held proof must not satisfy readiness")
}

func TestWaitForBackendReadyRejectsRedirectToServingServer(t *testing.T) {
	srv := server.New(config.Config{}, nil, nil)
	target := httptest.NewServer(srv.Handler())
	defer target.Close()
	redirector := httptest.NewServer(http.RedirectHandler(
		target.URL+"/_agentsview/startup", http.StatusTemporaryRedirect,
	))
	defer redirector.Close()

	err := waitForBackendReady(
		t.Context(), testBackendReadyConfig(redirector, ""),
		srv, "", 300*time.Millisecond, nil, //nolint:kennlint // deadlinetest: the foreign listener never presents valid readiness proof, so the deadline must end the wait
	)
	require.Error(t, err,
		"a foreign first-hop listener must not relay readiness to the serving server")
}

func TestWaitForBackendReadyAcceptsAuthenticatedServerStartupProof(t *testing.T) {
	const token = "test-token"
	srv := server.New(config.Config{
		RequireAuth: true,
		AuthToken:   token,
	}, nil, nil)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	err := waitForBackendReady(
		t.Context(), testBackendReadyConfig(ts, token),
		srv, "", 2*time.Second, nil,
	)
	require.NoError(t, err,
		"the started server must satisfy readiness without bearer authentication")
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, ts.URL+"/_agentsview/startup", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusNotFound, resp.StatusCode,
		"the temporary startup proof endpoint must be disabled after readiness")
}

func TestStartServerServesThePortClaimedAtPrepare(t *testing.T) {
	var (
		cfg      config.Config
		listener net.Listener
		err      error
	)
	output := clitest.CaptureStdout(t, func() {
		cfg, listener, err = ClaimServeRuntimeConfig(t.Context(),
			config.Config{Host: "127.0.0.1", Port: 0}, ServeRuntimeOptions{})
	})
	require.NoError(t, err)
	defer listener.Close()
	require.Contains(t, output, fmt.Sprintf("Using available port %d", cfg.Port))

	// Startup work runs between choosing the port and serving it. Another
	// process binding the chosen port in that window must not take it.
	address := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	competitor, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", address)
	if err == nil {
		require.NoError(t, competitor.Close())
	}
	require.Error(t, err, "the chosen port must stay held until serve starts")

	srv := server.New(cfg, nil, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	runtime, err := StartServerWithOptionalCaddy(
		ctx, cfg, srv, ServeRuntimeOptions{Mode: "test", Listener: listener},
	)
	require.NoError(t, err)
	require.Equal(t, "http://"+address, runtime.LocalURL)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, runtime.LocalURL+"/api/ping", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	shutdownCtx, shutdownCancel := context.WithTimeout(t.Context(), time.Second)
	defer shutdownCancel()
	require.NoError(t, srv.Shutdown(shutdownCtx))
	require.ErrorIs(t, <-runtime.ServeErrCh, http.ErrServerClosed)
}

func TestStartServerWithOptionalCaddyWaitsForBasePathBackend(t *testing.T) {
	listener, err := server.ListenAvailablePort(t.Context(), "127.0.0.1", 0)
	require.NoError(t, err)
	defer listener.Close()
	port := listener.Addr().(*net.TCPAddr).Port
	cfg := config.Config{
		Host: "127.0.0.1",
		Port: port,
	}
	srv := server.New(cfg, nil, nil, server.WithBasePath("/viewer/"))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	runtime, err := StartServerWithOptionalCaddy(
		ctx, cfg, srv, ServeRuntimeOptions{Mode: "test", BasePath: "/viewer/", Listener: listener},
	)
	require.NoError(t, err,
		"a server mounted below a base path must satisfy backend readiness")

	require.Equal(t, fmt.Sprintf("http://127.0.0.1:%d/viewer", port), runtime.PublicURL)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, runtime.PublicURL+"/api/ping", nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	shutdownCtx, shutdownCancel := context.WithTimeout(
		t.Context(), time.Second,
	)
	defer shutdownCancel()
	require.NoError(t, srv.Shutdown(shutdownCtx))
	require.ErrorIs(t, <-runtime.ServeErrCh, http.ErrServerClosed)
}

func TestServerShutdownDrainsScheduledSync(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		save time.Duration
		want time.Duration
	}{
		{"progress saved", 3 * time.Second, 3 * time.Second},
		{"shared deadline", 8 * time.Second, ServeDrainTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, stop := context.WithCancel(t.Context())
				defer stop()
				served := make(chan error)
				rt := &ServeRuntime{ServeErrCh: served}
				hosts := []config.RemoteHost{{Host: "scheduled", Interval: time.Minute}, {Host: "manual"}}
				rt.StartScheduledSync(ctx, hosts, func(ctx context.Context, host config.RemoteHost) {
					assert.Equal(t, "scheduled", host.Host)
					<-ctx.Done()
					time.Sleep(tc.save)
				})
				synctest.Wait()
				go func() {
					time.Sleep(2 * time.Second)
					served <- http.ErrServerClosed
				}()
				start := time.Now()
				stop()
				require.NoError(t, WaitForServerRuntime(ctx, &server.Server{}, rt))
				assert.Equal(t, tc.want, time.Since(start))
				<-rt.syncDone // Let a pull that outlasted the deadline finish inside the bubble.
			})
		})
	}
}

func TestServerFailureCancelsScheduledSync(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		served := make(chan error, 1)
		rt := &ServeRuntime{ServeErrCh: served}
		saved := make(chan struct{})
		rt.StartScheduledSync(t.Context(), []config.RemoteHost{{Interval: time.Minute}}, func(ctx context.Context, _ config.RemoteHost) {
			<-ctx.Done()
			time.Sleep(time.Second)
			close(saved)
		})
		synctest.Wait()
		served <- net.ErrClosed
		err := WaitForServerRuntime(t.Context(), &server.Server{}, rt)
		require.ErrorIs(t, err, net.ErrClosed)
		select {
		case <-saved:
		default:
			t.Fatal("server returned before the scheduled pull saved progress")
		}
	})
}

func TestHTTPDrainTimeoutDoesNotBlameFinishedSync(t *testing.T) {
	logs := testutil.CaptureLog(t)
	synctest.Test(t, func(t *testing.T) {
		rt := &ServeRuntime{}
		rt.StartScheduledSync(t.Context(), []config.RemoteHost{{Interval: time.Minute}}, func(ctx context.Context, _ config.RemoteHost) {
			<-ctx.Done()
		})
		drain, finish := rt.beginDrain(t.Context())
		<-rt.syncDone
		<-drain.Done()
		finish()
		assert.NotContains(t, logs.String(), "scheduled remote sync shutdown")
	})
}
