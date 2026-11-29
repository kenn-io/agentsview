package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/codexcloud"
	"go.kenn.io/agentsview/internal/codexcloud/codexcloudtest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/poller"
	"go.kenn.io/agentsview/internal/server"
)

func TestCodexCloudServeStatusLines(t *testing.T) {
	t.Run("one line per row", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/api/v1/codex-cloud/status", r.URL.Path)
			assert.Equal(t, "Bearer secret", r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"key":"k","homes":["/homes/a","/homes/b"],"state":"importing","found":3},` +
				`{"key":"/homes/c","homes":["/homes/c"],"state":"error","message":"Signed out."},` +
				`{"key":"codex-cloud","homes":[],"state":"off_disabled","message":"Off: enabled is false."},` +
				`{"key":"j","homes":["/homes/d"],"state":"importing","imported":0,"total":1}]`))
		}))
		defer srv.Close()
		assert.Equal(t, []string{
			"  codex-cloud /homes/a, /homes/b: Importing, found 3 chats so far",
			"  codex-cloud /homes/c: Signed out.",
			"  codex-cloud: Off: enabled is false.",
			"  codex-cloud /homes/d: Importing 0 of 1 chat",
		}, codexCloudStatusLines(t.Context(), srv.URL, "secret"))
	})
	t.Run("an older daemon adds nothing", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		defer srv.Close()
		assert.Empty(t, codexCloudStatusLines(t.Context(), srv.URL, ""))
	})
	for _, tt := range []struct {
		name   string
		status int
		token  string
		want   string
	}{
		{
			"a missing token says so", http.StatusUnauthorized, "",
			"  codex-cloud status unavailable: the server needs an auth token, and this command has none. " +
				"Set auth_token in config.toml, or AGENTSVIEW_AUTH_TOKEN, to the server's token.",
		},
		{
			"a rejected token says so", http.StatusUnauthorized, "stale",
			"  codex-cloud status unavailable: the server did not accept this command's auth token. " +
				"Check that auth_token in config.toml, or AGENTSVIEW_AUTH_TOKEN, matches the server's.",
		},
		{
			"a refusal does not blame the token", http.StatusForbidden, "secret",
			"  codex-cloud status unavailable: the server answered with HTTP status 403. The AgentsView log, debug.log in its data directory, may say why.",
		},
		{
			"another failure names its status", http.StatusInternalServerError, "",
			"  codex-cloud status unavailable: the server answered with HTTP status 500. The AgentsView log, debug.log in its data directory, may say why.",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
			}))
			defer srv.Close()
			assert.Equal(t, []string{tt.want}, codexCloudStatusLines(t.Context(), srv.URL, tt.token))
		})
	}
	t.Run("an unreachable server says so", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		srv.Close()
		assert.Equal(t, []string{"  codex-cloud status unavailable: the server could not be reached. " +
			"It may have just stopped; run `agentsview serve status` again to check."},
			codexCloudStatusLines(t.Context(), srv.URL, ""))
	})
}

// TestCodexCloudTriggerCoalesces: several joined turns completing while a
// sync run is active queue one more run, and a trigger already queued is
// not an error.
func TestCodexCloudTriggerCoalesces(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	var runs atomic.Int32
	scheduler := poller.Start(ctx, poller.Job{
		Name: codexCloudSyncJobName, Interval: time.Hour, RunAtStart: true,
		Run: func(ctx context.Context) error {
			runs.Add(1)
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil
		},
	})
	defer scheduler.Wait()
	defer cancel()
	trigger := &codexCloudTrigger{}
	trigger.scheduler.Store(scheduler)
	<-started

	results := make(chan error, 3)
	for range 3 {
		go func() { results <- trigger.Trigger() }()
	}
	for range 2 {
		require.NoError(t, <-results, "a trigger already queued counts as success")
	}
	close(release)
	require.NoError(t, <-results)
	assert.Equal(t, int32(2), runs.Load(), "three completions add one run")
}

// A background daemon reaps itself when idle. Each Codex cloud job holds
// a work lease while it runs, so a long import is not cut off.
func TestCodexCloudJobsKeepTheDaemonAwakeWhileRunning(t *testing.T) {
	for _, tt := range []struct {
		name string
		job  func(gates func() codexcloud.Gates, idle *server.IdleTracker) poller.Job
	}{
		{"sync", func(gates func() codexcloud.Gates, idle *server.IdleTracker) poller.Job {
			return codexCloudSyncJob(&codexcloud.Syncer{Gates: gates, Status: codexcloud.NewStatusBoard()}, idle)
		}},
		{"live", func(gates func() codexcloud.Gates, idle *server.IdleTracker) poller.Job {
			return codexCloudLiveJob(&codexcloud.Monitor{Gates: gates}, idle)
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				running, release := make(chan struct{}), make(chan struct{})
				// The job blocks in its first step, reading the gates, until
				// the test lets it finish.
				gates := func() codexcloud.Gates {
					close(running)
					<-release
					return codexcloud.Gates{}
				}
				idled := make(chan struct{})
				tracker := server.NewIdleTracker(10*time.Millisecond, func() { close(idled) })
				job := tt.job(gates, tracker)
				finished := make(chan error, 1)
				go func() { finished <- job.Run(t.Context()) }()
				<-running
				go tracker.Run(t.Context())

				// Fake time runs well past the idle timeout while the job holds
				// its lease.
				time.Sleep(time.Second)
				synctest.Wait()
				select {
				case <-idled:
					require.FailNow(t, "the daemon idled out while the job ran")
				default:
				}
				close(release)
				require.NoError(t, <-finished)
				time.Sleep(time.Second)
				synctest.Wait()
				select {
				case <-idled:
				default:
					require.FailNow(t, "the daemon never idled after the job finished")
				}
			})
		})
	}
}

func TestHostedCloudJobsAcquireMirrorsAndRespectNoSync(t *testing.T) {
	for _, noSync := range []bool{false, true} {
		t.Run(map[bool]string{false: "acquires", true: "no sync"}[noSync], func(t *testing.T) {
			host := codexcloudtest.NewHost(t)
			threads := codexcloudtest.NewThreads()
			host.ServeThreads(threads)
			now := time.Now().Unix()
			threads.Set(codexcloudtest.Thread{
				ID: "fixture", Name: "fixture", CreatedAt: now - 3600, UpdatedAt: now - 60,
				Turns: []codexcloudtest.Turn{{ID: "turn", Status: "completed", StartedAt: now - 3600, CompletedAt: now - 120, Items: []codexcloudtest.Item{{ID: "item", Type: "agentMessage", Text: "synthetic reply"}}}},
			})
			_, dir := isolateServeTestHome(t)
			home := filepath.Join(t.TempDir(), "codex")
			require.NoError(t, os.MkdirAll(home, 0o700))
			t.Setenv("CODEX_HOME", home)
			payload := base64.RawURLEncoding.EncodeToString([]byte(`{"https://api.openai.com/auth":{"chatgpt_user_id":"fixture-user"}}`))
			auth := `{"tokens":{"access_token":"fixture-token","id_token":"e30.` + payload + `.sig"}}`
			require.NoError(t, os.WriteFile(filepath.Join(home, "auth.json"), []byte(auth), 0o600))
			require.NoError(t, os.MkdirAll(dir, 0o700))
			settings := fmt.Sprintf("[raw_sync]\nhosted = true\n[agents.codex-cloud]\nenabled = true\nlive_tokens = true\nendpoint = %q\nusage_endpoint = %q\n", host.URL().String(), "http://127.0.0.1:1/")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte(settings), 0o600))
			cfg, err := config.Load(nil)
			require.NoError(t, err)
			cfg.Host, cfg.Port, cfg.NoSync = "127.0.0.1", 0, noSync
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- runServe(ctx, cfg, serveOptions{}, 0) }()
			t.Cleanup(func() { cancel(); require.NoError(t, <-done) })
			require.Eventually(t, func() bool {
				rt := FindWritableDaemonRuntime(t.Context(), dir)
				return rt != nil && rt.NoSync == noSync
			}, 10*time.Second, 100*time.Millisecond)
			if noSync {
				require.Eventually(t, func() bool {
					rt := FindWritableDaemonRuntime(t.Context(), dir)
					if rt == nil {
						return false
					}
					lines := codexCloudStatusLines(t.Context(), rt.BrowserURL, "")
					return strings.Contains(strings.Join(lines, " "), "no-sync")
				}, 30*time.Second, 100*time.Millisecond)
				// Hosted forces cfg.NoSync, so this row cannot see cloudCfg being
				// swapped for cfg. It stays for the one mutation that only it
				// detects: newCodexCloudSyncer dropping `NoSync: cfg.NoSync`. The
				// runtime record and the acquires row stay green then, and no
				// other cmd test wires launch NoSync into the cloud syncer. The
				// acquires row owns cloudCfg staying NoSync-free.
				assert.Never(t, func() bool { return len(host.Handshakes()) > 0 }, time.Second, 50*time.Millisecond, "no-sync cloud jobs never connect")
			} else {
				require.Eventually(t, func() bool {
					matches, _ := filepath.Glob(filepath.Join(dir, "sources", "codex-cloud", "*", "*.jsonl.zstd"))
					return len(matches) > 0
				}, 30*time.Second, 100*time.Millisecond)
				require.Eventually(t, func() bool { return len(host.Handshakes()) >= 2 }, 30*time.Second, 100*time.Millisecond, "fetch and live discovery each connect")
			}
		})
	}
}
