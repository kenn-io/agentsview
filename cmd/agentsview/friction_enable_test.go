package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	neturl "net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/friction/review"
	"go.kenn.io/agentsview/internal/server"
)

const frictionPrompt = "Turn on Friction Log? [y/N] "

func atFrictionTerminal(t *testing.T) {
	t.Helper()
	orig := frictionAtTerminal
	frictionAtTerminal = func(*cobra.Command) bool { return true }
	t.Cleanup(func() { frictionAtTerminal = orig })
}

func runFrictionRun(t *testing.T, input string, args ...string) (string, error) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	root := newRootCommand()
	root.SetIn(strings.NewReader(input))
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(append([]string{"friction", "run", "--date", "2026-09-14"}, args...))
	_, err := root.ExecuteC()
	return stdout.String(), err
}

// startFrictionDaemon serves a running local daemon with Friction Log off. A
// restart swaps in a new server built from the saved settings.
func startFrictionDaemon(t *testing.T, canRestart bool) (dataDir, url string, restarts *atomic.Int32) {
	t.Helper()
	dataDir = testDataDir(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	d := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	restarts = new(atomic.Int32)
	var handler atomic.Value
	var build func(config.Config)
	build = func(cfg config.Config) {
		opts := []server.Option{server.WithVersion(server.VersionInfo{Version: version})}
		if canRestart {
			opts = append(opts, server.WithDaemonRestart(func(_ context.Context, saved config.Config) error {
				restarts.Add(1)
				build(saved)
				return nil
			}))
		}
		if cfg.Friction.Enabled {
			opts = append(opts, server.WithFriction(&review.Runner{Store: d, Loc: time.UTC, Now: time.Now, BackfillDays: 7}, nil))
		}
		handler.Store(server.New(cfg, d, nil, opts...).Handler())
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "127.0.0.1:0"
		if r.Header.Get("Origin") != "" {
			r.Header.Set("Origin", "http://127.0.0.1:0")
		}
		handler.Load().(http.Handler).ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	build(config.Config{Host: "127.0.0.1", DataDir: dataDir})
	host, portText, err := net.SplitHostPort(ts.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	writeDaemonRuntimeForTest(t, dataDir, host, port, version, false)
	return dataDir, ts.URL, restarts
}

// savedFrictionEnabled reads the setting from config.toml. Loading the config
// writes unrelated keys, so the file itself may exist either way.
func savedFrictionEnabled(t *testing.T, dataDir string) bool {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dataDir, "config.toml"))
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	require.NoError(t, err)
	var saved struct {
		Friction struct {
			Enabled bool `toml:"enabled"`
		} `toml:"friction"`
	}
	require.NoError(t, toml.Unmarshal(data, &saved))
	return saved.Friction.Enabled
}

func TestFrictionRunTurnsOnRunningServer(t *testing.T) {
	atFrictionTerminal(t)
	dataDir, _, restarts := startFrictionDaemon(t, true)

	stdout, err := runFrictionRun(t, "y\n")

	require.NoError(t, err)
	assert.Contains(t, stdout, frictionPrompt+"Friction Log is on.")
	assert.Contains(t, stdout, "2026-09-14: 0 session(s) scanned")
	assert.EqualValues(t, 1, restarts.Load())
	assert.True(t, savedFrictionEnabled(t, dataDir))
}

func TestFrictionRunTurnsOnExplicitServer(t *testing.T) {
	atFrictionTerminal(t)
	dataDir, url, restarts := startFrictionDaemon(t, true)

	stdout, err := runFrictionRun(t, "y\n", "--server", url)

	require.NoError(t, err)
	assert.Contains(t, stdout, frictionPrompt)
	assert.Contains(t, stdout, "2026-09-14: 0 session(s) scanned")
	assert.EqualValues(t, 1, restarts.Load())
	assert.True(t, savedFrictionEnabled(t, dataDir))
}

func TestFrictionRunWaitsWhenRestartResponseIsLost(t *testing.T) {
	atFrictionTerminal(t)
	_, url, restarts := startFrictionDaemon(t, true)
	target, err := neturl.Parse(url)
	require.NoError(t, err)
	// Rewrite, unlike NewSingleHostReverseProxy, adds no X-Forwarded-For, so
	// the server still sees a localhost request.
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }}
	lossy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/daemon/restart" {
			proxy.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(lossy.Close)

	stdout, err := runFrictionRun(t, "y\n", "--server", lossy.URL)

	require.NoError(t, err)
	assert.Contains(t, stdout, "2026-09-14: 0 session(s) scanned")
	assert.EqualValues(t, 1, restarts.Load())
}

func TestFrictionRunRejectsMalformedDateBeforeAsking(t *testing.T) {
	atFrictionTerminal(t)
	var requests atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requests.Add(1)
	}))
	t.Cleanup(ts.Close)
	for name, args := range map[string][]string{
		"no server":       nil,
		"explicit server": {"--server", ts.URL},
	} {
		t.Run(name, func(t *testing.T) {
			dataDir := testDataDir(t)
			t.Setenv("AGENTSVIEW_NO_DAEMON", "1")

			stdout, err := runFrictionRun(t, "y\n", append(args, "--date", "2026-13-01")...)

			require.ErrorIs(t, err, review.ErrInvalidRunDate)
			assert.Empty(t, stdout)
			assert.False(t, savedFrictionEnabled(t, dataDir))
			assert.Zero(t, requests.Load())
		})
	}
}

func TestFrictionRunRejectsFutureDateBeforeEnabling(t *testing.T) {
	atFrictionTerminal(t)
	dataDir := testDataDir(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	future := time.Now().UTC().AddDate(0, 0, 3).Format(time.DateOnly)

	stdout, err := runFrictionRun(t, "y\n", "--date", future)

	require.ErrorIs(t, err, review.ErrInvalidRunDate)
	assert.NotContains(t, stdout, frictionPrompt)
	assert.False(t, savedFrictionEnabled(t, dataDir))
}

func TestFrictionRunRejectsFutureDateOnServerBeforeEnabling(t *testing.T) {
	atFrictionTerminal(t)
	dataDir, url, restarts := startFrictionDaemon(t, true)
	// Past UTC's next day, so the client-side check cannot be what refuses it
	// in the server's zone: today is never complete anywhere.
	today := time.Now().UTC().Format(time.DateOnly)

	for _, args := range [][]string{{"--server", url}, {}} {
		_, err := runFrictionRun(t, "y\n", append([]string{"--date", today}, args...)...)
		require.ErrorContains(t, err, "is not a complete local day")
		assert.NotContains(t, err.Error(), "turning on Friction Log")
		assert.EqualValues(t, 0, restarts.Load())
		assert.False(t, savedFrictionEnabled(t, dataDir))
	}
}

func TestFrictionRunExplainsRestartFailure(t *testing.T) {
	atFrictionTerminal(t)
	dataDir := testDataDir(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	d := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	srv := server.New(config.Config{Host: "127.0.0.1", DataDir: dataDir}, d, nil,
		server.WithVersion(server.VersionInfo{Version: version}),
		server.WithDaemonRestart(func(context.Context, config.Config) error {
			return errors.New("port 8080 is unavailable")
		}))
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "127.0.0.1:0"
		if r.Header.Get("Origin") != "" {
			r.Header.Set("Origin", "http://127.0.0.1:0")
		}
		srv.Handler().ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)

	_, err := runFrictionRun(t, "y\n", "--server", ts.URL)

	require.ErrorContains(t, err, "port 8080 is unavailable")
	require.ErrorContains(t, err, "restart AgentsView to start reviewing")
	assert.True(t, savedFrictionEnabled(t, dataDir))
}

func TestFrictionRunLeavesServerSettingAlone(t *testing.T) {
	for _, tc := range []struct {
		name       string
		terminal   bool
		canRestart bool
		useServer  bool
		input      string
		args       []string
		asked      bool
		want       string
	}{
		{name: "answered no", terminal: true, canRestart: true, input: "n\n", asked: true, want: "from the Friction Log page"},
		{name: "piped input", canRestart: true, input: "y\n", want: "from the Friction Log page"},
		{name: "dry run", terminal: true, canRestart: true, input: "y\n", args: []string{"--dry-run"}, want: "from the Friction Log page"},
		{name: "json", terminal: true, canRestart: true, input: "y\n", args: []string{"--json"}, want: "from the Friction Log page"},
		{name: "format json", terminal: true, canRestart: true, input: "y\n", args: []string{"--format", "json"}, want: "from the Friction Log page"},
		{name: "server cannot enable", terminal: true, input: "y\n", want: "in config.toml and restart AgentsView"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.terminal {
				atFrictionTerminal(t)
			}
			dataDir, url, restarts := startFrictionDaemon(t, tc.canRestart)
			args := tc.args
			if tc.useServer {
				args = append(args, "--server", url)
			}

			stdout, err := runFrictionRun(t, tc.input, args...)

			require.ErrorContains(t, err, "Friction Log is off")
			require.ErrorContains(t, err, tc.want)
			assert.Equal(t, tc.asked, strings.Contains(stdout, frictionPrompt))
			assert.Zero(t, restarts.Load())
			assert.False(t, savedFrictionEnabled(t, dataDir))
		})
	}
}

func TestFrictionRunBuildsExistingSessionsAfterTurningOn(t *testing.T) {
	atFrictionTerminal(t)
	dataDir := testDataDir(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	d := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	seedUnreviewedSession(t, d, "s1")
	require.NoError(t, d.Close())

	stdout, err := runFrictionRun(t, "y\n")

	require.NoError(t, err)
	assert.Contains(t, stdout, "2026-09-14: 1 session(s) scanned")

	// A run interrupted after saving the setting leaves unreviewed sessions;
	// the next one finishes them without asking.
	d, err = db.Open(t.Context(), filepath.Join(dataDir, "sessions.db"))
	require.NoError(t, err)
	seedUnreviewedSession(t, d, "s2")
	require.NoError(t, d.Close())

	stdout, err = runFrictionRun(t, "", "--rebuild")

	require.NoError(t, err)
	assert.NotContains(t, stdout, frictionPrompt)
	assert.Contains(t, stdout, "2026-09-14: 2 session(s) scanned")
}

func seedUnreviewedSession(t *testing.T, d *db.DB, id string) {
	t.Helper()
	ended := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	dbtest.SeedSessionWithMessages(t, d, id, "proj",
		[]db.Message{
			dbtest.UserMsg(id, 0, "run the tests"),
			dbtest.AsstMsg(id, 1, "done"),
		},
		func(s *db.Session) { s.EndedAt = &ended })
}

func TestFrictionRunBuildsExistingSessionsOnRunningServer(t *testing.T) {
	atFrictionTerminal(t)
	dataDir, _, _ := startFrictionDaemon(t, true)
	d, err := db.Open(t.Context(), filepath.Join(dataDir, "sessions.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Close() })
	seedUnreviewedSession(t, d, "s1")

	stdout, err := runFrictionRun(t, "y\n")

	require.NoError(t, err)
	assert.Contains(t, stdout, "2026-09-14: 1 session(s) scanned")
}

func TestFrictionRunOffersToTurnOnWithoutServer(t *testing.T) {
	for _, tc := range []struct {
		name        string
		config      string
		unreachable bool
		input       string
		asked       bool
		wantErr     string
		enabled     bool
	}{
		{name: "yes", input: "y\n", asked: true, enabled: true},
		{name: "no", input: "n\n", asked: true, wantErr: "set [friction] enabled = true in config.toml"},
		{name: "unsupported archive", config: "archive_content = \"usage\"\n", input: "y\n", wantErr: "this archive doesn't support it"},
		{name: "unresponsive server", unreachable: true, input: "y\n", wantErr: "opening database"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			atFrictionTerminal(t)
			dataDir := testDataDir(t)
			t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
			require.NoError(t, dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db")).Close())
			path := filepath.Join(dataDir, "config.toml")
			require.NoError(t, os.WriteFile(path, []byte(tc.config), 0o600))
			if tc.unreachable {
				writeUnreachableDaemonRuntime(t, dataDir, false)
			}

			stdout, err := runFrictionRun(t, tc.input)

			assert.Equal(t, tc.asked, strings.Contains(stdout, frictionPrompt))
			assert.Equal(t, tc.enabled, savedFrictionEnabled(t, dataDir))
			if tc.enabled {
				require.NoError(t, err)
				assert.Contains(t, stdout, "2026-09-14: 0 session(s) scanned")
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestFrictionRunRefusesNewerServerBeforeAsking(t *testing.T) {
	atFrictionTerminal(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !assert.Equal(t, "/api/v1/version", r.URL.Path, "nothing past the version check") {
			http.Error(w, "unexpected", http.StatusTeapot)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"api_version":` + strconv.Itoa(server.APIVersion+1) + `,"friction_can_enable":true}`))
	}))
	t.Cleanup(ts.Close)

	stdout, err := runFrictionRun(t, "y\n", "--server", ts.URL)

	require.ErrorContains(t, err, "newer than this client supports")
	assert.NotContains(t, stdout, frictionPrompt)
}

func TestFrictionRunRefusesDateOnOlderServerBeforeAsking(t *testing.T) {
	atFrictionTerminal(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !assert.Equal(t, "/api/v1/version", r.URL.Path, "nothing past the version check") {
			http.Error(w, "unexpected", http.StatusTeapot)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"api_version":` + strconv.Itoa(server.FrictionRunDateAPIVersion-1) + `,"friction_can_enable":true}`))
	}))
	t.Cleanup(ts.Close)

	stdout, err := runFrictionRun(t, "y\n", "--server", ts.URL)

	var stderr bytes.Buffer
	writeCLIDiagnostic(&stderr, contextualizeCLIError(nil, err, false))
	assert.Equal(t, "fatal: this server is too old to turn on Friction Log for a single date\n"+
		"hint: upgrade AgentsView on the server, then try again\n", stderr.String())
	assert.NotContains(t, stdout, frictionPrompt)
}

func TestFrictionRunPrintsBuiltDaysBeforeServerConflict(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"friction: findings not yet computed for some sessions: 1 session(s) on 2026-09-14",` +
			`"reports":[{"date":"2026-09-15","written":true,"summary":{"date":"2026-09-15","sessions_scanned":1}}]}`))
	}))
	t.Cleanup(ts.Close)

	var stdout bytes.Buffer
	root := newRootCommand()
	root.SetOut(&stdout)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"friction", "run", "--server", ts.URL})
	_, err := root.ExecuteC()

	require.ErrorContains(t, err, "1 session(s) on 2026-09-14")
	assert.Contains(t, stdout.String(), "2026-09-15: 1 session(s) scanned")
}
