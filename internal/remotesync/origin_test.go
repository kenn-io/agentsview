package remotesync

import (
	"encoding/json/v2"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
	syncpkg "go.kenn.io/agentsview/internal/sync"
)

func TestPrepareWarnsWhenRemoteSendsNoIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, host, identity string
		message              []string
	}{
		{name: "missing", host: "devbox", message: []string{`remote "devbox"`, "counted twice", `Install or upgrade AgentsView on "devbox"`, "agentsview source sync"}},
		{name: "local valid", host: "local", identity: "fedcba9876543210fedcba9876543210"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/remote-sync/targets":
					_ = json.MarshalWrite(w, TargetSet{InstallationID: tc.identity})
				case "/api/v1/remote-sync/manifest":
					_, _ = w.Write([]byte(`{"files":[]}`))
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(server.Close)
			database, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "active.db"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, database.Close()) })
			var warnings []syncpkg.Progress
			prepared, err := (RemoteSync{Host: tc.host, Source: HTTPSource{URL: server.URL}, DataDir: t.TempDir(), DB: database, Progress: func(p syncpkg.Progress) {
				if p.Warning {
					warnings = append(warnings, p)
				}
			}}).Prepare(t.Context())
			require.NoError(t, err)
			require.NoError(t, prepared.Close())
			if len(tc.message) == 0 {
				assert.Empty(t, warnings)
				return
			}
			require.Len(t, warnings, 1)
			for _, text := range tc.message {
				assert.Contains(t, warnings[0].Detail, text)
			}
			tc.identity = "fedcba9876543210fedcba9876543210"
			warnings = nil
			prepared, err = (RemoteSync{Host: tc.host, Source: HTTPSource{URL: server.URL}, DataDir: t.TempDir(), DB: database, Progress: func(p syncpkg.Progress) {
				if p.Warning {
					warnings = append(warnings, p)
				}
			}}).Prepare(t.Context())
			require.NoError(t, err)
			require.NoError(t, prepared.Close())
			assert.Empty(t, warnings)
			origin, err := database.GetSyncState(t.Context(), db.MachineOriginKeyPrefix+tc.host)
			require.NoError(t, err)
			assert.Equal(t, tc.identity, origin)
		})
	}
}

// The collector records the installation identity the remote reports, so
// reporting names the host's sessions by the origin the host's own archive
// uses.
func TestPrepareRecordsRemoteInstallationIdentity(t *testing.T) {
	const identity = "fedcba9876543210fedcba9876543210"
	targetsJSON, err := json.Marshal(TargetSet{
		Dirs:           map[parser.AgentType][]string{parser.AgentClaude: {"/remote"}},
		InstallationID: identity,
	})
	require.NoError(t, err)
	server := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/remote-sync/targets":
			_, _ = w.Write(targetsJSON)
		case "/api/v1/remote-sync/manifest":
			_, _ = w.Write([]byte(`{"files":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	database, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "active.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, database.Close()) })

	prepared, err := RemoteSync{
		Host: "devbox", Source: HTTPSource{URL: server.URL}, DataDir: t.TempDir(), DB: database,
	}.Prepare(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, prepared.Close()) })

	var recorded string
	require.NoError(t, database.Reader().QueryRowContext(t.Context(),
		`SELECT value FROM pg_sync_state WHERE key = ?`, db.MachineOriginKeyPrefix+"devbox").Scan(&recorded))
	assert.Equal(t, identity, recorded)
}
