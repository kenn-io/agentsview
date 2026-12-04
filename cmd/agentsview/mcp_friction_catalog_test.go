package main

import (
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	avmcp "go.kenn.io/agentsview/internal/mcp"
)

func TestDaemonFrictionCatalog(t *testing.T) {
	for _, version := range []int{45, 46} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			dir := testDataDir(t)
			host, port, _ := newMCPCacheDaemon(t, map[string]http.HandlerFunc{
				"/api/v1/version": func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = fmt.Fprintf(w, `{"api_version":%d,"data_version":1,"read_only":true,"friction_readable":true}`, version)
				},
			})
			writeDaemonRuntimeForTest(t, dir, host, port, "test", true)
			cmd := exec.CommandContext(t.Context(), os.Args[0], "mcp")
			cmd.Env = append(os.Environ(), "AGENTSVIEW_TEST_REAL_CLI=1")
			client := mcp.NewClient(&mcp.Implementation{Name: "catalog-test", Version: "1"}, nil)
			session, err := client.Connect(t.Context(), &mcp.CommandTransport{Command: cmd}, nil)
			require.NoError(t, err)
			defer func() { require.NoError(t, session.Close()) }()
			list, err := session.ListTools(t.Context(), nil)
			require.NoError(t, err)
			names := map[string]bool{}
			for _, tool := range list.Tools {
				names[tool.Name] = true
			}
			assert.True(t, names[avmcp.ToolGetFrictionDigest])
			assert.True(t, names[avmcp.ToolListFrictionPatterns])
			assert.Equal(t, version >= 46, names[avmcp.ToolLookupFrictionError])
		})
	}
}
