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
	const identity = "fedcba9876543210fedcba9876543210"
	for _, tc := range []struct {
		name, identity, stateKey string
		warn                     bool
	}{
		{name: "missing", warn: true},
		{name: "malformed", identity: "invalid", warn: true},
		{name: "valid", identity: identity},
		{name: "recorded origin", stateKey: db.MachineOriginKeyPrefix},
		{name: "adopted alias", stateKey: db.MachineAliasKeyPrefix},
	} {
		t.Run(tc.name, func(t *testing.T) {
			targets := TargetSet{Dirs: map[parser.AgentType][]string{parser.AgentClaude: {"/remote"}}, InstallationID: tc.identity}
			server := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/remote-sync/targets":
					data, err := json.Marshal(targets)
					require.NoError(t, err)
					_, _ = w.Write(data)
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
			if tc.stateKey != "" {
				require.NoError(t, database.SetSyncState(t.Context(), tc.stateKey+"devbox", identity))
			}
			var warnings []string
			hs := RemoteSync{Host: "devbox", Source: HTTPSource{URL: server.URL}, DataDir: t.TempDir(), DB: database, Progress: func(p syncpkg.Progress) {
				if p.Warning {
					warnings = append(warnings, p.Detail)
				}
			}}
			prepared, err := hs.Prepare(t.Context())
			require.NoError(t, err)
			require.NoError(t, prepared.Close())
			if tc.warn {
				require.Len(t, warnings, 1)
				assert.Contains(t, warnings[0], `remote "devbox"`)
				assert.Contains(t, warnings[0], "counted twice")
				assert.Contains(t, warnings[0], `Install or upgrade AgentsView on "devbox", then run "agentsview sync" there once`)
				targets.InstallationID = identity
				warnings = nil
				prepared, err = hs.Prepare(t.Context())
				require.NoError(t, err)
				require.NoError(t, prepared.Close())
				recorded, err := database.GetSyncState(t.Context(), db.MachineOriginKeyPrefix+"devbox")
				require.NoError(t, err)
				assert.Equal(t, identity, recorded)
			}
			assert.Empty(t, warnings)
		})
	}
}

func TestPrepareWarnsAboutReservedRemoteName(t *testing.T) {
	server := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/remote-sync/targets":
			_, _ = w.Write([]byte(`{}`))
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
	var warnings []string
	prepared, err := (RemoteSync{Host: "local", Source: HTTPSource{URL: server.URL}, DataDir: t.TempDir(), DB: database, Progress: func(p syncpkg.Progress) {
		if p.Warning {
			warnings = append(warnings, p.Detail)
		}
	}}).Prepare(t.Context())
	require.NoError(t, err)
	require.NoError(t, prepared.Close())
	require.Len(t, warnings, 1)
	assert.Contains(t, warnings[0], "Rename this remote")
	assert.Contains(t, warnings[0], `install or upgrade AgentsView on it and run "agentsview sync" there once`)
}

func TestPrepareRepublishesExistingSessionsAfterRemoteUpgrade(t *testing.T) {
	const identity = "fedcba9876543210fedcba9876543210"
	targets := TargetSet{}
	server := newCurrentProtocolServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/remote-sync/targets":
			data, err := json.Marshal(targets)
			require.NoError(t, err)
			_, _ = w.Write(data)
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
	require.NoError(t, database.ConfigureArtifactLocalMachine(t.Context(), "0123456789abcdef0123456789abcdef"))
	_, err = database.EnsureConversationExportInitialized(t.Context())
	require.NoError(t, err)
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{ID: "devbox~existing", Machine: "devbox", Project: "project", Agent: "claude"}))
	var cache db.ChangeStreamUsageCache
	initial, err := database.ReadChangeStream(t.Context(), "", &cache)
	require.NoError(t, err)
	require.Len(t, initial.Sessions, 1)
	require.NotNil(t, initial.Sessions[0].MachineID)
	assert.Equal(t, "devbox", *initial.Sessions[0].MachineID)
	var warnings []string
	hs := RemoteSync{Host: "devbox", Source: HTTPSource{URL: server.URL}, DataDir: t.TempDir(), DB: database, Progress: func(p syncpkg.Progress) {
		if p.Warning {
			warnings = append(warnings, p.Detail)
		}
	}}
	prepared, err := hs.Prepare(t.Context())
	require.NoError(t, err)
	require.NoError(t, prepared.Close())
	require.Len(t, warnings, 1)
	unchanged, err := database.ReadChangeStream(t.Context(), initial.To, &cache)
	require.NoError(t, err)
	assert.Empty(t, unchanged.Sessions)
	targets.InstallationID = identity
	warnings = nil
	prepared, err = hs.Prepare(t.Context())
	require.NoError(t, err)
	require.NoError(t, prepared.Close())
	assert.Empty(t, warnings)
	republished, err := database.ReadChangeStream(t.Context(), unchanged.To, &cache)
	require.NoError(t, err)
	require.Len(t, republished.Sessions, 1)
	assert.Equal(t, "devbox~existing", republished.Sessions[0].SessionID)
	require.NotNil(t, republished.Sessions[0].MachineID)
	assert.Equal(t, identity, *republished.Sessions[0].MachineID)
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
