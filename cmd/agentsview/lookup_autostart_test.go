package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

func TestLookupAutostartCollectsLaterSessions(t *testing.T) {
	for _, tc := range []struct {
		name, mode                                                                            string
		archiveOnly, collecting, sameVersion, noAutostart, legacy, badConfig, fresh, zeroIdle bool
	}{
		{name: "new", collecting: true},
		{name: "temporary", mode: "background", collecting: true},
		{name: "temporary-same-version", mode: "background", collecting: true, sameVersion: true},
		{name: "temporary-same-version-fresh", mode: "background", collecting: true, sameVersion: true, fresh: true},
		{name: "persistent", mode: "foreground"},
		{name: "persistent-same-version", mode: "foreground", sameVersion: true},
		{name: "background-idle-zero-same-version", mode: "background", sameVersion: true, zeroIdle: true},
		{name: "background-idle-zero-older-version", mode: "background", zeroIdle: true},
		{name: "archive-only-same-version", mode: "background", archiveOnly: true, sameVersion: true},
		{name: "archive-only-invalid-config", mode: "background", archiveOnly: true, sameVersion: true, badConfig: true},
		{name: "legacy-same-version", mode: "foreground", sameVersion: true, legacy: true},
		{name: "legacy-older-version", mode: "foreground", legacy: true},
		{name: "no-autostart-same-version", mode: "background", sameVersion: true, noAutostart: true},
		{name: "archive-only", archiveOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, dataDir := isolateServeTestHome(t)
			t.Setenv("AGENTSVIEW_NO_DAEMON", "")
			require.NoError(t, os.MkdirAll(dataDir, 0o700))
			configText := "host = '127.0.0.1'\nport = 0\nno_browser = true\n"
			if tc.zeroIdle {
				configText += "daemon_idle_timeout = '0s'\n"
			}
			require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte(configText), 0o600))
			cfg, err := config.Load(nil)
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(filepath.Join(cfg.AgentDirs[parser.AgentClaude][0], "-home-proj0"), 0o700))
			database, err := db.Open(t.Context(), cfg.DBPath)
			require.NoError(t, err)
			seedUsageSession(t, database, "stored", "project", "claude", 42)
			if tc.archiveOnly {
				require.NoError(t, database.EnableArchiveOnly(t.Context()))
			}
			require.NoError(t, database.Close())
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
				defer cancel()
				_, err := stopWritableDaemonsForUpdate(ctx, config.Config{DataDir: dataDir})
				assert.NoError(t, err)
			})
			var old *DaemonRuntime
			if tc.mode != "" {
				startRestartFixture(t, dataDir, tc.mode, "--no-sync")
				old = waitForRestartRuntime(t, dataDir)
				if tc.zeroIdle {
					assert.False(t, old.Persistent)
					require.NotNil(t, old.IdleTimeout)
					assert.Zero(t, *old.IdleTimeout)
				}
				if !tc.sameVersion || tc.legacy {
					record := old.Record
					if !tc.sameVersion {
						record.Version = "1.0.0"
					}
					if tc.legacy {
						delete(record.Metadata, runtimePersistent)
						delete(record.Metadata, runtimeIdleTimeout)
					}
					_, err = runtimeStore(dataDir).Write(record)
					require.NoError(t, err)
				}
			}
			if tc.badConfig {
				require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte("host = '0.0.0.0'\nport = 0\n"), 0o600))
			}
			if tc.noAutostart {
				t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
			defer cancel()
			args := []string{"session", "usage", "stored", "--format", "json"}
			if !tc.fresh {
				args = append(args, "--no-sync")
			}
			out, err := exec.CommandContext(ctx, os.Args[0], args...).CombinedOutput()
			require.NoError(t, err, "%s", out)
			require.Contains(t, string(out), "stored")
			current := waitForRestartRuntime(t, dataDir)
			waitForBackgroundLaunchLock(t, dataDir)
			if old != nil {
				if tc.sameVersion && !tc.collecting {
					assert.Equal(t, old.Record.PID, current.Record.PID)
				} else {
					assert.NotEqual(t, old.Record.PID, current.Record.PID)
				}
			}
			require.Equal(t, !tc.collecting, current.NoSync)
			if !tc.collecting {
				if tc.mode == "foreground" && !tc.legacy {
					assert.True(t, current.Persistent)
				}
				return
			}
			writeRestartSession(t, cfg, "later-session")
			base := fmt.Sprintf("http://127.0.0.1:%d", current.Port)
			require.Eventually(t, func() bool {
				rt := FindDaemonRuntime(t.Context(), dataDir)
				if rt == nil || rt.Record.PID != current.Record.PID {
					return false
				}
				resp, err := restartTestRequest(t, http.MethodGet, base+"/api/v1/sessions", "", "")
				if err != nil {
					return false
				}
				defer resp.Body.Close()
				body, err := io.ReadAll(resp.Body)
				return err == nil && resp.StatusCode == http.StatusOK && strings.Contains(string(body), "later-session")
			}, 60*time.Second, time.Second)
		})
	}
}
