package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/chromehost"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/server"
)

type serveRuntimeOptions struct {
	Mode           string
	BasePath       string
	RequestedPort  int
	OnCaddyStarted func(int)
	// Listener holds the serve port from claimServeRuntimeConfig. When it is
	// nil the server binds cfg.Host and cfg.Port itself.
	Listener net.Listener
}

type serveRuntime struct {
	Cfg        config.Config
	LocalURL   string
	PublicURL  string
	ServeErrCh <-chan error
	Caddy      *managedCaddy
}

func prepareRunServeRuntimeConfig(ctx context.Context,
	cfg config.Config,
	restartPort int,
	onCaddyStarted func(int),
) (config.Config, serveRuntimeOptions, error) {
	cfg, requestedPort := applyServeRestartPort(cfg, restartPort)
	opts := serveRuntimeOptions{
		Mode:           "serve",
		RequestedPort:  requestedPort,
		OnCaddyStarted: onCaddyStarted,
	}
	prepared, listener, err := claimServeRuntimeConfig(ctx, cfg, opts)
	opts.Listener = listener
	return prepared, opts, err
}

// prepareServeRuntimeConfig applies the port policy without keeping the port,
// for callers that only check whether serve could start. A server must use
// claimServeRuntimeConfig so it keeps the port it was given.
func prepareServeRuntimeConfig(ctx context.Context,
	cfg config.Config,
	opts serveRuntimeOptions,
) (config.Config, error) {
	prepared, listener, err := claimServeRuntimeConfig(ctx, cfg, opts)
	if err != nil {
		return prepared, err
	}
	if err := listener.Close(); err != nil {
		return prepared, fmt.Errorf("release port %d on %s: %w", prepared.Port, prepared.Host, err)
	}
	return prepared, nil
}

// claimServeRuntimeConfig picks the serve port and returns the listener that
// holds it. The caller serves that listener through
// serveRuntimeOptions.Listener and closes it if serve never starts. Holding
// the port from the moment it is chosen keeps another process from binding it
// while startup work runs before the server begins accepting connections.
func claimServeRuntimeConfig(ctx context.Context,
	cfg config.Config,
	opts serveRuntimeOptions,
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
		updatedURL, updatedOrigins, changed, err := rewriteConfiguredPublicURLPort(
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

// startChromeHost listens for the Chrome native host only after
// `agentsview chrome setup` wrote its launcher. Without the launcher Chrome
// cannot start the relay, so the socket would serve nobody.
func startChromeHost(ctx context.Context, dataDir string, srv *server.Server) error {
	if _, err := os.Stat(chromehost.LauncherPath(dataDir)); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	socket, err := chromehost.SocketPath(dataDir)
	if err != nil {
		return err
	}
	warnStaleChromeLauncher(dataDir, socket)
	return srv.ServeChromeHost(ctx, socket)
}

// setupChromeHost listens for the extension until ctx ends, then writes
// Chrome's files, so a running server needs no restart after setup. It
// listens first so a failure leaves Chrome's existing registration alone.
func setupChromeHost(ctx context.Context, dataDir string, srv *server.Server, setup func(string) (string, error)) (string, error) {
	socket, err := chromehost.SocketPath(dataDir)
	if err != nil {
		return "", err
	}
	if err := srv.ServeChromeHost(ctx, socket); err != nil {
		return "", err
	}
	return setup(dataDir)
}

func startServerWithOptionalCaddy(
	ctx context.Context,
	cfg config.Config,
	srv *server.Server,
	opts serveRuntimeOptions,
) (*serveRuntime, error) {
	if policyFile := os.Getenv("AGENTSVIEW_MACHINE_SIGNING_POLICY"); policyFile != "" {
		if _, err := srv.StartRestrictedListener(ctx, policyFile); err != nil {
			return nil, err
		}
	}
	if opts.Mode == "serve" {
		if err := startChromeHost(ctx, cfg.DataDir, srv); err != nil {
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

	var caddy *managedCaddy
	if cfg.Proxy.Mode == "caddy" {
		var err error
		caddy, err = startManagedCaddy(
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

		publicPort, err := publicURLPort(cfg.PublicURL)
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
		if err := waitForLocalPort(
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

	return &serveRuntime{
		Cfg:        cfg,
		LocalURL:   fmt.Sprintf("http://%s:%d", cfg.Host, cfg.Port),
		PublicURL:  strings.TrimRight(browserURL(cfg), "/") + strings.TrimRight(opts.BasePath, "/"),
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
		probeHostForDial(cfg.Host), strconv.Itoa(cfg.Port),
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

func waitForServerRuntime(
	ctx context.Context,
	srv *server.Server,
	rt *serveRuntime,
) error {
	var caddyErrCh <-chan error
	if rt.Caddy != nil {
		caddyErrCh = rt.Caddy.Err()
	}

	select {
	case err := <-rt.ServeErrCh:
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
		// Shutdown runs after ctx may be canceled, so keep its values but not
		// its cancellation.
		shutdownCtx, cancel := context.WithTimeout(
			context.WithoutCancel(ctx), 5*time.Second,
		)
		defer cancel()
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
		// Shutdown runs after ctx may be canceled, so keep its values but not
		// its cancellation.
		shutdownCtx, cancel := context.WithTimeout(
			context.WithoutCancel(ctx), 5*time.Second,
		)
		defer cancel()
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
