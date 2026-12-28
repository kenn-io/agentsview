// Package managedcaddy runs a Caddy reverse proxy in front of the server, checks
// the listen and proxy settings, and works out the URL that a browser opens.
package managedcaddy

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/kit/consolewindow"
)

const managedCaddyStartGrace = 300 * time.Millisecond

// Process is a Caddy child process that belongs to this server.
type Process struct {
	cancel context.CancelFunc
	errCh  chan error
	guard  caddyGuard
	pid    int
}

// Pid returns the managed Caddy process id, or 0 when no Caddy is running.
// `serve stop` records it so it can terminate an orphaned Caddy if the server
// is force-killed before it can stop Caddy itself.
func (m *Process) Pid() int {
	if m == nil {
		return 0
	}
	return m.pid
}

// caddyGuard ties the managed Caddy child to the server's lifetime. On Windows
// it holds a job-object handle whose closure -- when the server exits for any
// reason, including the uncatchable kill `serve stop` issues there -- tears
// down Caddy with it. On other platforms it is a no-op: `serve stop` shuts the
// server down with SIGTERM, so the server's own cleanup stops Caddy.
type caddyGuard interface{ Close() error }

type noopCaddyGuard struct{}

func (noopCaddyGuard) Close() error { return nil }

// BrowserURL returns the address that a browser on this machine should open.
func BrowserURL(cfg config.Config) string {
	return BrowserURLWithPlatform(cfg, runningInWSL, interfaceIPv4)
}

// BrowserURLWithPlatform is BrowserURL with the platform checks passed in.
func BrowserURLWithPlatform(
	cfg config.Config,
	isWSL func() bool,
	ifaceIPv4 func(string) (string, bool),
) string {
	if cfg.PublicURL != "" {
		return cfg.PublicURL
	}
	host := cfg.Host
	if host == "0.0.0.0" || host == "::" {
		if isWSL != nil && isWSL() {
			if ip, ok := ifaceIPv4("eth0"); ok {
				host = ip
			} else {
				host = "127.0.0.1"
			}
		} else {
			host = "127.0.0.1"
		}
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(cfg.Port))
}

func runningInWSL() bool {
	if os.Getenv("WSL_DISTRO_NAME") != "" {
		return true
	}
	if _, err := os.Stat("/proc/sys/fs/binfmt_misc/WSLInterop"); err == nil {
		return true
	}
	return false
}

func interfaceIPv4(name string) (string, bool) {
	iface, err := net.InterfaceByName(name)
	if err != nil || iface == nil {
		return "", false
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return "", false
	}
	for _, addr := range addrs {
		var ip net.IP
		switch v := addr.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		default:
			continue
		}
		if ip == nil || ip.IsLoopback() {
			continue
		}
		if v4 := ip.To4(); v4 != nil {
			return v4.String(), true
		}
	}
	return "", false
}

// RewriteConfiguredPublicURLPort moves publicURL, and the origins that repeat it,
// from fromPort to toPort. It reports whether the URL used fromPort.
func RewriteConfiguredPublicURLPort(
	publicURL string,
	publicOrigins []string,
	fromPort int,
	toPort int,
) (string, []string, bool, error) {
	if publicURL == "" || fromPort == toPort {
		return publicURL, publicOrigins, false, nil
	}
	u, err := url.Parse(publicURL)
	if err != nil {
		return publicURL, publicOrigins, false, err
	}
	if u == nil || u.Host == "" {
		return publicURL, publicOrigins, false, fmt.Errorf(
			"%q must include a host", publicURL,
		)
	}

	var shouldRewrite bool
	if port := u.Port(); port != "" {
		explicitPort, err := strconv.Atoi(port)
		if err != nil {
			return publicURL, publicOrigins, false, err
		}
		shouldRewrite = explicitPort == fromPort
	} else {
		shouldRewrite = defaultSchemePort(u.Scheme) == fromPort
	}
	if !shouldRewrite {
		return publicURL, publicOrigins, false, nil
	}

	updatedURL := withURLPort(u, toPort)
	updatedOrigins := make([]string, 0, len(publicOrigins))
	replaced := false
	for _, origin := range publicOrigins {
		if origin == publicURL {
			updatedOrigins = append(updatedOrigins, updatedURL)
			replaced = true
			continue
		}
		updatedOrigins = append(updatedOrigins, origin)
	}
	if !replaced {
		updatedOrigins = append(updatedOrigins, updatedURL)
	}
	return updatedURL, updatedOrigins, true, nil
}

// ValidateServeConfig rejects listen and proxy settings that are unsafe or that
// Caddy cannot serve.
func ValidateServeConfig(cfg config.Config) error {
	// A persistent non-loopback bind from config.toml or the environment
	// exposes the API on every restart, so it must not silently ship without
	// authentication. An explicit --host flag stays exempt: it is a deliberate,
	// per-invocation choice and existing behavior.
	if !cfg.HostExplicit && !IsLoopbackHost(cfg.Host) &&
		!cfg.RequireAuth {
		return fmt.Errorf(
			"host = %q exposes the API beyond this machine; set "+
				"require_auth = true in config.toml or "+
				"AGENTSVIEW_REQUIRE_AUTH=true to serve it with bearer-token "+
				"authentication, or use "+
				"the --host flag for a one-off unauthenticated bind",
			cfg.Host,
		)
	}
	if cfg.Proxy.Mode == "" {
		return nil
	}
	if cfg.Proxy.Mode != "caddy" {
		return fmt.Errorf("unsupported proxy mode %q", cfg.Proxy.Mode)
	}
	if cfg.PublicURL == "" {
		return errors.New("managed caddy requires public_url")
	}
	if !IsLoopbackHost(cfg.Host) {
		return fmt.Errorf(
			"managed caddy requires a loopback backend host, got %q",
			cfg.Host,
		)
	}
	bindHost := cfg.Proxy.BindHost
	if strings.TrimSpace(bindHost) == "" {
		bindHost = "127.0.0.1"
	}
	if !IsLoopbackHost(bindHost) &&
		len(cfg.Proxy.AllowedSubnets) == 0 {
		return errors.New("managed caddy non-loopback binds require at least one allowed_subnet")
	}
	if _, err := exec.LookPath(cfg.Proxy.Bin); err != nil {
		return fmt.Errorf(
			"finding caddy binary %q: %w",
			cfg.Proxy.Bin, err,
		)
	}

	u, err := url.Parse(cfg.PublicURL)
	if err != nil {
		return fmt.Errorf("parsing public url: %w", err)
	}
	if u == nil {
		return errors.New("parsing public url: invalid URL")
	}
	switch u.Scheme {
	case "https":
		if cfg.Proxy.TLSCert == "" || cfg.Proxy.TLSKey == "" {
			return errors.New("managed caddy HTTPS mode requires both tls_cert and tls_key")
		}
		if err := requireReadableFile(cfg.Proxy.TLSCert); err != nil {
			return fmt.Errorf("tls_cert: %w", err)
		}
		if err := requireReadableFile(cfg.Proxy.TLSKey); err != nil {
			return fmt.Errorf("tls_key: %w", err)
		}
	case "http":
		if cfg.Proxy.TLSCert != "" || cfg.Proxy.TLSKey != "" {
			return errors.New("managed caddy HTTP mode must not set tls_cert or tls_key")
		}
	default:
		return errors.New("managed caddy requires public_url to use http or https")
	}

	return nil
}

// IsLoopbackHost reports whether host names this machine only.
func IsLoopbackHost(host string) bool {
	switch host {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func requireReadableFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("%s is a directory", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	return f.Close()
}

func managedCaddyConfigPath(dataDir, mode string) string {
	return filepath.Join(dataDir, "managed-caddy", mode, "Caddyfile")
}

func prepareManagedCaddyConfig(
	cfg config.Config,
	mode string,
	backendAddr string,
) (path string, content string, err error) {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		return "", "", errors.New("managed caddy mode must not be empty")
	}

	path = managedCaddyConfigPath(cfg.DataDir, mode)
	content = buildManagedCaddyfile(
		cfg.PublicURL,
		cfg.Proxy.BindHost,
		backendAddr,
		cfg.Proxy.TLSCert,
		cfg.Proxy.TLSKey,
		cfg.Proxy.AllowedSubnets,
	)
	return path, content, nil
}

// Start validates the generated configuration and runs Caddy with it. onStarted
// receives the process ID as soon as Caddy runs.
func Start(
	parent context.Context,
	cfg config.Config,
	mode string,
	onStarted func(int),
) (*Process, error) {
	configPath, content, err := prepareManagedCaddyConfig(
		cfg,
		mode,
		net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)),
	)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(configPath), 0o700); err != nil {
		return nil, fmt.Errorf("creating managed caddy dir: %w", err)
	}
	if err := os.WriteFile(configPath, []byte(content), 0o600); err != nil {
		return nil, fmt.Errorf("writing managed caddy config: %w", err)
	}

	validateCmd := consolewindow.CommandContext(
		parent,
		cfg.Proxy.Bin,
		"validate",
		"--config", configPath,
		"--adapter", "caddyfile",
	)
	if out, err := validateCmd.CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if msg != "" {
			return nil, fmt.Errorf(
				"validating managed caddy config: %w: %s",
				err, msg,
			)
		}
		return nil, fmt.Errorf("validating managed caddy config: %w", err)
	}

	// Caddy outlives parent's cancellation on purpose: Process.Stop owns
	// its lifetime, so the serve runtime stops it in order with the HTTP
	// server shutdown and also releases the process guard.
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	cmd := exec.CommandContext( //nolint:forbidigo // the child writes diagnostics to the parent's console; a hidden console of its own could keep them out of a foreground terminal
		ctx,
		cfg.Proxy.Bin,
		"run",
		"--config", configPath,
		"--adapter", "caddyfile",
	)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("starting managed caddy: %w", err)
	}
	if onStarted != nil {
		onStarted(cmd.Process.Pid)
	}

	// Bind Caddy's lifetime to this server process so it cannot outlive a
	// `serve stop` that kills the server without a graceful shutdown (Windows).
	// Best-effort: a failure leaves the prior behavior, so log and continue.
	guard, gErr := newCaddyGuard(cmd)
	if gErr != nil {
		log.Printf("warning: could not confine managed caddy: %v", gErr)
	}
	if guard == nil {
		guard = noopCaddyGuard{}
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- cmd.Wait()
	}()

	select {
	case err := <-errCh:
		cancel()
		_ = guard.Close()
		if err == nil {
			return nil, errors.New("managed caddy exited immediately")
		}
		return nil, fmt.Errorf("managed caddy exited immediately: %w", err)
	case <-time.After(managedCaddyStartGrace):
	case <-parent.Done():
		cancel()
		_ = guard.Close()
		return nil, parent.Err()
	}

	return &Process{
		cancel: cancel,
		errCh:  errCh,
		guard:  guard,
		pid:    cmd.Process.Pid,
	}, nil
}

// Stop ends Caddy. It is safe on a nil Process.
func (m *Process) Stop() {
	if m == nil {
		return
	}
	if m.cancel != nil {
		m.cancel()
	}
	if m.guard != nil {
		_ = m.guard.Close()
	}
}

// Err delivers the result when Caddy exits.
func (m *Process) Err() <-chan error {
	if m == nil {
		return nil
	}
	return m.errCh
}

func buildManagedCaddyfile(
	publicURL string,
	bindHost string,
	backendAddr string,
	tlsCert string,
	tlsKey string,
	allowedSubnets []string,
) string {
	var b strings.Builder
	b.WriteString("{\n")
	b.WriteString("\tadmin off\n")
	b.WriteString("\tauto_https off\n")
	// Caddy logs the full request URI on proxy errors, and its output lands
	// in the daemon log. Event streams accept the bearer token as ?token=
	// for native EventSource clients, so drop that parameter from logs.
	// Caddy before 2.8 needs the fields block and an explicit wrap encoder;
	// JSON is what Caddy already writes when its output is not a terminal.
	b.WriteString("\tlog default {\n")
	b.WriteString("\t\tformat filter {\n")
	b.WriteString("\t\t\twrap json\n")
	b.WriteString("\t\t\tfields {\n")
	b.WriteString("\t\t\t\trequest>uri query {\n")
	b.WriteString("\t\t\t\t\tdelete token\n")
	b.WriteString("\t\t\t\t}\n")
	b.WriteString("\t\t\t}\n")
	b.WriteString("\t\t}\n")
	b.WriteString("\t}\n")
	b.WriteString("}\n\n")
	b.WriteString(publicURL)
	b.WriteString(" {\n")
	if bindHost != "" {
		fmt.Fprintf(&b, "\tbind %s\n", bindHost)
	}
	if len(allowedSubnets) > 0 {
		b.WriteString("\t@blocked not remote_ip")
		for _, subnet := range allowedSubnets {
			b.WriteString(" ")
			b.WriteString(subnet)
		}
		b.WriteString("\n")
		b.WriteString("\trespond @blocked \"Forbidden\" 403\n")
	}
	if tlsCert != "" || tlsKey != "" {
		fmt.Fprintf(
			&b,
			"\ttls %s %s\n",
			strconv.Quote(tlsCert),
			strconv.Quote(tlsKey),
		)
	}
	fmt.Fprintf(&b, "\treverse_proxy %s\n", backendAddr)
	b.WriteString("}\n")
	return b.String()
}

// WaitForLocalPort waits until the port accepts connections, or until errCh
// reports that the service exited.
func WaitForLocalPort(
	ctx context.Context,
	host string,
	port int,
	timeout time.Duration,
	errCh <-chan error,
) error {
	deadline := time.Now().Add(timeout)
	address := net.JoinHostPort(readinessProbeHost(host), strconv.Itoa(port))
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
		conn, err := (&net.Dialer{Timeout: 200 * time.Millisecond}).DialContext(ctx, "tcp", address)
		if err == nil {
			conn.Close()
			return nil
		}
		lastErr = err
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case err := <-errCh:
			timer.Stop()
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
		case <-timer.C:
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("timed out waiting for %s", address)
	}
	return lastErr
}

func readinessProbeHost(host string) string {
	switch host {
	case "", "0.0.0.0":
		return "127.0.0.1"
	case "::":
		return "::1"
	default:
		return host
	}
}

func defaultSchemePort(scheme string) int {
	if strings.EqualFold(scheme, "https") {
		return 443
	}
	return 80
}

func withURLPort(u *url.URL, port int) string {
	host := u.Hostname()
	if host == "" {
		return u.String()
	}
	scheme := strings.ToLower(u.Scheme)
	defaultPort := defaultSchemePort(scheme)
	if port == defaultPort {
		return scheme + "://" + hostLiteral(host)
	}
	return scheme + "://" + net.JoinHostPort(host, strconv.Itoa(port))
}

func hostLiteral(host string) string {
	if strings.Contains(host, ":") {
		return "[" + host + "]"
	}
	return host
}

// PublicURLPort returns the port of publicURL, or the default for its scheme.
func PublicURLPort(publicURL string) (int, error) {
	u, err := url.Parse(publicURL)
	if err != nil {
		return 0, err
	}
	if u == nil {
		return 0, errors.New("invalid public URL")
	}
	if port := u.Port(); port != "" {
		return strconv.Atoi(port)
	}
	return defaultSchemePort(u.Scheme), nil
}
