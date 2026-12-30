package main

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/db/analyticsdb"
)

// Session and stats reads never call Docbank, so an invalid Docbank section
// must not stop them on either transport.
func TestReadCommandsIgnoreInvalidDocbankConfig(t *testing.T) {
	for _, command := range []struct {
		name, route, response string
		args                  []string
	}{
		{"session", "/api/v1/sessions", `{"sessions":[{"id":"remote-session","project":"remote","agent":"claude"}],"total":1}`, []string{"session", "list", "--format", "json"}},
		{"stats", "/api/v1/session-stats", `{"schema_version":2,"totals":{"sessions_all":5}}`, []string{"report", "stats", "--format", "json"}},
	} {
		t.Run(command.name, func(t *testing.T) {
			clitest.SeedScopedConfigArchive(t)
			dataDir := os.Getenv("AGENTSVIEW_DATA_DIR")
			require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"),
				[]byte("[integrations.docbank]\nurl = 'https://example.com'\n"), 0o600))
			t.Setenv("AGENTSVIEW_NO_DAEMON", "1")
			var called bool
			ts := runtimetest.DaemonRouteTestServer(t, map[string]http.HandlerFunc{
				command.route: func(w http.ResponseWriter, r *http.Request) {
					called = true
					clitest.WriteJSONResponse(w, command.response)
				},
				"/api/v1/machines": func(w http.ResponseWriter, r *http.Request) {
					clitest.WriteJSONResponse(w, `{"machine_labels":{}}`)
				},
			})
			runtimetest.RegisterSyncRouteTestRuntime(t, dataDir, ts.URL)
			out, err := clitest.ExecuteCommand(newRootCommand(), command.args...)
			require.NoError(t, err, "command output:\n%s", out)
			assert.True(t, called, "read commands must reach the discovered daemon")
			if command.name == "session" {
				got := clitest.DecodeCLIJSON[clitest.CLISessionList](t, out)
				require.Len(t, got.Sessions, 1)
				assert.Equal(t, "remote-session", got.Sessions[0]["id"])
			} else {
				got := clitest.DecodeCLIJSON[analyticsdb.SessionStats](t, out)
				assert.Equal(t, 5, got.Totals.SessionsAll)
			}
		})
	}
}
