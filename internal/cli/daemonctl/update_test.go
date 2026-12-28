package daemonctl

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimestate"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/update"
)

func TestPerformUpdateWithDaemonLifecycleRestartsStoppedDaemon(t *testing.T) {
	t.Parallel()
	cfg := config.Config{DataDir: t.TempDir()}
	var calls []string

	err := performUpdateWithDaemonLifecycle(t.Context(),
		&update.UpdateInfo{},
		nil,
		func() (config.Config, error) {
			calls = append(calls, "load")
			return cfg, nil
		},
		func(ctx context.Context, got config.Config) (updateDaemonStopResult, error) {
			calls = append(calls, "stop")
			assert.Equal(t, cfg.DataDir, got.DataDir)
			return updateDaemonStopResult{
				Stopped:          true,
				Persistent:       true,
				Host:             "127.0.0.1",
				Port:             18080,
				RequireAuth:      true,
				RequireAuthKnown: true,
			}, nil
		},
		func(ctx context.Context, _ *update.UpdateInfo, _ func(int64, int64)) error {
			calls = append(calls, "perform")
			return nil
		},
		func(ctx context.Context, got config.Config, stop updateDaemonStopResult) error {
			calls = append(calls, "restart")
			assert.Equal(t, cfg.DataDir, got.DataDir)
			assert.Equal(t, "127.0.0.1", stop.Host)
			assert.Equal(t, 18080, stop.Port)
			assert.True(t, stop.RequireAuth)
			assert.True(t, stop.RequireAuthKnown)
			assert.True(t, stop.Persistent)
			return nil
		},
	)

	require.NoError(t, err)
	assert.Equal(t, []string{"load", "stop", "perform", "restart"}, calls)
}

func TestScopedConfigUpdateUsesDeploymentAuthForStartupFallback(t *testing.T) {
	clitest.SeedScopedConfigArchive(t)
	dir := os.Getenv("AGENTSVIEW_DATA_DIR")
	tokenFile := filepath.Join(dir, "deployment-token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("update-secret\n"), 0o600))
	t.Setenv("AGENTSVIEW_MODE", "serve")
	t.Setenv("AGENTSVIEW_AUTH_TOKEN_FILE", tokenFile)
	t.Setenv("AGENTSVIEW_HOST", "")
	t.Setenv("AGENTSVIEW_EMBEDDINGS_ENDPOINT", "http://127.0.0.1:1/v1")
	clitest.WriteTestConfig(t, dir, "[vector]\nenabled=false\n[insights]\nmodel='incomplete'\n")
	host, port := runtimetest.AuthenticatedPingServer(t, "update-secret")
	createTime, ok := runtimestate.ProcessCreateTimeMillis(os.Getpid())
	require.True(t, ok)
	runtimetest.WriteStartupFallbackFixture(t, dir, host, port, os.Getpid(), strconv.FormatInt(createTime, 10))
	cfg, err := loadDaemonConfigForUpdate()
	require.NoError(t, err)

	// Exercise real discovery without signaling the test process or replacing
	// a binary. A daemon without a written runtime record needs its token.
	orig := StopDaemonRuntimeForUpgrade
	calls := 0
	StopDaemonRuntimeForUpgrade = func(_ context.Context, cfg config.Config, rt *runtimestate.DaemonRuntime) error {
		calls++
		assert.Equal(t, port, rt.Port)
		assert.True(t, DaemonRecordPingConfirmed(rt.Record, cfg.AuthToken))
		return nil
	}
	t.Cleanup(func() { StopDaemonRuntimeForUpgrade = orig })
	result, err := StopWritableDaemonsForUpdate(t.Context(), cfg)
	require.NoError(t, err)
	assert.True(t, result.Stopped)
	assert.Equal(t, 1, calls)
}

func TestScopedConfigUpdateRejectsInvalidDeploymentAuth(t *testing.T) {
	clitest.SeedScopedConfigArchive(t)
	t.Setenv("AGENTSVIEW_MODE", "serve")
	t.Setenv("AGENTSVIEW_AUTH_TOKEN_FILE", filepath.Join(os.Getenv("HOME"), "missing-token"))
	_, err := loadDaemonConfigForUpdate()
	require.ErrorContains(t, err, "AGENTSVIEW_AUTH_TOKEN_FILE")
}

func TestPerformUpdateWithDaemonLifecycleRestartsAfterInstallFailure(t *testing.T) {
	cfg := config.Config{DataDir: t.TempDir()}
	installErr := errors.New("install failed")
	var calls []string

	err := performUpdateWithDaemonLifecycle(t.Context(),
		&update.UpdateInfo{},
		nil,
		func() (config.Config, error) {
			calls = append(calls, "load")
			return cfg, nil
		},
		func(context.Context, config.Config) (updateDaemonStopResult, error) {
			calls = append(calls, "stop")
			return updateDaemonStopResult{Stopped: true}, nil
		},
		func(ctx context.Context, _ *update.UpdateInfo, _ func(int64, int64)) error {
			calls = append(calls, "perform")
			return installErr
		},
		func(context.Context, config.Config, updateDaemonStopResult) error {
			calls = append(calls, "restart")
			return nil
		},
	)

	require.Error(t, err)
	require.ErrorIs(t, err, installErr)
	assert.Equal(t, []string{"load", "stop", "perform", "restart"}, calls)
}

func TestPerformUpdateWithDaemonLifecycleRestartsAfterPartialStopFailure(t *testing.T) {
	cfg := config.Config{DataDir: t.TempDir()}
	stopErr := errors.New("second daemon failed to stop")
	var calls []string

	err := performUpdateWithDaemonLifecycle(t.Context(),
		&update.UpdateInfo{},
		nil,
		func() (config.Config, error) {
			calls = append(calls, "load")
			return cfg, nil
		},
		func(context.Context, config.Config) (updateDaemonStopResult, error) {
			calls = append(calls, "stop")
			return updateDaemonStopResult{Stopped: true}, stopErr
		},
		func(ctx context.Context, _ *update.UpdateInfo, _ func(int64, int64)) error {
			return errors.New("install must not run after stop failure")
		},
		func(context.Context, config.Config, updateDaemonStopResult) error {
			calls = append(calls, "restart")
			return nil
		},
	)

	require.Error(t, err)
	require.ErrorIs(t, err, stopErr)
	assert.Equal(t, []string{"load", "stop", "restart"}, calls)
}

func TestPerformUpdateWithDaemonLifecycleDoesNotRestartWhenNoneStopped(t *testing.T) {
	t.Parallel()
	var calls []string

	err := performUpdateWithDaemonLifecycle(t.Context(),
		&update.UpdateInfo{},
		nil,
		func() (config.Config, error) {
			calls = append(calls, "load")
			return config.Config{DataDir: t.TempDir()}, nil
		},
		func(context.Context, config.Config) (updateDaemonStopResult, error) {
			calls = append(calls, "stop")
			return updateDaemonStopResult{}, nil
		},
		func(ctx context.Context, _ *update.UpdateInfo, _ func(int64, int64)) error {
			calls = append(calls, "perform")
			return nil
		},
		func(context.Context, config.Config, updateDaemonStopResult) error {
			return errors.New("restart must not run when no daemon was stopped")
		},
	)

	require.NoError(t, err)
	assert.Equal(t, []string{"load", "stop", "perform"}, calls)
}

func TestRestartDaemonAfterUpdateArgsPreserveRuntimeBind(t *testing.T) {
	t.Parallel()
	args := RestartDaemonAfterUpdateArgs(config.Config{}, updateDaemonStopResult{
		Host:             "0.0.0.0",
		Port:             18080,
		RequireAuth:      true,
		RequireAuthKnown: true,
		NoSync:           true,
	})

	assert.Equal(t, []string{
		"serve", "--background", "--host", "0.0.0.0", "--restart-port", "18080",
		"--require-auth", "--no-sync",
	}, args)
}

func TestRestartDaemonAfterUpdateArgsDropsLegacyNonLoopbackWithoutAuthConfig(t *testing.T) {
	t.Parallel()
	args := RestartDaemonAfterUpdateArgs(config.Config{}, updateDaemonStopResult{
		Host: "0.0.0.0",
		Port: 18080,
	})

	assert.Equal(t, []string{
		"serve", "--background", "--host", "127.0.0.1", "--restart-port", "18080",
	}, args)
}

func TestRestartDaemonAfterUpdateArgsDropsKnownUnauthenticatedNonLoopback(t *testing.T) {
	t.Parallel()
	args := RestartDaemonAfterUpdateArgs(config.Config{}, updateDaemonStopResult{
		Host:             "0.0.0.0",
		Port:             18080,
		RequireAuth:      false,
		RequireAuthKnown: true,
	})

	assert.Equal(t, []string{
		"serve", "--background", "--host", "127.0.0.1", "--restart-port", "18080",
	}, args)
}

func TestRestartDaemonAfterUpdateArgsKeepsLegacyNonLoopbackWithAuthConfig(t *testing.T) {
	t.Parallel()
	args := RestartDaemonAfterUpdateArgs(
		config.Config{RequireAuth: true},
		updateDaemonStopResult{Host: "0.0.0.0", Port: 18080},
	)

	assert.Equal(t, []string{
		"serve", "--background", "--host", "0.0.0.0", "--restart-port", "18080",
		"--require-auth",
	}, args)
}
