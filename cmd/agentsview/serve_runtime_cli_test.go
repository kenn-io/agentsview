package main

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemonctl"
	"go.kenn.io/agentsview/internal/config"
)

func TestPrepareServeRuntimeConfigExplicitPortCollision(t *testing.T) {
	listener, port := clitest.HeldLoopbackPort(t)
	defer listener.Close()
	_ = clitest.DataDir(t)
	cmd := newServeCommand()
	require.NoError(t, cmd.Flags().Parse([]string{
		"--host", "127.0.0.1", "--port", strconv.Itoa(port),
	}))
	publicURL := fmt.Sprintf("https://viewer.example.test:%d/archive/", port)
	cfg := cli.MustLoadConfig(cmd)
	cfg.PublicURL = publicURL
	cfg.PublicOrigins = []string{publicURL}

	var got config.Config
	var err error
	output := clitest.CaptureStdout(t, func() {
		got, err = daemonctl.PrepareServeRuntimeConfig(cmd.Context(), cfg, daemonctl.ServeRuntimeOptions{
			RequestedPort: port,
		})
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), fmt.Sprintf("requested port %d", port))
	assert.Contains(t, err.Error(), "127.0.0.1")
	assert.Equal(t, cfg, got)
	assert.NotContains(t, output, "in use, using")
	assert.Equal(t, publicURL, got.PublicURL)
	assert.Equal(t, []string{publicURL}, got.PublicOrigins)
}
