package query

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/server"
)

func runSavedRemoteCLI(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := 0
	if err := executeCLIWithLegacyFlagCompat(args, &stdout, &stderr); err != nil {
		code = cli.ReportError(err, &stderr)
	}
	return stdout.String(), stderr.String(), code
}

func TestSavedRemoteCredentialAndURLValidation(t *testing.T) {
	t.Run("rejects URL with credentials", func(t *testing.T) {
		dir := clitest.NewAgentDataDir(t)
		clitest.ClearSavedRemoteEnv(t)
		endpoint := url.URL{Scheme: "http", Host: "127.0.0.1:1", User: url.UserPassword("user", "password")}
		clitest.WriteTestConfig(t, dir, "[remote]\nurl = '"+endpoint.String()+"'\n")
		_, err := clitest.ExecuteCommand(newRootCommand(), "session", "list", "--json")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "credentials")
	})

	t.Run("prefers token_file over AGENTSVIEW_SERVER_TOKEN", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("fixture relies on POSIX permission bits Windows does not enforce")
		}
		dir := clitest.NewAgentDataDir(t)
		require.NoError(t, os.Chmod(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "token"), []byte("remote-secret\n"), 0o600))
		clitest.ClearSavedRemoteEnv(t)
		t.Setenv("AGENTSVIEW_SERVER_TOKEN", "wrong-secret")
		var authorization string
		hub, _ := clitest.CountingHub(t, func(w http.ResponseWriter, r *http.Request) {
			authorization = r.Header.Get("Authorization")
			clitest.WriteJSONResponse(w, `{"sessions":[],"total":0}`)
		})
		clitest.WriteTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\ntoken_file = 'token'\n")
		_, err := clitest.ExecuteCommand(newRootCommand(), "session", "list", "--json")
		require.NoError(t, err)
		assert.Equal(t, "Bearer remote-secret", authorization)
	})
}

func TestRemoteReadSessionUsageDoesNotSync(t *testing.T) {
	for _, tc := range []struct {
		name        string
		wait, newer bool
	}{{"plain", false, false}, {"wait", true, false}, {"wait rejects newer API", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.IsolateDirectCLISources(t)
			dir := clitest.NewAgentDataDir(t)
			clitest.ClearSavedRemoteEnv(t)
			spec := clitest.RemoteUsageSpec{CanonicalID: "remote-session"}
			if tc.newer {
				spec.APIVersion = server.APIVersion + 1
			}
			handler, requests := clitest.NewRemoteUsageHandler(t, spec)
			statusCalls := 0
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/sync/status" {
					statusCalls++
					if statusCalls == 1 {
						clitest.WriteJSONResponse(w, `{"startup_pending":true}`)
					} else {
						clitest.WriteJSONResponse(w, `{"startup_pending":false}`)
					}
					return
				}
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(hub.Close)
			clitest.WriteTestConfig(t, dir, "[remote]\nurl = '"+hub.URL+"'\n")
			args := []string{"session", "usage", "remote-session"}
			if tc.wait {
				args = append(args, "--wait")
			}
			cmd := sessionUsageCommand(t, args...)
			cmd.SetContext(t.Context())
			out, code, err := sessionUsageDataForCommand(cmd, "remote-session")
			if tc.newer {
				require.ErrorContains(t, err, "newer than this client supports")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, out)
			assert.Equal(t, cli.TokenUseExitOK, code)
			assert.Equal(t, 42, out.TotalOutputTokens)
			if tc.wait {
				assert.GreaterOrEqual(t, statusCalls, 2)
			}
			assert.NotContains(t, requests.RequestPath, "/api/v1/sync")
			assert.NotContains(t, requests.RequestPath, "/api/v1/sessions/sync")
		})
	}
}
