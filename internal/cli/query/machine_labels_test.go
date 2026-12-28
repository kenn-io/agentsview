package query

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/cli/clitest"
	"go.kenn.io/agentsview/internal/cli/daemontest"
	"go.kenn.io/agentsview/internal/cli/runtimetest"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

func TestMachineLabelCatalogDiscardsPartialResult(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer
	wantErr := errors.New("catalog unavailable")

	got := machineLabelCatalog(
		t.Context(), &stderr,
		func(context.Context) (service.MachineLabelCatalog, error) {
			return service.MachineLabelCatalog{"partial-key": "Partial Label"}, wantErr
		},
	)

	assert.Empty(t, got)
	assert.Equal(t, "warning: machine labels unavailable: catalog unavailable\n",
		stderr.String())
}

func TestMachineLabelCatalogNilSuccessReturnsEmpty(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer

	got := machineLabelCatalog(
		t.Context(), &stderr,
		func(context.Context) (service.MachineLabelCatalog, error) { return nil, nil },
	)

	assert.NotNil(t, got)
	assert.Empty(t, got)
	assert.Empty(t, stderr.String())
}

func TestSessionListJSONDegradesWhenMachineCatalogUnavailable(t *testing.T) {
	_ = clitest.NewAgentDataDir(t)
	server := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter, r *http.Request,
	) {
		if r.URL.Path == "/api/v1/machines" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":"catalog unavailable"}`)
			return
		}
		clitest.WriteJSONResponse(w, `{"sessions":[{"id":"remote-session","machine":"machine-key"}],"total":1}`)
	}))
	t.Cleanup(server.Close)
	root := newRootCommand()
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs([]string{
		"session", "list", "--server", server.URL, "--format", "json",
	})

	_, err := root.ExecuteC()
	require.NoError(t, err)
	var document sessionListDocument
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &document))
	require.Len(t, document.Sessions, 1)
	assert.Equal(t, "remote-session", document.Sessions[0].ID)
	assert.Empty(t, document.MachineLabels)
	assert.Contains(t, stderr.String(), "HTTP 500")
}

func TestMachineLabelCatalogHTTPNullBodyReturnsEmpty(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter, _ *http.Request,
	) {
		_, _ = io.WriteString(w,
			`{"machines":[],"machine_labels":null,"machine_aliases":null}`,
		)
	}))
	t.Cleanup(server.Close)
	var stderr bytes.Buffer

	labels := machineLabelCatalog(
		t.Context(), &stderr,
		func(ctx context.Context) (service.MachineLabelCatalog, error) {
			return service.MachineLabels(
				ctx, servicehttp.NewHTTPBackend(server.URL, "", true, ""),
			)
		},
	)

	assert.Empty(t, labels)
	assert.Empty(t, stderr.String())
}

func TestSessionListHumanSkipsMachineCatalog(t *testing.T) {
	_ = clitest.NewAgentDataDir(t)
	var machineRequests int
	server := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter, r *http.Request,
	) {
		if r.URL.Path == "/api/v1/machines" {
			machineRequests++
			return
		}
		clitest.WriteJSONResponse(w, `{"sessions":[],"total":0}`)
	}))
	t.Cleanup(server.Close)

	out, err := clitest.ExecuteCommand(
		newRootCommand(), "session", "list", "--server", server.URL,
	)

	require.NoError(t, err)
	assert.Zero(t, machineRequests)
	assert.NotEmpty(t, out)
}

func TestSessionListJSONIncludesMachineLabelCatalog(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	const machineKey = "machine-key"
	daemontest.SeedSessionsWithOpts(t, dataDir, clitest.SessionSeed{
		ID:      "session-with-machine-label",
		Project: "machine-label-project",
		Mut: func(s *db.Session) {
			s.Machine = machineKey
		},
	})
	database, err := archivedb.Wrap(db.Open(t.Context(), clitest.SessionsDBPath(dataDir)))
	require.NoError(t, err)
	require.NoError(t, database.SetSyncState(t.Context(),
		db.MachineLabelKeyPrefix+machineKey, "Build Host",
	))
	require.NoError(t, database.SetSyncState(t.Context(),
		db.MachineLabelKeyPrefix+"unrelated-machine", "Other Host",
	))
	require.NoError(t, database.Close())

	out, err := clitest.ExecuteCommand(
		newRootCommand(), "session", "list", "--format", "json",
	)

	require.NoError(t, err)
	var document struct {
		Sessions      []db.Session      `json:"sessions"`
		MachineLabels map[string]string `json:"machine_labels"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &document))
	require.Len(t, document.Sessions, 1)
	assert.Equal(t, machineKey, document.Sessions[0].Machine)
	assert.Equal(t, "Build Host", document.MachineLabels[machineKey])
	assert.NotContains(t, document.MachineLabels, "unrelated-machine")
}

func TestRunUsageDailyBreakdownJSONMachineLabelsFromDaemon(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	const machineKey = "machine-key"
	ts := runtimetest.SessionUsageRuntimeServerWithMachines(t,
		`{"machines":["machine-key","unrelated-machine"],"machine_labels":{"machine-key":"Build Host","unrelated-machine":"Other Host"},"machine_aliases":{}}`,
		func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteUsageStreamResponse(t, w, r, `{
				"schema_version":6,
				"projects":{},
				"daily":[{"date":"2026-06-01","machineBreakdowns":[{"machineName":"machine-key"}]}],
				"totals":{}
			}`)
		},
	)
	runtimetest.RegisterSyncRouteTestRuntime(t, dataDir, ts.URL)

	out := clitest.CaptureStdout(t, func() {
		runUsageDaily(t.Context(), UsageDailyConfig{
			JSON:      true,
			Breakdown: true,
			NoSync:    true,
			Since:     "2026-06-01",
			Until:     "2026-06-01",
			Timezone:  "UTC",
		})
	})

	var document usageDailyDocument
	require.NoError(t, json.Unmarshal([]byte(out), &document))
	require.Len(t, document.Daily, 1)
	require.Len(t, document.Daily[0].MachineBreakdowns, 1)
	assert.Equal(t, machineKey, document.Daily[0].MachineBreakdowns[0].MachineName)
	assert.Equal(t, "Build Host", document.MachineLabels[machineKey])
	assert.NotContains(t, document.MachineLabels, "unrelated-machine")
}

func TestRunUsageDailyBreakdownJSONEmitsEmptyMachineLabels(t *testing.T) {
	dataDir := clitest.NewAgentDataDir(t)
	ts := runtimetest.SessionUsageRuntimeServerWithMachines(t,
		`{"machines":[],"machine_labels":{},"machine_aliases":{}}`,
		func(w http.ResponseWriter, r *http.Request) {
			clitest.WriteUsageStreamResponse(t, w, r, `{
				"schema_version":6,
				"projects":{},
				"daily":[{"date":"2026-06-01","machineBreakdowns":[]}],
				"totals":{}
			}`)
		},
	)
	runtimetest.RegisterSyncRouteTestRuntime(t, dataDir, ts.URL)

	out := clitest.CaptureStdout(t, func() {
		runUsageDaily(t.Context(), UsageDailyConfig{
			JSON: true, Breakdown: true, NoSync: true,
			Since: "2026-06-01", Until: "2026-06-01", Timezone: "UTC",
		})
	})

	assert.Contains(t, out, `"machine_labels": {}`)
}

func TestRunUsageDailySkipsMachineLabelsWithoutJSONBreakdown(t *testing.T) {
	tests := []struct {
		name string
		cfg  UsageDailyConfig
	}{
		{name: "json without breakdown", cfg: UsageDailyConfig{JSON: true}},
		{name: "human table", cfg: UsageDailyConfig{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dataDir := clitest.NewAgentDataDir(t)
			machineRequests := 0
			ts := runtimetest.SessionUsageRuntimeServerWithMachines(t,
				`{"machines":[],"machine_labels":{},"machine_aliases":{}}`,
				func(w http.ResponseWriter, r *http.Request) {
					clitest.WriteUsageStreamResponse(t, w, r, clitest.SampleDailyUsageJSON)
				},
				func() { machineRequests++ },
			)
			runtimetest.RegisterSyncRouteTestRuntime(t, dataDir, ts.URL)
			cfg := tt.cfg
			cfg.NoSync = true
			cfg.Timezone = "UTC"

			clitest.CaptureStdout(t, func() { runUsageDaily(t.Context(), cfg) })

			assert.Zero(t, machineRequests)
		})
	}
}
