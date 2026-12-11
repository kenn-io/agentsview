package main

import (
	"bytes"
	"context"
	"errors"
	"io"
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
	"testing/synctest"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/apiclient"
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

// frictionDaemon is a running local daemon with Friction Log off.
type frictionDaemon struct {
	dataDir, url string
	restarts     atomic.Int32
	requests     atomic.Int32
}

// startFrictionDaemon serves a running local daemon with Friction Log off. A
// restart swaps in a new server built from the saved settings, or fails with
// restartErr when set. canRestart false leaves the server unable to restart.
func startFrictionDaemon(t *testing.T, canRestart bool, restartErr ...error) *frictionDaemon {
	t.Helper()
	fd := &frictionDaemon{dataDir: testDataDir(t)}
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	d := dbtest.OpenTestDBAt(t, filepath.Join(fd.dataDir, "sessions.db"))
	var handler atomic.Value
	var build func(config.Config)
	build = func(cfg config.Config) {
		opts := []server.Option{server.WithVersion(server.VersionInfo{Version: version})}
		if canRestart {
			opts = append(opts, server.WithDaemonRestart(func(_ context.Context, saved config.Config) error {
				fd.restarts.Add(1)
				if len(restartErr) > 0 {
					return restartErr[0]
				}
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
		fd.requests.Add(1)
		r.Host = "127.0.0.1:0"
		if r.Header.Get("Origin") != "" {
			r.Header.Set("Origin", "http://127.0.0.1:0")
		}
		handler.Load().(http.Handler).ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	fd.url = ts.URL
	build(config.Config{Host: "127.0.0.1", DataDir: fd.dataDir})
	host, portText, err := net.SplitHostPort(ts.Listener.Addr().String())
	require.NoError(t, err)
	port, err := strconv.Atoi(portText)
	require.NoError(t, err)
	writeDaemonRuntimeForTest(t, fd.dataDir, host, port, version, false)
	return fd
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
	// dropping forwards the matching request, then drops its response.
	dropping := func(method, path string) func(t *testing.T, url string) string {
		return func(t *testing.T, url string) string {
			t.Helper()
			target, err := neturl.Parse(url)
			require.NoError(t, err)
			// Rewrite, unlike NewSingleHostReverseProxy, adds no X-Forwarded-For,
			// so the server still sees a localhost request.
			proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }}
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == method && r.URL.Path == path {
					proxy.ServeHTTP(httptest.NewRecorder(), r)
					panic(http.ErrAbortHandler)
				}
				proxy.ServeHTTP(w, r)
			}))
			t.Cleanup(ts.Close)
			return ts.URL
		}
	}
	for _, tc := range []struct {
		name         string
		server       func(t *testing.T, url string) string
		restartErr   error
		wantErr      []string
		wantRestarts int32
		rerun        bool
	}{
		{name: "discovered daemon", wantRestarts: 1},
		{name: "explicit server", server: func(_ *testing.T, url string) string { return url }, wantRestarts: 1},
		{name: "lost restart response", server: dropping(http.MethodPost, "/api/v1/daemon/restart"), wantRestarts: 1},
		{
			name:         "restart fails",
			server:       func(_ *testing.T, url string) string { return url },
			restartErr:   errors.New("port 8080 is unavailable"),
			wantErr:      []string{"port 8080 is unavailable", "restart AgentsView to start reviewing"},
			wantRestarts: 1,
		},
		{
			name:    "lost settings response",
			server:  dropping(http.MethodPut, "/api/v1/settings"),
			wantErr: []string{"Friction Log may be on", "run this command again"},
			rerun:   true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			atFrictionTerminal(t)
			var restartErr []error
			if tc.restartErr != nil {
				restartErr = append(restartErr, tc.restartErr)
			}
			fd := startFrictionDaemon(t, true, restartErr...)
			d, err := db.Open(t.Context(), filepath.Join(fd.dataDir, "sessions.db"))
			require.NoError(t, err)
			t.Cleanup(func() { _ = d.Close() })
			seedUnreviewedSession(t, d, "s1")
			var args []string
			if tc.server != nil {
				args = []string{"--server", tc.server(t, fd.url)}
			}

			stdout, err := runFrictionRun(t, "y\n", args...)

			assert.Equal(t, tc.wantRestarts, fd.restarts.Load())
			assert.True(t, savedFrictionEnabled(t, fd.dataDir))
			if tc.wantErr != nil {
				for _, want := range tc.wantErr {
					require.ErrorContains(t, err, want)
				}
				if tc.rerun {
					// Running it again finishes turning Friction Log on.
					_, err = runFrictionRun(t, "y\n", "--server", fd.url)
					require.NoError(t, err)
					assert.EqualValues(t, 1, fd.restarts.Load())
				}
				return
			}
			require.NoError(t, err)
			assert.Contains(t, stdout, frictionPrompt)
			assert.Contains(t, stdout, "2026-09-14: 1 session(s) scanned")
		})
	}
}

func TestFrictionRunRejectsBadDateBeforeEnabling(t *testing.T) {
	// Three days ahead is past tomorrow in every zone, whatever zone the
	// server resolves.
	future := time.Now().UTC().AddDate(0, 0, 3).Format(time.DateOnly)
	for _, tc := range []struct {
		name, date, want string
		server           bool
		serverAsked      bool
	}{
		{name: "malformed, no server", date: "2026-13-01", want: "is not YYYY-MM-DD"},
		{name: "malformed, explicit server", date: "2026-13-01", want: "is not YYYY-MM-DD", server: true},
		{name: "future, no server", date: future, want: "is not a complete local day"},
		{name: "future, explicit server", date: future, want: "is not a complete local day", server: true, serverAsked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			atFrictionTerminal(t)
			args := []string{"--date", tc.date}
			var dataDir string
			var restarts, requests *atomic.Int32
			if tc.server {
				fd := startFrictionDaemon(t, true)
				dataDir, restarts, requests = fd.dataDir, &fd.restarts, &fd.requests
				args = append(args, "--server", fd.url)
			} else {
				dataDir = testDataDir(t)
				t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
				dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
			}

			stdout, err := runFrictionRun(t, "y\n", args...)

			require.ErrorContains(t, err, tc.want)
			if !tc.serverAsked {
				require.ErrorIs(t, err, review.ErrInvalidRunDate)
			}
			// Only the server can judge a well-formed date in its own zone, and
			// it does so on the save that follows the prompt.
			assert.Equal(t, tc.serverAsked, strings.Contains(stdout, frictionPrompt))
			assert.NotContains(t, err.Error(), "turning on Friction Log")
			assert.False(t, savedFrictionEnabled(t, dataDir))
			if tc.server {
				assert.EqualValues(t, 0, restarts.Load())
				assert.Equal(t, tc.serverAsked, requests.Load() > 0, "the server is asked only to check a well-formed date")
			}
		})
	}
}

func TestFrictionRunLeavesServerSettingAlone(t *testing.T) {
	for _, tc := range []struct {
		name       string
		terminal   bool
		canRestart bool
		input      string
		args       []string
		asked      bool
	}{
		{name: "answered no", terminal: true, canRestart: true, input: "n\n", asked: true},
		{name: "piped input", canRestart: true, input: "y\n"},
		{name: "dry run", terminal: true, canRestart: true, input: "y\n", args: []string{"--dry-run"}},
		{name: "json", terminal: true, canRestart: true, input: "y\n", args: []string{"--json"}},
		{name: "format json", terminal: true, canRestart: true, input: "y\n", args: []string{"--format", "json"}},
		{name: "server cannot enable", terminal: true, input: "y\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.terminal {
				atFrictionTerminal(t)
			}
			fd := startFrictionDaemon(t, tc.canRestart)

			stdout, err := runFrictionRun(t, tc.input, tc.args...)

			require.ErrorContains(t, err, "Friction Log is off")
			assert.Equal(t, tc.asked, strings.Contains(stdout, frictionPrompt))
			assert.Zero(t, fd.restarts.Load())
			assert.False(t, savedFrictionEnabled(t, fd.dataDir))
		})
	}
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

func TestFrictionRunFinishesInterruptedReviewWithoutAsking(t *testing.T) {
	// An earlier run saved the setting and stopped before reviewing; the next
	// one finishes the sessions without asking.
	atFrictionTerminal(t)
	dataDir := testDataDir(t)
	t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
	d := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	seedUnreviewedSession(t, d, "s1")
	require.NoError(t, d.Close())
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte("[friction]\nenabled = true\n"), 0o600))

	stdout, err := runFrictionRun(t, "", "--rebuild")

	require.NoError(t, err)
	assert.NotContains(t, stdout, frictionPrompt)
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
			d := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
			seedUnreviewedSession(t, d, "s1")
			require.NoError(t, d.Close())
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
				assert.Contains(t, stdout, "2026-09-14: 1 session(s) scanned")
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestFrictionRunRefusesServerVersionBeforeAsking(t *testing.T) {
	for _, tc := range []struct {
		name       string
		apiVersion int
		check      func(*testing.T, error)
	}{
		{"newer API", server.APIVersion + 1, func(t *testing.T, err error) {
			t.Helper()
			require.ErrorContains(t, err, "newer than this client supports")
		}},
		{"older API", server.FrictionRunDateAPIVersion - 1, func(t *testing.T, err error) {
			t.Helper()
			var stderr bytes.Buffer
			writeCLIDiagnostic(&stderr, contextualizeCLIError(nil, err, false))
			assert.Equal(t, "fatal: this server is too old to turn on Friction Log for a single date\n"+
				"hint: upgrade AgentsView on the server, then try again\n", stderr.String())
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			atFrictionTerminal(t)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !assert.Equal(t, "/api/v1/version", r.URL.Path, "nothing past the version check") {
					http.Error(w, "unexpected", http.StatusTeapot)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"api_version":` + strconv.Itoa(tc.apiVersion) + `,"friction_can_enable":true}`))
			}))
			t.Cleanup(ts.Close)

			stdout, err := runFrictionRun(t, "y\n", "--server", ts.URL)

			require.Error(t, err)
			tc.check(t, err)
			assert.NotContains(t, stdout, frictionPrompt)
		})
	}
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

func unchangedInstanceClient(t *testing.T, onPing func()) *apiclient.Client {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if onPing != nil {
			onPing()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"instance_id":"00000000-0000-0000-0000-000000000001"}`))
	}))
	t.Cleanup(ts.Close)
	api, err := apiclient.NewHTTPClient(ts.URL, "", &http.Client{})
	require.NoError(t, err)
	return api
}

func TestFrictionRunPrintsProgressDuringSlowRestart(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	// The ping follows the progress line, so cancelling there ends the wait
	// after the line is printed, whatever the load.
	api := unchangedInstanceClient(t, cancel)
	progressCh := make(chan time.Time, 1)
	progressCh <- time.Now()

	var buf bytes.Buffer
	err := waitForFrictionRestart(ctx, api, "00000000-0000-0000-0000-000000000001", time.Hour, progressCh, &buf)

	require.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, buf.String(), "still waiting for AgentsView to restart")
}

type unchangedInstanceTransport struct{}

func (unchangedInstanceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"instance_id":"00000000-0000-0000-0000-000000000001"}`)),
		Request:    req,
	}, nil
}

func TestFrictionRunReportsRestartTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		api, err := apiclient.NewHTTPClient("http://agentsview.invalid", "", &http.Client{Transport: unchangedInstanceTransport{}})
		require.NoError(t, err)
		const timeout = 30 * time.Second
		started := time.Now()

		err = waitForFrictionRestart(t.Context(), api, "00000000-0000-0000-0000-000000000001", timeout, nil, &bytes.Buffer{})

		require.ErrorContains(t, err, "no new server answered within "+timeout.String())
		assert.Equal(t, timeout, time.Since(started))
	})
}
