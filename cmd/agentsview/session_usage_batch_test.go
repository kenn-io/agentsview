package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
)

const ambiguousUsageRaw = "11111111-1111-4111-8111-111111111111"

func ambiguousUsageServer(t *testing.T, initiallyMissing bool) (*httptest.Server, func() []string) {
	t.Helper()
	raw := ambiguousUsageRaw
	handler, _ := newRemoteUsageHandler(t, remoteUsageSpec{canonicalID: "pi:" + raw, agent: "pi", outputTokens: 5})
	var mu sync.Mutex
	var paths []string
	resolves := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		if r.URL.Path == "/api/v1/session-ids/resolve" {
			resolves++
		}
		n := resolves
		mu.Unlock()
		switch r.URL.Path {
		case "/api/v1/session-ids/resolve":
			if initiallyMissing && n == 1 {
				writeJSONResponse(w, `{"ids":[],"raw_suffix":true}`)
				return
			}
			writeJSONResponse(w, `{"ids":["codex:`+raw+`","pi:`+raw+`"],"raw_suffix":true}`)
		case "/api/v1/sync/status":
			writeJSONResponse(w, `{}`)
		default:
			if initiallyMissing && n == 1 && strings.HasPrefix(r.URL.Path, "/api/v1/sessions/") {
				http.NotFound(w, r)
				return
			}
			handler.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	return ts, func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), paths...) }
}

func TestLocalSessionUsageAmbiguousProviders(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	seedUsageSession(t, d, "codex:"+ambiguousUsageRaw, "project", "codex", 0)
	seedUsageSession(t, d, "kimi:project:"+ambiguousUsageRaw, "project", "kimi", 5)
	backend := localArchiveQueryBackend{database: d, offline: true, skipFreshData: true}
	out, code, err := backend.SessionUsage(t.Context(), sessionUsageQuery{SessionID: ambiguousUsageRaw, NoSync: true})
	assert.Nil(t, out)
	assert.Equal(t, tokenUseExitErr, code)
	require.ErrorIs(t, err, errAmbiguousSessionID)
	require.ErrorContains(t, err, "kimi:project:"+ambiguousUsageRaw)
	require.ErrorContains(t, err, "codex:"+ambiguousUsageRaw)
}

func TestSessionUsageWaitAmbiguousProviders(t *testing.T) {
	ts, paths := ambiguousUsageServer(t, false)
	_, code, err := httpSessionUsageData(t.Context(), ts.URL, "", sessionUsageQuery{SessionID: ambiguousUsageRaw, Wait: true, NoSync: true})
	require.ErrorIs(t, err, errAmbiguousSessionID)
	assert.Equal(t, tokenUseExitErr, code)
	assert.Equal(t, []string{"/api/v1/version", "/api/v1/session-ids/resolve"}, paths())
}

func TestSessionUsageWaitBecomesAmbiguous(t *testing.T) {
	ts, paths := ambiguousUsageServer(t, true)
	_, code, err := httpSessionUsageData(t.Context(), ts.URL, "", sessionUsageQuery{SessionID: ambiguousUsageRaw, Wait: true, NoSync: true})
	require.ErrorIs(t, err, errAmbiguousSessionID)
	assert.Equal(t, tokenUseExitErr, code)
	assert.NotContains(t, err.Error(), "waiting for session usage")
	got := paths()
	require.NotEmpty(t, got)
	assert.Equal(t, "/api/v1/session-ids/resolve", got[len(got)-1])
	assert.Equal(t, 2, strings.Count(strings.Join(got, "\n"), "/api/v1/session-ids/resolve"))
	assert.Contains(t, got, "/api/v1/sync/status")
}

func TestSessionUsageWaitMissingThenUniqueThenAmbiguous(t *testing.T) {
	handler, _ := newRemoteUsageHandler(t, remoteUsageSpec{canonicalID: "codex:" + ambiguousUsageRaw})
	resolves, statuses := 0, 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/session-ids/resolve":
			resolves++
			switch resolves {
			case 1:
				writeJSONResponse(w, `{"ids":[],"raw_suffix":true}`)
			case 2:
				writeJSONResponse(w, `{"ids":["codex:`+ambiguousUsageRaw+`"],"raw_suffix":true}`)
			default:
				writeJSONResponse(w, `{"ids":["codex:`+ambiguousUsageRaw+`","pi:`+ambiguousUsageRaw+`"],"raw_suffix":true}`)
			}
			return
		case "/api/v1/sync/status":
			statuses++
			if statuses == 1 {
				writeJSONResponse(w, `{"sync_pending":true}`)
			} else {
				writeJSONResponse(w, `{}`)
			}
			return
		default:
			if resolves == 1 && strings.HasPrefix(r.URL.Path, "/api/v1/sessions/") {
				http.NotFound(w, r)
				return
			}
			handler.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	_, code, err := httpSessionUsageData(t.Context(), ts.URL, "", sessionUsageQuery{SessionID: ambiguousUsageRaw, Wait: true, NoSync: true})
	require.ErrorIs(t, err, errAmbiguousSessionID)
	assert.Equal(t, tokenUseExitErr, code)
	assert.Equal(t, 3, resolves)
}

func TestSessionUsageWaitStartupRechecksBareUUID(t *testing.T) {
	for _, tc := range []struct {
		name, id                   string
		startup, ambiguous, noWait bool
		wantResolves               int
	}{
		{name: "startup collision", id: ambiguousUsageRaw, startup: true, ambiguous: true, wantResolves: 2},
		{name: "collision before first status", id: ambiguousUsageRaw, ambiguous: true, wantResolves: 2},
		{name: "exact ID", id: "codex:" + ambiguousUsageRaw, startup: true, wantResolves: 0},
		{name: "already ready", id: ambiguousUsageRaw, wantResolves: 2},
		{name: "no wait", id: ambiguousUsageRaw, noWait: true, wantResolves: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, _ := newRemoteUsageHandler(t, remoteUsageSpec{canonicalID: "codex:" + ambiguousUsageRaw})
			resolves, statuses := 0, 0
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/session-ids/resolve":
					resolves++
					if tc.ambiguous && resolves > 1 {
						writeJSONResponse(w, `{"ids":["codex:`+ambiguousUsageRaw+`","pi:`+ambiguousUsageRaw+`"],"raw_suffix":true}`)
						return
					}
				case "/api/v1/sync/status":
					statuses++
					if tc.startup && statuses == 1 {
						writeJSONResponse(w, `{"startup_pending":true}`)
					} else {
						writeJSONResponse(w, `{}`)
					}
					return
				}
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(ts.Close)
			_, code, err := httpSessionUsageData(t.Context(), ts.URL, "", sessionUsageQuery{SessionID: tc.id, Wait: !tc.noWait, NoSync: true})
			if tc.ambiguous {
				require.ErrorIs(t, err, errAmbiguousSessionID)
				assert.Equal(t, tokenUseExitErr, code)
			} else {
				require.NoError(t, err)
				assert.Equal(t, 0, code)
			}
			assert.Equal(t, tc.wantResolves, resolves)
		})
	}
}

func isolateAmbiguousUsageCLI(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("CODEX_HOME", "")
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("PI_CODING_AGENT_DIR", "")
	newAgentDataDir(t)
}

func TestSessionCommandsAmbiguousProviders(t *testing.T) {
	isolateAmbiguousUsageCLI(t)
	ts, _ := ambiguousUsageServer(t, false)
	for _, subcommand := range []string{"get", "messages"} {
		t.Run(subcommand, func(t *testing.T) {
			_, err := executeCommand(newRootCommand(), "session", subcommand, ambiguousUsageRaw, "--server", ts.URL, "--json")
			require.ErrorIs(t, err, errAmbiguousSessionID)
			require.ErrorContains(t, err, "codex:"+ambiguousUsageRaw)
			require.ErrorContains(t, err, "pi:"+ambiguousUsageRaw)
		})
	}
}

func TestSessionUsageBatchAmbiguousProviders(t *testing.T) {
	isolateAmbiguousUsageCLI(t)
	ts, _ := ambiguousUsageServer(t, false)
	cmd := sessionUsageCommand(t, "session", "usage-batch", ambiguousUsageRaw, "--server", ts.URL, "--no-sync")
	batch, err := sessionUsageBatchDataForCommand(cmd, []string{ambiguousUsageRaw, "pi:" + ambiguousUsageRaw})
	require.NoError(t, err)
	require.Len(t, batch.Results, 2)
	assert.Equal(t, tokenUseExitErr, batch.Results[0].ExitCode)
	assert.Contains(t, batch.Results[0].Error, "ambiguous session id")
	assert.Equal(t, tokenUseExitOK, batch.Results[1].ExitCode)
	require.NotNil(t, batch.Results[1].Usage)
	assert.Equal(t, 5, batch.Results[1].Usage.TotalOutputTokens)
}

func TestSessionUsageBatchPGOrderedResults(t *testing.T) {
	dataDir := newAgentDataDir(t)
	t.Setenv("AGENTSVIEW_PG_URL", "postgres://example.test/agentsview")
	store := dbtest.OpenTestDBAt(t, sessionsDBPath(dataDir))
	seedSubagentOnlyUsage(t, store, "claude:parent", "agent-child", 42)
	seedUsageSession(t, store, "codex:later", "usage-project", "codex", 17)
	opens, closes := 0, 0
	original := openPGReadStore
	openPGReadStore = func(context.Context, config.Config, config.PGConfig) (db.Store, func(), error) {
		opens++
		return store, func() { closes++ }, nil
	}
	t.Cleanup(func() { openPGReadStore = original })
	cmd := sessionUsageCommand(t, "session", "usage-batch", "claude:parent", "--pg", "--no-sync")
	var out *sessionUsageBatchOutput
	stderr := captureStderr(t, func() {
		var err error
		out, err = sessionUsageBatchDataForCommand(cmd, []string{
			"claude:parent", "codex:missing", "codex:later", "claude:parent",
		})
		require.NoError(t, err)
	})
	assert.Empty(t, stderr)
	require.Len(t, out.Results, 4)
	assert.Equal(t, 1, opens)
	assert.Equal(t, 1, closes)
	assert.Equal(t, "claude:parent", out.Results[0].RequestedID)
	assert.Equal(t, 0, out.Results[0].ExitCode)
	assert.Equal(t, 2, out.Results[1].ExitCode)
	assert.Nil(t, out.Results[1].Usage)
	assert.Equal(t, "codex:later", out.Results[2].RequestedID)
	assert.Equal(t, 0, out.Results[2].ExitCode)
	require.NotNil(t, out.Results[2].Usage)
	assert.Equal(t, 17, out.Results[2].Usage.TotalOutputTokens)
	assert.Equal(t, out.Results[0], out.Results[3])
	var human strings.Builder
	require.NoError(t, renderSessionUsageBatch(&human, out, "human"))
	assert.Contains(t, human.String(), "claude:parent (exit 0)")
}

func TestSessionUsageBatchRemoteReusesSetup(t *testing.T) {
	for _, autostart := range []bool{false, true} {
		t.Run(map[bool]string{false: "explicit", true: "autostart"}[autostart], func(t *testing.T) {
			newAgentDataDir(t)
			ts, reqs := newRemoteUsageServer(t, remoteUsageSpec{canonicalID: "codex:session-a"})
			args := []string{"session", "usage-batch", "codex:session-a", "--no-sync", "--json"}
			starts := 0
			if autostart {
				stubStartBackgroundServeForTransport(t, func(_ context.Context, _ *config.Config, _ time.Duration, _ bool) (*DaemonRuntime, error) {
					starts++
					return daemonRuntimeFromTestURL(t, ts.URL), nil
				})
			} else {
				args = append(args, "--server", ts.URL)
			}
			root := newRootCommand()
			root.SetArgs(append(args, "codex:session-a"))
			var output strings.Builder
			root.SetOut(&output)
			require.NoError(t, root.Execute())
			raw := decodeCLIJSON[map[string][]map[string]any](t, output.String())
			require.Len(t, raw["results"], 2)
			assert.Equal(t, "codex:session-a", raw["results"][0]["requested_id"])
			assert.InDelta(t, 0, raw["results"][0]["exit_code"], 0)
			assert.Contains(t, raw["results"][0], "usage")
			assert.NotContains(t, raw["results"][0], "error")
			versions := 0
			for _, path := range reqs.RequestPath {
				if path == "/api/v1/version" {
					versions++
				}
			}
			if autostart {
				assert.Equal(t, 1, starts)
			} else {
				assert.Equal(t, 1, versions)
			}
		})
	}
}

func TestSessionUsageBatchErrors(t *testing.T) {
	t.Run("per-ID failure", func(t *testing.T) {
		newAgentDataDir(t)
		ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/usage") {
				http.Error(w, "usage unavailable", http.StatusInternalServerError)
			} else {
				writeJSONResponse(w, `{"id":"codex:a","agent":"codex"}`)
			}
		})
		cmd := sessionUsageCommand(t, "session", "usage-batch", "codex:a", "--server", ts.URL, "--own-only")
		out, err := sessionUsageBatchDataForCommand(cmd, []string{"codex:a"})
		require.NoError(t, err)
		require.Len(t, out.Results, 1)
		assert.Equal(t, 1, out.Results[0].ExitCode)
		assert.Contains(t, out.Results[0].Error, "usage unavailable")
	})
	t.Run("setup failure", func(t *testing.T) {
		newAgentDataDir(t)
		cmd := sessionUsageCommand(t, "session", "usage-batch", "codex:a", "--server", "http://example.test", "--pg")
		_, err := sessionUsageBatchDataForCommand(cmd, []string{"codex:a"})
		require.ErrorContains(t, err, "mutually exclusive")
	})
	t.Run("writer failure", func(t *testing.T) {
		out := &sessionUsageBatchOutput{Results: []sessionUsageBatchResult{{
			RequestedID: "codex:a", ExitCode: 1, Error: "usage unavailable",
		}}}
		for _, format := range []string{"json", "human"} {
			t.Run(format, func(t *testing.T) {
				err := renderSessionUsageBatch(&failingRawSyncWriter{err: errors.New("output unavailable")}, out, format)
				require.ErrorContains(t, err, "output unavailable")
			})
		}
	})
}

func TestSessionUsageBatchMissingDiagnostic(t *testing.T) {
	newAgentDataDir(t)
	ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/usage") {
			http.NotFound(w, r)
		} else {
			writeJSONResponse(w, `{"id":"codex:missing","agent":"codex"}`)
		}
	})
	for _, format := range []string{"human", "json"} {
		t.Run(format, func(t *testing.T) {
			root := newRootCommand()
			root.SetArgs([]string{"session", "usage-batch", "codex:missing", "--server", ts.URL, "--own-only", "--format", format})
			var output strings.Builder
			root.SetOut(&output)
			stderr := captureStderr(t, func() { require.NoError(t, root.Execute()) })
			assert.Empty(t, stderr)
			assert.Equal(t, 1, strings.Count(output.String(), "session not found: codex:missing"))
		})
	}
}
