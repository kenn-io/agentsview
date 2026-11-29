package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/rawarchive"
)

func TestArchiveModeRecoversInterruptedCompaction(t *testing.T) {
	if os.Getenv("AGENTSVIEW_COMPACT_SYNC_HELPER") == "1" {
		doSync(t.Context(), SyncConfig{Host: "host-a.example", Full: true})
		return
	}
	for _, entry := range []string{"serve", "archive", "watch", "backfill", "sync"} {
		for _, primary := range []string{"missing", "unreadable"} {
			t.Run(entry+"/"+primary, func(t *testing.T) {
				cfg := testConfigWithClaudeFixture(t)
				t.Setenv("AGENTSVIEW_DATA_DIR", cfg.DataDir)
				_, _, _, _, _ = interruptedCompactionFixture(t, cfg, true, primary)
				var err error
				switch entry {
				case "serve":
					enabled, err := archiveModeAfterRecovery(t.Context(), cfg)
					require.NoError(t, err)
					assert.True(t, enabled)
				case "archive":
					called := false
					cmd := &cobra.Command{}
					cmd.SetContext(t.Context())
					err = withRawArchive(cmd, func(*rawarchive.Archive) error { called = true; return nil })
					require.NoError(t, err)
					assert.True(t, called)
				case "sync":
					var requests atomic.Int32
					remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
						requests.Add(1)
						http.Error(w, "unexpected transfer", http.StatusForbidden)
					}))
					defer remote.Close()
					require.NoError(t, os.WriteFile(filepath.Join(cfg.DataDir, "config.toml"), []byte(fmt.Sprintf("[[remote_hosts]]\nhost = \"host-a.example\"\nurl = %q\ntoken = \"test-token\"\n", remote.URL)), 0o600))
					child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestArchiveModeRecoversInterruptedCompaction$")
					child.Env = append(os.Environ(), "AGENTSVIEW_COMPACT_SYNC_HELPER=1", "AGENTSVIEW_NO_DAEMON=1")
					out, err := child.CombinedOutput()
					var exitErr *exec.ExitError
					require.ErrorAs(t, err, &exitErr, string(out))
					assert.Equal(t, 1, exitErr.ExitCode())
					assert.Contains(t, string(out), db.ErrArchiveOnly.Error())
					assert.Zero(t, requests.Load(), "rejection must precede remote transfer")
				default:
					err = runRawSyncWithoutHostWork(t, cfg, entry)
					require.ErrorIs(t, err, db.ErrArchiveOnly)
				}
				assert.NoFileExists(t, filepath.Join(cfg.DataDir, "compact-recovery.json"))
				enabled, err := db.ArchiveOnlyAt(t.Context(), cfg.DBPath)
				require.NoError(t, err)
				assert.True(t, enabled)
			})
		}
	}
}
