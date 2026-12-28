package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
)

func TestRunServeBackgroundRejectsTooNewDatabaseBeforeStop(t *testing.T) {
	dir := runtimetest.RuntimeTestDir(t)
	dbPath := clitest.WriteTooNewSQLiteDB(t, dir)

	stopMarker := filepath.Join(dir, "stop-called")
	cmd := exec.CommandContext(t.Context(),
		os.Args[0],
		"-test.run=TestRunServeBackgroundRejectsTooNewDatabaseBeforeStopHelper",
		"--",
	)
	cmd.Env = append(
		os.Environ(),
		"AGENTSVIEW_BACKGROUND_TOO_NEW_HELPER=1",
		"AGENTSVIEW_BACKGROUND_TOO_NEW_DIR="+dir,
		"AGENTSVIEW_BACKGROUND_TOO_NEW_DB="+dbPath,
		"AGENTSVIEW_BACKGROUND_TOO_NEW_MARKER="+stopMarker,
	)
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "helper should fatal on too-new database\n%s", out)
	assert.Contains(t, string(out), "database data version")
	assert.NoFileExists(t, stopMarker,
		"too-new database must be rejected before stop")
	runtimeFiles, err := filepath.Glob(filepath.Join(config.RuntimeDir(dir), "daemon.*.json"))
	require.NoError(t, err)
	assert.Len(t, runtimeFiles, 1,
		"old daemon runtime should remain when preflight fails")
}

func TestRunServeBackgroundRejectsTooNewDatabaseBeforeStopHelper(t *testing.T) {
	if os.Getenv("AGENTSVIEW_BACKGROUND_TOO_NEW_HELPER") != "1" {
		return
	}

	dir := os.Getenv("AGENTSVIEW_BACKGROUND_TOO_NEW_DIR")
	dbPath := os.Getenv("AGENTSVIEW_BACKGROUND_TOO_NEW_DB")
	stopMarker := os.Getenv("AGENTSVIEW_BACKGROUND_TOO_NEW_MARKER")
	require.NotEmpty(t, dir)
	require.NotEmpty(t, dbPath)
	require.NotEmpty(t, stopMarker)

	host, port := runtimetest.PingServer(t)
	_, err := runtimestate.WriteDaemonRuntime(dir, host, port, "1.0.0", false)
	require.NoError(t, err)

	daemonctl.StopDaemonRuntimeForUpgrade = func(ctx context.Context,
		_ config.Config, rt *runtimestate.DaemonRuntime,
	) error {
		require.NotNil(t, rt)
		require.NoError(t, os.WriteFile(stopMarker, []byte("stop"), 0o600))
		if rt.Record.SourcePath != "" {
			_ = os.Remove(rt.Record.SourcePath)
		}
		return nil
	}
	daemonctl.StartServeBackgroundProcessForRun = func(context.Context,
		config.Config, []string,
	) (*exec.Cmd, string, error) {
		return nil, "", errors.New("start should not run")
	}

	daemonctl.RunServeBackground(t.Context(),
		config.Config{DataDir: dir, DBPath: dbPath},
		[]string{"serve", "--background", "--replace"},
		daemonctl.ServeReplacementOptions{Replace: true},
	)
}
