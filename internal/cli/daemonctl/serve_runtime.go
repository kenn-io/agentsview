package daemonctl

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/chromehost"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/managedcaddy"
	"go.kenn.io/agentsview/internal/server"
)

// ServeDrainTimeout bounds how long a stopping server waits for open requests and scheduled pulls.
var ServeDrainTimeout = 5 * time.Second

type ServeRuntimeOptions struct {
	Mode           string
	BasePath       string
	RequestedPort  int
	OnCaddyStarted func(int)
	// Listener holds the serve port from ClaimServeRuntimeConfig. When it is
	// nil the server binds cfg.Host and cfg.Port itself.
	Listener net.Listener
}

type ServeRuntime struct {
	Cfg        config.Config
	LocalURL   string
	PublicURL  string
	ServeErrCh <-chan error
	Caddy      *managedcaddy.Process

	cancelSync context.CancelFunc
	syncDone   chan struct{}
}

// StartScheduledSync runs each configured ticker until the daemon stops.
func (rt *ServeRuntime) StartScheduledSync(ctx context.Context, hosts []config.RemoteHost, run func(context.Context, config.RemoteHost)) {
	if len(hosts) == 0 {
		return
	}
	ctx, rt.cancelSync = context.WithCancel(ctx)
	rt.syncDone = make(chan struct{})
	go func() {
		defer close(rt.syncDone)
		var workers sync.WaitGroup
		for _, host := range hosts {
			if host.Interval > 0 {
				workers.Go(func() { run(ctx, host) })
			}
		}
		workers.Wait()
	}()
}

// Cancel pulls immediately so they can save progress while HTTP requests drain.
// The caller defers the join until HTTP shutdown has used its share of the deadline.
func (rt *ServeRuntime) beginDrain(ctx context.Context) (context.Context, func()) {
	drain, cancel := context.WithTimeout(context.WithoutCancel(ctx), ServeDrainTimeout)
	if rt.cancelSync == nil {
		return drain, cancel
	}
	rt.cancelSync()
	return drain, func() {
		defer cancel()
		select {
		case <-rt.syncDone:
		case <-drain.Done():
			// HTTP shutdown may have exhausted the deadline after the pulls finished.
			select {
			case <-rt.syncDone:
			default:
				log.Printf("scheduled remote sync shutdown: %v", drain.Err())
			}
		}
	}
}

func PrepareRunServeRuntimeConfig(ctx context.Context,
	cfg config.Config,
	restartPort int,
	onCaddyStarted func(int),
) (config.Config, ServeRuntimeOptions, error) {
	cfg, requestedPort := applyServeRestartPort(cfg, restartPort)
	opts := ServeRuntimeOptions{
		Mode:           "serve",
		RequestedPort:  requestedPort,
		OnCaddyStarted: onCaddyStarted,
	}
	prepared, listener, err := ClaimServeRuntimeConfig(ctx, cfg, opts)
	opts.Listener = listener
	return prepared, opts, err
}

// PrepareServeRuntimeConfig applies the port policy without keeping the port,
// for callers that only check whether serve could start. A server must use
// ClaimServeRuntimeConfig so it keeps the port it was given.
func PrepareServeRuntimeConfig(ctx context.Context,
	cfg config.Config,
	opts ServeRuntimeOptions,
) (config.Config, error) {
	prepared, listener, err := ClaimServeRuntimeConfig(ctx, cfg, opts)
	if err != nil {
		return prepared, err
	}
	if err := listener.Close(); err != nil {
		return prepared, fmt.Errorf("release port %d on %s: %w", prepared.Port, prepared.Host, err)
	}
	return prepared, nil
}

// ClaimServeRuntimeConfig picks the serve port and returns the listener that
// holds it. The caller serves that listener through
// ServeRuntimeOptions.Listener and closes it if serve never starts. Holding
// the port from the moment it is chosen keeps another process from binding it
// while startup work runs before the server begins accepting connections.
func ClaimServeRuntimeConfig(ctx context.Context,
	cfg config.Config,
	opts ServeRuntimeOptions,
) (config.Config, net.Listener, error) {
	requestedPort := opts.RequestedPort

	listener, err := server.ListenAvailablePort(ctx, cfg.Host, cfg.Port)
	if err != nil {
		return cfg, nil, err
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if cfg.PortExplicit && cfg.Port != 0 && port != cfg.Port {
		return cfg, nil, errors.Join(fmt.Errorf(
			"requested port %d on %s is unavailable; choose another --port or use --port 0",
			cfg.Port, cfg.Host,
		), listener.Close())
	}
	if port != cfg.Port {
		if cfg.Port == 0 {
			fmt.Printf("Using available port %d\n", port)
		} else {
			fmt.Printf("Port %d in use, using %d\n", cfg.Port, port)
		}
	}
	cfg.Port = port

	if cfg.Proxy.Mode == "" && cfg.PublicURL != "" {
		updatedURL, updatedOrigins, changed, err := managedcaddy.RewriteConfiguredPublicURLPort(
			cfg.PublicURL,
			cfg.PublicOrigins,
			requestedPort,
			cfg.Port,
		)
		if err != nil {
			return cfg, nil, errors.Join(fmt.Errorf("invalid public url: %w", err), listener.Close())
		}
		if changed {
			cfg.PublicURL = updatedURL
			cfg.PublicOrigins = updatedOrigins
		}
	}

	return cfg, listener, nil
}

// StartChromeHost listens for the Chrome native host only after
// `agentsview chrome setup` wrote its launcher. Without the launcher Chrome
// cannot start the relay, so the socket would serve nobody.
func StartChromeHost(ctx context.Context, dataDir string, srv *server.Server) error {
	if _, err := os.Stat(chromehost.LauncherPath(dataDir)); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	socket, err := chromehost.SocketPath(dataDir)
	if err != nil {
		return err
	}
	WarnStaleChromeLauncher(dataDir, socket)
	return srv.ServeChromeHost(ctx, socket)
}

func StartServerWithOptionalCaddy(
	ctx context.Context,
	cfg config.Config,
	srv *server.Server,
	opts ServeRuntimeOptions,
) (*ServeRuntime, error) {
	if policyFile := os.Getenv("AGENTSVIEW_MACHINE_SIGNING_POLICY"); policyFile != "" {
		if _, err := srv.StartRestrictedListener(ctx, policyFile); err != nil {
			return nil, err
		}
	}
	if opts.Mode == "serve" {
		if err := StartChromeHost(ctx, cfg.DataDir, srv); err != nil {
			log.Printf("Chrome host unavailable: %v", err)
		}
	}
	serveErrCh := make(chan error, 1)
	go func() {
		if opts.Listener != nil {
			serveErrCh <- srv.Serve(opts.Listener)
			return
		}
		serveErrCh <- srv.ListenAndServe()
	}()

	if err := waitForBackendReady(
		ctx, cfg, srv, opts.BasePath, 5*time.Second, serveErrCh,
	); err != nil {
		// Shutdown runs after ctx may be canceled, so keep its values but not
		// its cancellation.
		shutdownCtx, cancel := context.WithTimeout(
			context.WithoutCancel(ctx), 5*time.Second,
		)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		if errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, fmt.Errorf("server failed to start: %w", err)
	}

	var caddy *managedcaddy.Process
	if cfg.Proxy.Mode == "caddy" {
		var err error
		caddy, err = managedcaddy.Start(
			ctx, cfg, opts.Mode, opts.OnCaddyStarted,
		)
		if err != nil {
			// Shutdown runs after ctx may be canceled, so keep its values but not
			// its cancellation.
			shutdownCtx, cancel := context.WithTimeout(
				context.WithoutCancel(ctx), 5*time.Second,
			)
			defer cancel()
			_ = srv.Shutdown(shutdownCtx)
			return nil, fmt.Errorf("managed caddy error: %w", err)
		}

		publicPort, err := managedcaddy.PublicURLPort(cfg.PublicURL)
		if err != nil {
			// Shutdown runs after ctx may be canceled, so keep its values but not
			// its cancellation.
			shutdownCtx, cancel := context.WithTimeout(
				context.WithoutCancel(ctx), 5*time.Second,
			)
			defer cancel()
			caddy.Stop()
			_ = srv.Shutdown(shutdownCtx)
			return nil, fmt.Errorf("invalid public url: %w", err)
		}
		if err := managedcaddy.WaitForLocalPort(
			ctx,
			cfg.Proxy.BindHost,
			publicPort,
			5*time.Second,
			caddy.Err(),
		); err != nil {
			// Shutdown runs after ctx may be canceled, so keep its values but not
			// its cancellation.
			shutdownCtx, cancel := context.WithTimeout(
				context.WithoutCancel(ctx), 5*time.Second,
			)
			defer cancel()
			caddy.Stop()
			_ = srv.Shutdown(shutdownCtx)
			if errors.Is(err, context.Canceled) {
				return nil, err
			}
			return nil, fmt.Errorf("managed caddy error: %w", err)
		}
	}

	return &ServeRuntime{
		Cfg:        cfg,
		LocalURL:   fmt.Sprintf("http://%s:%d", cfg.Host, cfg.Port),
		PublicURL:  strings.TrimRight(managedcaddy.BrowserURL(cfg), "/") + strings.TrimRight(opts.BasePath, "/"),
		ServeErrCh: serveErrCh,
		Caddy:      caddy,
	}, nil
}

// waitForBackendReady waits until the started HTTP server proves that the
// readiness request reached this Server instance. The proof uses a temporary
// server-held secret, so a colliding listener never receives the persistent
// bearer token.
func waitForBackendReady(
	ctx context.Context,
	cfg config.Config,
	srv *server.Server,
	basePath string,
	timeout time.Duration,
	errCh <-chan error,
) error {
	if err := srv.EnableStartupProbe(); err != nil {
		return err
	}
	defer srv.DisableStartupProbe()

	deadline := time.Now().Add(timeout)
	address := net.JoinHostPort(
		runtimestate.ProbeHostForDial(cfg.Host), strconv.Itoa(cfg.Port),
	)
	transport := &http.Transport{}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   200 * time.Millisecond,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	api, err := apiclient.NewHTTPClient("http://"+address+strings.TrimRight(basePath, "/"), "", client)
	if err != nil {
		return err
	}
	var lastErr error
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errCh:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err == nil {
				return fmt.Errorf(
					"service exited before becoming ready on %s",
					address,
				)
			}
			return err
		default:
		}
		challenge, expectedProof, err := srv.StartupProbeChallenge()
		if err != nil {
			return err
		}
		response, err := api.GetStartupProbeWithResponse(ctx, &apiclient.GetStartupProbeRequestOptions{
			Header: &apiclient.GetStartupProbeHeaders{XAgentsViewStartupChallenge: challenge},
		})
		if response != nil {
			resp := response.HTTPResponse
			if resp.StatusCode != http.StatusNoContent {
				err = fmt.Errorf(
					"startup probe on %s returned status %d",
					address, resp.StatusCode,
				)
			} else if !server.ValidStartupProbeResponse(resp, expectedProof) {
				err = fmt.Errorf("startup probe on %s returned an invalid proof", address)
			} else {
				return nil
			}
		}
		lastErr = err
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("timed out waiting for %s", address)
	}
	return lastErr
}

func WaitForServerRuntime(
	ctx context.Context,
	srv *server.Server,
	rt *ServeRuntime,
) error {
	var caddyErrCh <-chan error
	if rt.Caddy != nil {
		caddyErrCh = rt.Caddy.Err()
	}

	select {
	case err := <-rt.ServeErrCh:
		_, finish := rt.beginDrain(ctx)
		defer finish()
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			if rt.Caddy != nil {
				rt.Caddy.Stop()
			}
			return fmt.Errorf("server error: %w", err)
		}
		if rt.Caddy != nil {
			rt.Caddy.Stop()
		}
		return nil
	case err := <-caddyErrCh:
		shutdownCtx, finish := rt.beginDrain(ctx)
		defer finish()
		_ = srv.Shutdown(shutdownCtx)
		if ctx.Err() != nil {
			if serveErr := <-rt.ServeErrCh; serveErr != nil &&
				!errors.Is(serveErr, http.ErrServerClosed) {
				return fmt.Errorf("server error: %w", serveErr)
			}
			return nil
		}
		if err != nil {
			return fmt.Errorf("managed caddy error: %w", err)
		}
		return errors.New("managed caddy exited unexpectedly")
	case <-ctx.Done():
		shutdownCtx, finish := rt.beginDrain(ctx)
		defer finish()
		if rt.Caddy != nil {
			rt.Caddy.Stop()
		}
		if err := srv.Shutdown(shutdownCtx); err != nil &&
			!errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("server shutdown error: %w", err)
		}
		if err := <-rt.ServeErrCh; err != nil &&
			!errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("server error: %w", err)
		}
		return nil
	}
}

// WarnStaleChromeLauncher logs when chrome setup wrote a launcher that relays
// to a different socket than this server listens on, such as the
// ~/av-chrome-<hash> fallback that earlier builds used.
func WarnStaleChromeLauncher(dataDir, socket string) {
	path := chromehost.LauncherPath(dataDir)
	launcher, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		log.Printf("Chrome host launcher: %v", err)
		return
	}
	if !chromehost.LauncherTargets(string(launcher), socket, runtime.GOOS) {
		log.Printf("Chrome sync will not connect: %s points to a different socket than %s. Run `agentsview source chrome setup`, then reload the extension at chrome://extensions", path, socket)
	}
	if program := chromehost.MissingLauncherProgram(string(launcher)); program != "" {
		log.Printf("Chrome launcher %s points to %s, which no longer exists. If Chrome sync won't connect, run `agentsview source chrome setup`, or click Set up Chrome in Import conversations, from the install you want to keep.", path, program)
	}
}

func applyServeRestartPort(cfg config.Config, port int) (config.Config, int) {
	requestedPort := cfg.Port
	if port > 0 {
		cfg.Port = port
		cfg.PortExplicit = false
	}
	return cfg, requestedPort
}

func EnsureServeAuthToken(cfg *config.Config) error {
	if cfg == nil || cfg.AuthToken != "" {
		return nil
	}
	return cfg.EnsureAuthToken()
}
