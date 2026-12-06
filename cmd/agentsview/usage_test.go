package main

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	humaRuntime "github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/thlib/go-timezone-local/tzlocal"
	"go.kenn.io/agentsview/internal/apiclient"
	"go.kenn.io/agentsview/internal/config"
	"go.kenn.io/agentsview/internal/cursorusage"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/pricingrefresh"
	"go.kenn.io/agentsview/internal/timeutil"
)

var goldenFixtureNow = time.Date(2026, 7, 3, 12, 0, 0, 0, time.UTC)

const (
	goldenDatabaseID       = "00000000-0000-4000-8000-000000000001"
	goldenArchiveID        = "00000000-0000-4000-8000-000000000002"
	goldenArchiveSalt      = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	goldenPricingUpdatedAt = "2026-07-03T12:00:00Z"
	goldenComputedModel    = "fixture-model-computed"
	goldenReportedModel    = "fixture-model-reported"
)

var goldenCursorSecret = []byte("agentsview-export-golden-secret-v1")

func TestFmtCost(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"zero is $0.00", "0", "$0.00"},
		{"under half a cent shows <$0.01", "0.001", "<$0.01"},
		{"half a cent rounds up to $0.01", "0.005", "$0.01"},
		{"typical cents", "0.45", "$0.45"},
		{"dollars", "12.34", "$12.34"},
		{"rounds to two decimals", "1.23456", "$1.23"},
		{"large value", "1234.56", "$1,234.56"},
		// A negative input shouldn't hit the <$0.01 branch.
		{"negative passes through", "-0.42", "-$0.42"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, fmtCost(money.MustParseDollars(tc.in)),
				"fmtCost(%v)", tc.in)
		})
	}
}

func TestPrintUsageStatuslineJSON(t *testing.T) {
	tests := []struct {
		name  string
		agent string
		cost  string
		want  usageStatuslineReport
	}{
		{
			name: "no agent filter omits the agent field",
			cost: "9.61",
			want: usageStatuslineReport{
				Date: "2026-08-04",
				Cost: money.Money{Microdollars: 9_610_000},
			},
		},
		{
			name:  "agent filter is reported",
			agent: "claude",
			cost:  "6.42",
			want: usageStatuslineReport{
				Date:  "2026-08-04",
				Cost:  money.Money{Microdollars: 6_420_000},
				Agent: "claude",
			},
		},
		{
			name: "an empty day still reports a zero cost",
			cost: "0",
			want: usageStatuslineReport{
				Date: "2026-08-04",
				Cost: money.Money{},
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := db.DailyUsageResult{
				Totals: db.UsageTotals{
					TotalCost: money.MustParseDollars(tc.cost),
				},
			}
			out := captureStdout(t, func() {
				require.NoError(t, printUsageStatuslineJSON(result, tc.agent, "2026-08-04"))
			})

			var got usageStatuslineReport
			require.NoError(t, json.Unmarshal([]byte(out), &got))
			assert.Equal(t, tc.want, got)
		})
	}
}

// The documented budget check reads .cost.microdollars, so the cost has to
// stay an exact integer: a formatted or rounded value would make a threshold
// comparison silently wrong.
func TestPrintUsageStatuslineJSONKeepsExactMicrodollars(t *testing.T) {
	result := db.DailyUsageResult{
		Totals: db.UsageTotals{
			TotalCost: money.Money{Microdollars: 25_000_001},
		},
	}

	out := captureStdout(t, func() {
		require.NoError(t, printUsageStatuslineJSON(result, "", "2026-08-04"))
	})

	assert.Contains(t, out, `"microdollars": 25000001`)
	assert.NotContains(t, out, "25.000001")
}

func TestUsageDailyGolden(t *testing.T) {
	setupExportGoldenDataDir(t)

	cmd := newRootCommand()
	cmd.SetArgs([]string{
		"usage", "daily",
		"--json",
		"--since", "2026-07-01",
		"--until", "2026-07-03",
		"--timezone", "UTC",
		"--offline",
		"--no-sync",
	})
	var err error
	stdout := captureStdout(t, func() {
		_, err = cmd.ExecuteC()
	})
	require.NoError(t, err, "usage daily json golden command")
	var report db.DailyUsageResult
	require.NoError(t, json.Unmarshal([]byte(stdout), &report))
	assert.Equal(t, export.UsageDailySchemaVersion, report.SchemaVersion)
	var document map[string]jsontext.Value
	require.NoError(t, json.Unmarshal([]byte(stdout), &document))
	_, hasMachineLabels := document["machine_labels"]
	assert.False(t, hasMachineLabels)

	assertCatalogGolden(t, "usage_daily_v6.json", []byte(stdout))
}

func TestUsageDailyBreakdownGolden(t *testing.T) {
	setupExportGoldenDataDir(t)

	cmd := newRootCommand()
	cmd.SetArgs([]string{
		"usage", "daily",
		"--json",
		"--breakdown",
		"--since", "2026-07-01",
		"--until", "2026-07-03",
		"--timezone", "UTC",
		"--offline",
		"--no-sync",
	})
	var err error
	stdout := captureStdout(t, func() {
		_, err = cmd.ExecuteC()
	})
	require.NoError(t, err, "usage daily json breakdown golden command")
	var report usageDailyDocument
	require.NoError(t, json.Unmarshal([]byte(stdout), &report))
	require.NotEmpty(t, report.Daily)
	assert.Equal(t, "Golden Host", report.MachineLabels["golden-host"])
	for _, daily := range report.Daily {
		require.Len(t, daily.MachineBreakdowns, 1)
		assert.Equal(t, "golden-host", daily.MachineBreakdowns[0].MachineName)
	}

	assertCatalogGolden(t, "usage_daily_breakdown_v6.json", []byte(stdout))
}

func setupExportGoldenDataDir(t *testing.T) string {
	t.Helper()
	dataDir := testDataDir(t)
	t.Setenv("TZ", "UTC")
	t.Setenv("AGENTSVIEW_CURSOR_ATTRIBUTION_DB",
		filepath.Join(dataDir, "missing-cursor-attribution.db"))
	writeGoldenCursorSecretConfig(t, dataDir)

	dbPath := sessionsDBPath(dataDir)
	database := dbtest.OpenTestDBAt(t, dbPath)
	seedExportGoldenArchive(t, database)
	require.NoError(t, database.Close(), "close golden database")
	setGoldenExportTimestamps(t, dbPath)
	return dataDir
}

func writeGoldenCursorSecretConfig(t *testing.T, dataDir string) {
	t.Helper()
	encoded := base64.StdEncoding.EncodeToString(goldenCursorSecret)
	require.NoError(t, os.WriteFile(
		filepath.Join(dataDir, "config.toml"),
		[]byte("cursor_secret = \""+encoded+"\"\n"),
		0o600,
	), "write golden config")
}

func seedExportGoldenArchive(t *testing.T, database *db.DB) {
	t.Helper()

	ctx := t.Context()
	database.SetCursorSecret(goldenCursorSecret)
	require.NoError(t, database.SetDatabaseIDForTest(ctx, goldenDatabaseID))
	require.NoError(t, database.SetArchiveIdentityForTest(
		ctx, goldenArchiveID, goldenArchiveSalt,
	))
	require.NoError(t, database.SetSyncState(ctx,
		db.MachineLabelKeyPrefix+"golden-host", "Golden Host",
	))
	require.NoError(t, database.UpsertModelPricing([]db.ModelPricing{
		{
			ModelPattern:         goldenComputedModel,
			InputPerMTok:         money.MustParseDollars("2"),
			OutputPerMTok:        money.MustParseDollars("8"),
			CacheCreationPerMTok: money.MustParseDollars("3"),
			CacheReadPerMTok:     money.MustParseDollars("0.5"),
		},
		{
			ModelPattern:         goldenReportedModel,
			InputPerMTok:         money.MustParseDollars("1"),
			OutputPerMTok:        money.MustParseDollars("4"),
			CacheCreationPerMTok: money.MustParseDollars("2"),
			CacheReadPerMTok:     money.MustParseDollars("0.25"),
		},
	}), "seed golden pricing")
	seedGoldenExportSession(t, database, goldenExportSessionSpec{
		id: "path-current", project: "path-project", agent: "claude",
		startedAt: "2026-07-03T11:00:00Z",
		endedAt:   "2026-07-03T11:10:00Z",
		model:     goldenReportedModel,
		costUSD:   dbtest.Ptr(money.MustParseDollars("0.0125")),
		cwd:       "/fixtures/path-project/pkg",
	})
	seedGoldenExportSession(t, database, goldenExportSessionSpec{
		id: "remote-current", project: "remote-project", agent: "codex",
		startedAt: "2026-07-03T10:00:00Z",
		endedAt:   "2026-07-03T10:30:00Z",
		model:     goldenComputedModel,
		tokenJSON: jsontext.Value(`{"input_tokens":1200,"output_tokens":240,` +
			`"cache_creation_input_tokens":80,"cache_read_input_tokens":400}`),
		outputTokens: 240,
		cwd:          "/fixtures/remote-project/worktrees/feature/app",
		gitBranch:    "feature/golden",
	})
	seedGoldenExportSession(t, database, goldenExportSessionSpec{
		id: "remote-yesterday", project: "remote-project", agent: "codex",
		startedAt:    "2026-07-02T09:00:00Z",
		endedAt:      "2026-07-02T09:20:00Z",
		model:        goldenComputedModel,
		tokenJSON:    jsontext.Value(`{"input_tokens":800,"output_tokens":160}`),
		outputTokens: 160,
		cwd:          "/fixtures/remote-project/worktrees/feature/cli",
		gitBranch:    "feature/golden",
	})
	seedGoldenExportSession(t, database, goldenExportSessionSpec{
		id: "unknown-older", project: "unknown-project", agent: "cursor",
		startedAt: "2026-07-01T08:00:00Z",
		endedAt:   "2026-07-01T08:05:00Z",
		model:     goldenReportedModel,
		costUSD:   dbtest.Ptr(money.MustParseDollars("0.0042")),
	})
	seedGoldenProjectIdentities(t, database)
}

func seedGoldenProjectIdentities(t *testing.T, database *db.DB) {
	t.Helper()

	ctx := t.Context()
	for _, sessionID := range []string{"remote-current", "remote-yesterday"} {
		require.NoError(t, database.UpsertProjectIdentityObservation(ctx,
			export.ProjectIdentityObservation{
				SessionID:            sessionID,
				Project:              "remote-project",
				Machine:              "golden-host",
				RootPath:             "/fixtures/remote-project/worktrees/feature",
				GitRemote:            "https://github.com/acme/remote-project.git",
				GitRemoteName:        "origin",
				RepositoryPath:       "/fixtures/remote-project",
				WorktreeName:         "feature",
				WorktreeRootPath:     "/fixtures/remote-project/worktrees/feature",
				WorktreeRelationship: export.WorktreeLinked,
				CheckoutState:        export.CheckoutBranch,
				GitBranch:            "feature/golden",
				ObservedAt:           goldenFixtureNow,
			}), "seed remote project identity")
	}
	require.NoError(t, database.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID:            "path-current",
			Project:              "path-project",
			Machine:              "golden-host",
			RootPath:             "/fixtures/path-project",
			RepositoryPath:       "/fixtures/path-project",
			WorktreeRootPath:     "/fixtures/path-project",
			WorktreeRelationship: export.WorktreeMain,
			CheckoutState:        export.CheckoutUnknown,
			ObservedAt:           goldenFixtureNow,
		}), "seed path project identity")
	require.NoError(t, database.UpsertProjectIdentityObservation(ctx,
		export.ProjectIdentityObservation{
			SessionID:  "unknown-older",
			Project:    "unknown-project",
			Machine:    "golden-host",
			ObservedAt: goldenFixtureNow,
		}), "seed unknown project identity")
}

type goldenExportSessionSpec struct {
	id           string
	project      string
	agent        string
	startedAt    string
	endedAt      string
	model        string
	tokenJSON    jsontext.Value
	outputTokens int
	costUSD      *money.Money
	cwd          string
	gitBranch    string
}

func seedGoldenExportSession(
	t *testing.T, database *db.DB, spec goldenExportSessionSpec,
) {
	t.Helper()

	session := db.Session{
		ID:               spec.id,
		Project:          spec.project,
		Machine:          "golden-host",
		Agent:            spec.agent,
		StartedAt:        &spec.startedAt,
		EndedAt:          &spec.endedAt,
		CreatedAt:        spec.startedAt,
		MessageCount:     4,
		UserMessageCount: 2,
		RelationshipType: "root",
		DataVersion:      db.CurrentDataVersion(),
		Cwd:              spec.cwd,
		GitBranch:        spec.gitBranch,
	}
	if spec.outputTokens > 0 {
		session.TotalOutputTokens = spec.outputTokens
		session.HasTotalOutputTokens = true
	}
	require.NoError(t, database.UpsertSession(t.Context(), session),
		"upsert golden session %s", spec.id)

	msgs := []db.Message{
		{
			SessionID: spec.id, Ordinal: 0, Role: "user",
			Content: "golden request", ContentLength: len("golden request"),
			Timestamp: spec.startedAt,
		},
		{
			SessionID: spec.id, Ordinal: 1, Role: "assistant",
			Content: "golden response", ContentLength: len("golden response"),
			Timestamp: addSeconds(spec.startedAt, 30), Model: spec.model,
		},
		{
			SessionID: spec.id, Ordinal: 2, Role: "user",
			Content: "follow up", ContentLength: len("follow up"),
			Timestamp: addMinutes(spec.startedAt, 2),
		},
		{
			SessionID: spec.id, Ordinal: 3, Role: "assistant",
			Content: "done", ContentLength: len("done"),
			Timestamp: addMinutes(spec.startedAt, 3), Model: spec.model,
		},
	}
	if len(spec.tokenJSON) > 0 {
		msgs[1].TokenUsage = spec.tokenJSON
		msgs[1].OutputTokens = spec.outputTokens
		msgs[1].HasOutputTokens = true
	}
	require.NoError(t, database.InsertMessages(t.Context(), msgs),
		"insert golden messages %s", spec.id)

	if spec.costUSD != nil {
		ordinal := 1
		require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(),
			spec.id, []db.UsageEvent{{
				SessionID:      spec.id,
				MessageOrdinal: &ordinal,
				Source:         "provider",
				Model:          spec.model,
				InputTokens:    300,
				OutputTokens:   60,
				Cost:           spec.costUSD,
				OccurredAt:     addMinutes(spec.startedAt, 1),
				DedupKey:       spec.id + ":provider-usage",
			}},
		), "seed golden usage event %s", spec.id)
	}
}

func setGoldenExportTimestamps(t *testing.T, dbPath string) {
	t.Helper()
	conn, err := sql.Open("sqlite3", dbPath)
	require.NoError(t, err, "open golden db for pricing timestamp")
	defer func() {
		require.NoError(t, conn.Close(), "close pricing timestamp db")
	}()
	_, err = conn.ExecContext(t.Context(), `
		UPDATE model_pricing SET updated_at = ?;
		UPDATE genai_pricing SET updated_at = ?;
		UPDATE sessions SET local_modified_at = ?`,
		goldenPricingUpdatedAt, goldenPricingUpdatedAt, "2026-07-03T12:00:00.123Z")
	require.NoError(t, err, "set deterministic export timestamps")
}

func assertGoldenBytes(t *testing.T, name string, got []byte) {
	t.Helper()

	path := filepath.Join("..", "..", "testdata", "golden", name)
	if *updateGolden {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755),
			"mkdir golden dir")
		require.NoError(t, os.WriteFile(path, got, 0o644),
			"write golden %s", name)
		t.Logf("rewrote %s (%d bytes)", path, len(got))
		return
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err, "read golden (run with -update to generate)")
	if strings.HasSuffix(name, ".json") {
		assert.JSONEq(t, string(want), string(got), "golden mismatch for %s", name)
		return
	}
	if strings.HasSuffix(name, ".ndjson") {
		wantLines := strings.Split(strings.TrimSpace(string(want)), "\n")
		gotLines := strings.Split(strings.TrimSpace(string(got)), "\n")
		require.Len(t, gotLines, len(wantLines), "line count for %s", name)
		for i := range wantLines {
			assert.JSONEq(t, wantLines[i], gotLines[i],
				"golden mismatch for %s line %d", name, i+1)
		}
		return
	}
	if !bytes.Equal(want, got) {
		assert.Equal(t, string(want), string(got),
			"golden mismatch for %s", name)
	}
}

func assertCatalogGolden(t *testing.T, name string, got []byte) {
	t.Helper()

	var metadata struct {
		Pricing struct {
			EffectiveRowCount int `json:"effective_row_count"`
		} `json:"pricing"`
	}
	require.NoError(t, json.Unmarshal(got, &metadata), "decode %s", name)
	require.Greater(t, metadata.Pricing.EffectiveRowCount, 1000,
		"pricing catalog row count for %s", name)

	path := filepath.Join("..", "..", "testdata", "golden", name)
	if *updateGolden {
		require.NoError(t, os.WriteFile(path, got, 0o644),
			"write golden %s", name)
		t.Logf("rewrote %s (%d bytes)", path, len(got))
		return
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err, "read golden (run with -update to generate)")

	var gotReport, wantReport map[string]any
	require.NoError(t, json.Unmarshal(got, &gotReport), "decode actual %s", name)
	require.NoError(t, json.Unmarshal(want, &wantReport), "decode golden %s", name)
	for _, report := range []map[string]any{gotReport, wantReport} {
		pricing, ok := report["pricing"].(map[string]any)
		require.True(t, ok, "pricing object for %s", name)
		delete(pricing, "effective_row_count")
		delete(pricing, "digest")
	}
	assert.Equal(t, wantReport, gotReport, "golden mismatch for %s", name)
}

func TestDefaultUsageDateRange(t *testing.T) {
	now := time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name  string
		from  string
		to    string
		wantF string
		wantT string
	}{
		{
			name:  "no flags returns 30-day window",
			wantF: "2024-05-16",
			wantT: "2024-06-15",
		},
		{
			name:  "explicit from fills to",
			from:  "2024-01-01",
			wantF: "2024-01-01",
			wantT: "2024-06-15",
		},
		{
			name:  "explicit to fills from",
			to:    "2024-01-31",
			wantF: "2024-01-01",
			wantT: "2024-01-31",
		},
		{
			name:  "explicit range preserved",
			from:  "2024-01-01",
			to:    "2024-01-31",
			wantF: "2024-01-01",
			wantT: "2024-01-31",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotF, gotT := defaultUsageDateRange(tc.from, tc.to, now)
			assert.Equal(t, tc.wantF, gotF)
			assert.Equal(t, tc.wantT, gotT)
		})
	}
}

func TestBufferedUsageSummaryQueryPreservesStreamFields(t *testing.T) {
	stream := apiclient.GetAPIV1UsageSummaryStreamQuery{
		GroupModels:       new(true),
		From:              &humaRuntime.Date{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
		To:                &humaRuntime.Date{Time: time.Date(2026, 1, 31, 0, 0, 0, 0, time.UTC)},
		Timezone:          new("UTC"),
		Agent:             new("codex"),
		Project:           new("project-a"),
		ProjectKey:        new("pl1:sha256:project-a"),
		Machine:           new("machine-a"),
		GitBranch:         new("branch-a"),
		ExcludeProject:    new("project-b"),
		ExcludeProjectKey: new("pl1:sha256:project-b"),
		ExcludeAgent:      new("cursor"),
		ExcludeModel:      new("model-a"),
		Model:             new("model-b"),
		MinUserMessages:   new(int64(3)),
		ActiveSince:       new(time.Date(2026, 1, 12, 8, 30, 0, 0, time.UTC)),
		Termination:       new("exit"),
		IncludeOneShot:    new(true),
		IncludeAutomated:  new(false),
		NoDefaultRange:    new(true),
		Breakdowns:        new(true),
		SessionCounts:     new(false),
	}
	want := apiclient.GetAPIV1UsageSummaryQuery{
		GroupModels:       stream.GroupModels,
		From:              stream.From,
		To:                stream.To,
		Timezone:          stream.Timezone,
		Agent:             stream.Agent,
		Project:           stream.Project,
		ProjectKey:        stream.ProjectKey,
		Machine:           stream.Machine,
		GitBranch:         stream.GitBranch,
		ExcludeProject:    stream.ExcludeProject,
		ExcludeProjectKey: stream.ExcludeProjectKey,
		ExcludeAgent:      stream.ExcludeAgent,
		ExcludeModel:      stream.ExcludeModel,
		Model:             stream.Model,
		MinUserMessages:   stream.MinUserMessages,
		ActiveSince:       stream.ActiveSince,
		Termination:       stream.Termination,
		IncludeOneShot:    stream.IncludeOneShot,
		IncludeAutomated:  stream.IncludeAutomated,
		NoDefaultRange:    stream.NoDefaultRange,
		Breakdowns:        stream.Breakdowns,
		SessionCounts:     stream.SessionCounts,
	}
	assert.Equal(t, want, bufferedUsageSummaryQuery(stream))
}

func TestFetchHTTPDailyUsage(t *testing.T) {
	var gotAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		assert.Equal(t, "/api/v1/usage/summary", r.URL.Path)
		assert.Equal(t, "2026-06-01", r.URL.Query().Get("from"))
		assert.Equal(t, "2026-06-02", r.URL.Query().Get("to"))
		assert.Equal(t, "America/Chicago", r.URL.Query().Get("timezone"))
		assert.Equal(t, "codex", r.URL.Query().Get("agent"))
		assert.Equal(t, "true", r.URL.Query().Get("no_default_range"))
		assert.Equal(t, "false", r.URL.Query().Get("breakdowns"))
		assert.Equal(t, "false", r.URL.Query().Get("session_counts"))
		assert.Equal(t, "true", r.URL.Query().Get("include_one_shot"))
		assert.Equal(t, "true", r.URL.Query().Get("include_automated"))
		gotAuth = r.Header.Get("Authorization")
		writeJSONResponse(w, sampleDailyUsageJSON)
	}))
	defer ts.Close()

	got, err := fetchHTTPDailyUsage(
		t.Context(),
		transport{Mode: transportHTTP, URL: ts.URL},
		"secret-token",
		dailyUsageQuery{
			Filter: db.UsageFilter{
				From:     "2026-06-01",
				To:       "2026-06-02",
				Timezone: "America/Chicago",
				Agent:    "codex",
			},
			NoDefaultRange: true,
		},
	)
	require.NoError(t, err)
	require.Len(t, got.Daily, 1)
	assert.Equal(t, "Bearer secret-token", gotAuth)
	assert.Equal(t, export.UsageDailySchemaVersion, got.SchemaVersion)
	require.NotNil(t, got.Pricing)
	assert.Contains(t, got.Pricing.Models, "gpt-5.1")
	require.Len(t, got.Projects, 1)
	for key, project := range got.Projects {
		assert.NotContains(t, key, "proj")
		assert.Equal(t, "proj", project.DisplayLabel)
		assert.Equal(t, export.ProjectResolutionUnknown, project.Resolution)
	}
	assert.Equal(t, 10, got.Totals.InputTokens)
	assert.Equal(t, 20, got.Daily[0].OutputTokens)
	assert.Equal(t, 1, got.SessionCounts.Total)
}

func TestLocalTimezoneWindowsNameProducesServerAcceptedUsageQuery(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("requires the Windows local timezone resolver")
	}
	t.Setenv("TZ", "")
	oldLocal := time.Local                                         //nolint:forbidigo // Exercise report formatting and date buckets in the local calendar timezone.
	time.Local = time.FixedZone("Eastern Standard Time", -5*60*60) //nolint:forbidigo // Exercise report formatting and date buckets in the local calendar timezone.
	t.Cleanup(func() { time.Local = oldLocal })                    //nolint:forbidigo // Exercise report formatting and date buckets in the local calendar timezone.
	expected, err := tzlocal.LocalTZ()
	require.NoError(t, err)
	require.NotEmpty(t, expected)

	var gotTimezones []string
	ts := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter, r *http.Request,
	) {
		tz := r.URL.Query().Get("timezone")
		gotTimezones = append(gotTimezones, tz)
		if tz == "Eastern Standard Time" {
			w.WriteHeader(http.StatusBadRequest)
			writeJSONResponse(w, `{"error":"invalid timezone: Eastern Standard Time"}`)
			return
		}
		if tz != expected {
			w.WriteHeader(http.StatusBadRequest)
			writeJSONResponse(w, `{"error":"invalid timezone: `+tz+`"}`)
			return
		}
		writeJSONResponse(w, sampleDailyUsageJSON)
	}))
	t.Cleanup(ts.Close)

	base, err := fetchHTTPDailyUsage(t.Context(), transport{URL: ts.URL}, "",
		dailyUsageQuery{Filter: db.UsageFilter{
			Timezone: time.Now().Location().String(),
		}, NoDefaultRange: true})
	assert.Equal(t, dailyUsageReport{}, base)
	require.EqualError(t, err,
		`usage summary: HTTP 400: {"error":"invalid timezone: Eastern Standard Time"}`)
	t.Logf("base: timezone=%q error=%v", gotTimezones[0], err)

	head, err := fetchHTTPDailyUsage(t.Context(), transport{URL: ts.URL}, "",
		dailyUsageQuery{Filter: db.UsageFilter{
			Timezone: localTimezone(),
		}, NoDefaultRange: true})
	require.NoError(t, err)
	require.Len(t, head.Daily, 1)
	assert.Equal(t, expected, gotTimezones[1])
	t.Logf("head: timezone=%q status=200 daily=%d", gotTimezones[1], len(head.Daily))
}

func TestUsageDateForTimezoneFallsBackToUTC(t *testing.T) {
	now := time.Date(2026, 7, 3, 22, 30, 0, 0, time.FixedZone("local", -5*60*60))
	assert.Equal(t, "2026-07-03", usageDateForTimezone(now, "America/New_York"))
	assert.Equal(t, "2026-07-04", usageDateForTimezone(now, "UTC"))
	assert.Equal(t, "2026-07-04", usageDateForTimezone(now, "not/a-zone"))
}

func TestRunUsageDailyDefaultsToMappedLocalTimezone(t *testing.T) {
	t.Setenv("TZ", "America/New_York")
	oldLocal := time.Local                                         //nolint:forbidigo // Exercise report formatting and date buckets in the local calendar timezone.
	time.Local = time.FixedZone("Eastern Standard Time", -5*60*60) //nolint:forbidigo // Exercise report formatting and date buckets in the local calendar timezone.
	t.Cleanup(func() { time.Local = oldLocal })                    //nolint:forbidigo // Exercise report formatting and date buckets in the local calendar timezone.
	dataDir := newAgentDataDir(t)
	var gotTimezone string
	ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotTimezone = r.URL.Query().Get("timezone")
		writeUsageStreamResponse(t, w, r, sampleDailyUsageJSON)
	})
	registerSyncRouteTestRuntime(t, dataDir, ts.URL)

	captureStdout(t, func() {
		runUsageDaily(t.Context(), UsageDailyConfig{JSON: true, Offline: false})
	})
	assert.Equal(t, "America/New_York", gotTimezone)
}

func TestRunUsageStatuslineDefaultsToMappedLocalTimezone(t *testing.T) {
	t.Setenv("TZ", "America/New_York")
	oldLocal := time.Local                                         //nolint:forbidigo // Exercise report formatting and date buckets in the local calendar timezone.
	time.Local = time.FixedZone("Eastern Standard Time", -5*60*60) //nolint:forbidigo // Exercise report formatting and date buckets in the local calendar timezone.
	t.Cleanup(func() { time.Local = oldLocal })                    //nolint:forbidigo // Exercise report formatting and date buckets in the local calendar timezone.
	dataDir := newAgentDataDir(t)
	var gotTimezone string
	ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotTimezone = r.URL.Query().Get("timezone")
		writeJSONResponse(w, sampleDailyUsageJSON)
	})
	registerSyncRouteTestRuntime(t, dataDir, ts.URL)

	captureStdout(t, func() {
		runUsageStatusline(t.Context(), UsageStatuslineConfig{JSON: true})
	})
	assert.Equal(t, "America/New_York", gotTimezone)
}

func TestCursorUsageWindowUsesMappedLocalTimezone(t *testing.T) {
	t.Setenv("TZ", "America/New_York")
	oldLocal := time.Local                                         //nolint:forbidigo // Exercise report formatting and date buckets in the local calendar timezone.
	time.Local = time.FixedZone("Eastern Standard Time", -5*60*60) //nolint:forbidigo // Exercise report formatting and date buckets in the local calendar timezone.
	t.Cleanup(func() { time.Local = oldLocal })                    //nolint:forbidigo // Exercise report formatting and date buckets in the local calendar timezone.

	loc := timeutil.LocalLocation()
	assert.Equal(t, "America/New_York", loc.String())
	start, end, err := resolveCursorUsageWindow(UsageCursorConfig{
		Since: "2026-03-08", Until: "2026-03-08",
	}, loc)
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 3, 8, 5, 0, 0, 0, time.UTC), start)
	assert.Equal(t, time.Date(2026, 3, 9, 3, 59, 59, 999000000, time.UTC), end)
}

func TestFetchHTTPDailyUsageMissingProjectsDefaultsEmptyMap(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		writeJSONResponse(w, `{
			"schema_version": 1,
			"totals": {},
			"daily": [],
			"sessionCounts": {}
		}`)
	}))
	defer ts.Close()

	got, err := fetchHTTPDailyUsage(
		t.Context(),
		transport{Mode: transportHTTP, URL: ts.URL},
		"",
		dailyUsageQuery{NoDefaultRange: true},
	)
	require.NoError(t, err)
	assert.NotNil(t, got.Projects)
	assert.Empty(t, got.Projects)
}

func TestFetchHTTPDailyUsagePreservesExcludedSessionFilters(t *testing.T) {
	var gotQuery url.Values
	ts := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		gotQuery = r.URL.Query()
		writeJSONResponse(w, emptyDailyUsageJSON)
	}))
	defer ts.Close()

	_, err := fetchHTTPDailyUsage(
		t.Context(),
		transport{Mode: transportHTTP, URL: ts.URL},
		"",
		dailyUsageQuery{
			Filter: db.UsageFilter{
				From:             "2026-06-01",
				ExcludeOneShot:   true,
				ExcludeAutomated: true,
			},
			NoDefaultRange: true,
		},
	)
	require.NoError(t, err)
	assert.Equal(t, "false", gotQuery.Get("include_one_shot"))
	assert.Equal(t, "false", gotQuery.Get("include_automated"))
}

func TestFetchHTTPDailyUsagePreservesOpenEndedRange(t *testing.T) {
	var gotQuery string
	ts := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		gotQuery = r.URL.RawQuery
		writeJSONResponse(w, emptyDailyUsageJSON)
	}))
	defer ts.Close()

	_, err := fetchHTTPDailyUsage(
		t.Context(),
		transport{Mode: transportHTTP, URL: ts.URL},
		"",
		dailyUsageQuery{
			Filter:         db.UsageFilter{To: "2026-06-02", Timezone: "UTC"},
			NoDefaultRange: true,
		},
	)
	require.NoError(t, err)
	assert.Contains(t, gotQuery, "no_default_range=true")
	assert.NotContains(t, gotQuery, "from=")
	assert.Contains(t, gotQuery, "to=2026-06-02")
}

func TestFetchHTTPDailyUsageAllowsDefaultRangeWhenRangeEmpty(t *testing.T) {
	var gotQuery url.Values
	ts := httptest.NewServer(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		gotQuery = r.URL.Query()
		writeJSONResponse(w, emptyDailyUsageJSON)
	}))
	defer ts.Close()

	_, err := fetchHTTPDailyUsage(
		t.Context(),
		transport{Mode: transportHTTP, URL: ts.URL},
		"",
		dailyUsageQuery{
			Filter:         db.UsageFilter{Timezone: "UTC"},
			NoDefaultRange: false,
		},
	)
	require.NoError(t, err)
	assert.Equal(t, "false", gotQuery.Get("no_default_range"))
	assert.NotContains(t, gotQuery, "from")
	assert.NotContains(t, gotQuery, "to")
}

func TestRunUsageDailyUsesDiscoveredDaemon(t *testing.T) {
	dataDir := newAgentDataDir(t)

	var gotPath string
	ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		assert.Equal(t, "2026-06-01", r.URL.Query().Get("from"))
		assert.Equal(t, "2026-06-02", r.URL.Query().Get("to"))
		assert.Equal(t, "true", r.URL.Query().Get("no_default_range"))
		assert.Equal(t, "false", r.URL.Query().Get("breakdowns"))
		assert.Equal(t, "true", r.URL.Query().Get("session_counts"))
		writeUsageStreamResponse(t, w, r, sampleDailyUsageJSON)
	})
	registerSyncRouteTestRuntime(t, dataDir, ts.URL)

	out := captureStdout(t, func() {
		runUsageDaily(t.Context(), UsageDailyConfig{
			JSON:     true,
			Since:    "2026-06-01",
			Until:    "2026-06-02",
			Timezone: "UTC",
		})
	})

	assert.Equal(t, "/api/v1/usage/summary/stream", gotPath)
	assert.Contains(t, out, `"microdollars": 420000`)
	assertNoLocalSessionsDB(t, dataDir)
}

// TestRunUsageDailyResolvesDurationSince proves a duration --since (e.g.
// "14d") is resolved to a concrete YYYY-MM-DD before it reaches the query
// layer, not forwarded verbatim.
func TestRunUsageDailyResolvesDurationSince(t *testing.T) {
	dataDir := newAgentDataDir(t)

	var gotFrom string
	ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotFrom = r.URL.Query().Get("from")
		assert.Equal(t, "true", r.URL.Query().Get("no_default_range"))
		writeUsageStreamResponse(t, w, r, sampleDailyUsageJSON)
	})
	registerSyncRouteTestRuntime(t, dataDir, ts.URL)

	_ = captureStdout(t, func() {
		runUsageDaily(t.Context(), UsageDailyConfig{
			JSON:     true,
			Since:    "14d",
			Timezone: "UTC",
		})
	})

	// Exact date math is pinned by TestResolveUsageWindow; here we only
	// prove the duration resolved to a concrete date, not forwarded as
	// "14d".
	assert.NotEqual(t, "14d", gotFrom, "duration should be resolved, not forwarded")
	assert.Regexp(t, `^\d{4}-\d{2}-\d{2}$`, gotFrom,
		"duration --since should resolve to a concrete YYYY-MM-DD date")
	assertNoLocalSessionsDB(t, dataDir)
}

func TestResolveUsageWindow(t *testing.T) {
	now := time.Date(2026, 4, 18, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name             string
		since, until     string
		wantFrom, wantTo string
		wantErrSubstring string
	}{
		{name: "empty passes through"},
		{name: "duration since anchors at now", since: "14d", wantFrom: "2026-04-04"},
		{name: "Nh duration since", since: "48h", wantFrom: "2026-04-16"},
		{
			name: "duration since anchors to explicit until", since: "14d",
			until: "2026-04-10", wantFrom: "2026-03-27", wantTo: "2026-04-10",
		},
		{
			name: "duration since anchors to duration until", since: "7d",
			until: "30d", wantFrom: "2026-03-12", wantTo: "2026-03-19",
		},
		{
			name: "dates pass through", since: "2026-04-01", until: "2026-04-10",
			wantFrom: "2026-04-01", wantTo: "2026-04-10",
		},
		{
			name: "equal bounds are a valid single day", since: "2026-04-10",
			until: "2026-04-10", wantFrom: "2026-04-10", wantTo: "2026-04-10",
		},
		{name: "garbage since", since: "7x", wantErrSubstring: "invalid --since"},
		{name: "garbage until", until: "nope", wantErrSubstring: "invalid --until"},
		{
			name: "inverted explicit window", since: "2026-06-20", until: "2026-06-13",
			wantErrSubstring: "must not be after",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			from, to, err := resolveUsageWindow(tc.since, tc.until, now, time.UTC)
			if tc.wantErrSubstring != "" {
				require.Error(t, err, "expected an error")
				assert.Contains(t, err.Error(), tc.wantErrSubstring)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantFrom, from, "from")
			assert.Equal(t, tc.wantTo, to, "to")
		})
	}
}

func TestResolveUsageWindowUsesReportTimezone(t *testing.T) {
	loc, err := time.LoadLocation("America/Los_Angeles")
	require.NoError(t, err)
	now := time.Date(2026, 4, 17, 19, 0, 0, 0, loc)

	tests := []struct {
		name             string
		since, until     string
		wantFrom, wantTo string
	}{
		{
			name:     "duration since formats report local date",
			since:    "1d",
			wantFrom: "2026-04-16",
		},
		{
			name:     "duration since anchors to until in report timezone",
			since:    "1d",
			until:    "2026-04-10",
			wantFrom: "2026-04-09",
			wantTo:   "2026-04-10",
		},
		{
			name:     "explicit dates pass through unchanged",
			since:    "2026-04-01",
			until:    "2026-04-10",
			wantFrom: "2026-04-01",
			wantTo:   "2026-04-10",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			from, to, err := resolveUsageWindow(tc.since, tc.until, now, loc)
			require.NoError(t, err)
			assert.Equal(t, tc.wantFrom, from, "from")
			assert.Equal(t, tc.wantTo, to, "to")
		})
	}
}

func TestRunUsageDailyTableSkipsDaemonSessionCounts(t *testing.T) {
	dataDir := newAgentDataDir(t)

	var gotSessionCounts string
	ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotSessionCounts = r.URL.Query().Get("session_counts")
		writeUsageStreamResponse(t, w, r, sampleDailyUsageJSON)
	})
	registerSyncRouteTestRuntime(t, dataDir, ts.URL)

	out := captureStdout(t, func() {
		runUsageDaily(t.Context(), UsageDailyConfig{Timezone: "UTC"})
	})

	assert.Equal(t, "false", gotSessionCounts)
	assert.Contains(t, out, "TOTAL")
	assertNoLocalSessionsDB(t, dataDir)
}

func TestRunUsageDailyBreakdownUsesDaemonBreakdowns(t *testing.T) {
	dataDir := newAgentDataDir(t)

	var gotBreakdowns string
	ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotBreakdowns = r.URL.Query().Get("breakdowns")
		writeUsageStreamResponse(t, w, r, sampleDailyUsageJSON)
	})
	registerSyncRouteTestRuntime(t, dataDir, ts.URL)

	_ = captureStdout(t, func() {
		runUsageDaily(t.Context(), UsageDailyConfig{
			JSON:      true,
			Breakdown: true,
			Timezone:  "UTC",
		})
	})

	assert.Equal(t, "true", gotBreakdowns)
	assertNoLocalSessionsDB(t, dataDir)
}

func TestRunUsageDailyDefaultRangeUsesDaemonDefaults(t *testing.T) {
	dataDir := newAgentDataDir(t)

	var gotQuery url.Values
	ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		writeUsageStreamResponse(t, w, r, sampleDailyUsageJSON)
	})
	registerSyncRouteTestRuntime(t, dataDir, ts.URL)

	out := captureStdout(t, func() {
		runUsageDaily(t.Context(), UsageDailyConfig{
			JSON:     true,
			Timezone: "UTC",
		})
	})

	assert.Equal(t, "false", gotQuery.Get("no_default_range"))
	assert.NotContains(t, gotQuery, "from")
	assert.NotContains(t, gotQuery, "to")
	assert.Contains(t, out, `"microdollars": 420000`)
	assertNoLocalSessionsDB(t, dataDir)
}

func TestRunUsageDailyAllPreservesEmptyRangeWithDiscoveredDaemon(t *testing.T) {
	dataDir := newAgentDataDir(t)

	var gotQuery url.Values
	ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		writeUsageStreamResponse(t, w, r, totalCostOnlyUsageJSON)
	})
	registerSyncRouteTestRuntime(t, dataDir, ts.URL)

	out := captureStdout(t, func() {
		runUsageDaily(t.Context(), UsageDailyConfig{
			JSON:     true,
			All:      true,
			Timezone: "UTC",
		})
	})

	assert.Equal(t, "true", gotQuery.Get("no_default_range"))
	assert.NotContains(t, gotQuery, "from")
	assert.NotContains(t, gotQuery, "to")
	assert.Contains(t, out, `"microdollars": 420000`)
	assertNoLocalSessionsDB(t, dataDir)
}

func TestRunUsageDailyNoSyncUsesDiscoveredDaemon(t *testing.T) {
	dataDir := newAgentDataDir(t)

	var gotPath string
	ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		writeUsageStreamResponse(t, w, r, totalCostOnlyUsageJSON)
	})
	registerSyncRouteTestRuntime(t, dataDir, ts.URL)

	out := captureStdout(t, func() {
		runUsageDaily(t.Context(), UsageDailyConfig{
			JSON:     true,
			NoSync:   true,
			Since:    "2026-06-01",
			Until:    "2026-06-02",
			Timezone: "UTC",
		})
	})

	assert.Equal(t, "/api/v1/usage/summary/stream", gotPath)
	assert.Contains(t, out, `"microdollars": 420000`)
	assertNoLocalSessionsDB(t, dataDir)
}

func TestRunUsageDailyOfflineUsesReadOnlyDBWhenWriteLockHeld(t *testing.T) {
	dataDir := setupGoldenStatsDataDir(t)
	writeCustomModelPricingConfig(t, dataDir)

	lock, err := acquireWriteOwnerLock(t.Context(), dataDir)
	require.NoError(t, err)
	defer func() { require.NoError(t, lock.Close()) }()

	out := captureStdout(t, func() {
		runUsageDaily(t.Context(), UsageDailyConfig{
			JSON:     true,
			Offline:  true,
			Since:    "2026-04-01",
			Until:    "2026-04-15",
			Timezone: "UTC",
		})
	})

	assert.Contains(t, out, `"daily"`)
	assert.Contains(t, out, `"totalCost"`)
	var got db.DailyUsageResult
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Greater(t, got.Totals.TotalCost.Microdollars, int64(600_000_000),
		"offline read-only usage must preserve custom pricing")
}

func TestApplyFallbackPricingPreservesReadOnlyLongContextBands(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	writable := dbtest.OpenTestDBAt(t, dbPath)
	startedAt := "2026-07-03T12:00:00Z"
	require.NoError(t, writable.UpsertSession(t.Context(), db.Session{
		ID: "long-context", Project: "pricing", Machine: "local", Agent: "codex",
		StartedAt: &startedAt,
	}))
	ordinal := 1
	require.NoError(t, writable.ReplaceSessionUsageEvents(t.Context(), "long-context", []db.UsageEvent{{
		MessageOrdinal: &ordinal,
		Source:         "codex",
		Model:          "gpt-5.5",
		InputTokens:    272_001,
		OccurredAt:     startedAt,
		DedupKey:       "request-1",
	}}))
	require.NoError(t, writable.Close())

	readonly, err := db.OpenReadOnly(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, readonly.Close()) })
	applyFallbackPricing(readonly, nil)

	got, err := readonly.GetDailyUsage(t.Context(), db.UsageFilter{
		From: "2026-07-03", To: "2026-07-03", Timezone: "UTC",
	})
	require.NoError(t, err)

	assert.Equal(t, money.Money{Microdollars: 2_720_010}, got.Totals.TotalCost)
}

func TestArchiveQueryBackendOfflineSkipsDaemonForDailyUsage(t *testing.T) {
	dataDir := newAgentDataDir(t)
	copyGoldenFixtureDB(t, sessionsDBPath(dataDir))

	var called bool
	ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusInternalServerError)
	})
	registerSyncRouteTestRuntime(t, dataDir, ts.URL)

	backend := resolveTestArchiveQueryBackend(t, defaultArchiveQueryPolicy(
		func(p *archiveQueryPolicy) {
			p.Offline = true
			p.AutoStart = true
		},
	))
	assert.IsType(t, localArchiveQueryBackend{}, backend)
	assert.False(t, called)
}

func TestLocalArchiveQueryDailyUsageAppliesDefaultRange(t *testing.T) {
	d := newTestDB(t)
	require.NoError(t, d.UpsertModelPricing([]db.ModelPricing{{
		ModelPattern:  "test-model",
		InputPerMTok:  money.MustParseDollars("1"),
		OutputPerMTok: money.MustParseDollars("1"),
	}}))

	recent := time.Now().UTC().AddDate(0, 0, -2).Format(time.RFC3339)
	old := time.Now().UTC().AddDate(0, 0, -60).Format(time.RFC3339)
	future := time.Now().UTC().AddDate(0, 0, 2).Format(time.RFC3339)
	upsertSession(t, d, "recent", "codex", recent)
	upsertSession(t, d, "old", "codex", old)
	upsertSession(t, d, "future", "codex", future)
	require.NoError(t, d.InsertMessages(t.Context(), []db.Message{
		{
			SessionID:  "recent",
			Ordinal:    0,
			Role:       "assistant",
			Timestamp:  recent,
			Model:      "test-model",
			TokenUsage: jsontext.Value(`{"input_tokens":10,"output_tokens":1}`),
		},
		{
			SessionID:  "old",
			Ordinal:    0,
			Role:       "assistant",
			Timestamp:  old,
			Model:      "test-model",
			TokenUsage: jsontext.Value(`{"input_tokens":20,"output_tokens":2}`),
		},
		{
			SessionID:  "future",
			Ordinal:    0,
			Role:       "assistant",
			Timestamp:  future,
			Model:      "test-model",
			TokenUsage: jsontext.Value(`{"input_tokens":40,"output_tokens":4}`),
		},
	}))

	backend := localArchiveQueryBackend{
		cfg:           config.Config{},
		database:      d,
		offline:       true,
		skipFreshData: true,
	}
	defaulted, err := backend.DailyUsage(t.Context(), dailyUsageQuery{
		Filter: db.UsageFilter{Timezone: "UTC"},
	})
	require.NoError(t, err)
	assert.Equal(t, 10, defaulted.Totals.InputTokens)

	all, err := backend.DailyUsage(t.Context(), dailyUsageQuery{
		Filter:         db.UsageFilter{Timezone: "UTC"},
		NoDefaultRange: true,
	})
	require.NoError(t, err)
	assert.Equal(t, 70, all.Totals.InputTokens)

	withBreakdowns, err := backend.DailyUsage(t.Context(), dailyUsageQuery{
		Filter:         db.UsageFilter{Timezone: "UTC"},
		NoDefaultRange: true,
		Breakdowns:     true,
	})
	require.NoError(t, err)
	require.NotEmpty(t, withBreakdowns.Daily)
	assert.NotEmpty(t, withBreakdowns.Daily[0].ProjectBreakdowns)
	assert.NotEmpty(t, withBreakdowns.Daily[0].AgentBreakdowns)
}

func TestUsageDailyJSONIncludesExportMetadata(t *testing.T) {
	dataDir := testDataDir(t)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	fallbackModel := fallbackPricedModel(t)
	require.NoError(t, pricingrefresh.SeedFallback(database))
	seedUsageDailyExportMetadataFixture(t, database, fallbackModel)
	require.NoError(t, database.Close())

	out := captureStdout(t, func() {
		runUsageDaily(t.Context(), UsageDailyConfig{
			JSON: true, Since: "2026-06-01", Until: "2026-06-01",
			Timezone: "UTC", Offline: true, NoSync: true,
		})
	})

	var got db.DailyUsageResult
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, export.UsageDailySchemaVersion, got.SchemaVersion)
	require.NotNil(t, got.Pricing)
	require.Contains(t, got.Pricing.Models, "gpt-5.1")
	require.Contains(t, got.Pricing.Models, fallbackModel)
	assert.Equal(t, export.CostSourceReported,
		got.Pricing.Models["gpt-5.1"].CostSource)
	assert.Equal(t, export.CostSourceComputed,
		got.Pricing.Models[fallbackModel].CostSource)
	assert.True(t, got.Pricing.Fallback.Used)
	assert.Contains(t, got.Pricing.Fallback.Models, fallbackModel)
	require.Len(t, got.Projects, 1)
	var projectKey string
	for key, project := range got.Projects {
		projectKey = key
		assert.NotContains(t, key, "shared-project")
		assert.Equal(t, "shared-project", project.DisplayLabel)
		assert.Equal(t, export.ProjectResolutionUnknown, project.Resolution)
	}

	require.Len(t, got.Daily, 1)
	assert.Equal(t, "2026-06-01", got.Daily[0].Date)
	assert.ElementsMatch(t, []string{"gpt-5.1", fallbackModel},
		got.Daily[0].ModelsUsed)
	assert.Equal(t, 300, got.Totals.InputTokens)
	assert.Equal(t, 150, got.Totals.OutputTokens)
	assert.Equal(t, 2, got.SessionCounts.Total)
	assert.Equal(t, map[string]int{projectKey: 2},
		got.SessionCounts.ByProject)
}

func TestUsageDailyJSONPricesCodexAutoReviewAsLuna(t *testing.T) {
	dataDir := testDataDir(t)
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	require.NoError(t, pricingrefresh.SeedFallback(database))
	started := "2026-10-01T12:00:00Z"
	require.NoError(t, database.UpsertSession(t.Context(), db.Session{
		ID: "usage-auto-review", Project: "shared-project", Machine: "test",
		Agent: "codex", StartedAt: &started, EndedAt: &started,
		CreatedAt: started, MessageCount: 1, RelationshipType: "root",
		DataVersion: 1,
	}))
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{{
		SessionID: "usage-auto-review", Ordinal: 0, Role: "assistant",
		Timestamp: started, Model: "codex-auto-review",
		TokenUsage: jsontext.Value(`{"cache_read_input_tokens":900000,"input_tokens":100000,"output_tokens":10000}`),
	}}))
	require.NoError(t, database.Close())

	out := captureStdout(t, func() {
		runUsageDaily(t.Context(), UsageDailyConfig{
			JSON: true, Breakdown: true, Since: "2026-10-01",
			Until: "2026-10-01", Timezone: "UTC", Offline: true, NoSync: true,
		})
	})

	var got db.DailyUsageResult
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	require.Len(t, got.Daily, 1)
	require.Len(t, got.Daily[0].ModelBreakdowns, 1)
	breakdown := got.Daily[0].ModelBreakdowns[0]
	assert.Equal(t, "codex-auto-review", breakdown.ModelName)
	assert.Positive(t, breakdown.Cost.Microdollars)
	require.NotNil(t, got.Pricing)
	require.Contains(t, got.Pricing.Models, "codex-auto-review")
	assert.NotContains(t, got.Pricing.Models, "gpt-5.6-luna")
	resolutions := got.Pricing.Models["codex-auto-review"].Resolutions
	require.Len(t, resolutions, 1)
	assert.Equal(t, "gpt-5.6-luna", resolutions[0].PricedModel)
	assert.NotNil(t, resolutions[0].MatchedPattern)
}

func seedUsageDailyExportMetadataFixture(
	t *testing.T, database *db.DB, fallbackModel string,
) {
	t.Helper()

	started := "2026-06-01T10:00:00Z"
	ended := "2026-06-01T10:05:00Z"
	for _, id := range []string{"reported-cost", "fallback-cost"} {
		require.NoError(t, database.UpsertSession(t.Context(), db.Session{
			ID: "usage-meta-" + id, Project: "shared-project",
			Machine: "test", Agent: "codex", StartedAt: &started,
			EndedAt: &ended, CreatedAt: started, MessageCount: 2,
			UserMessageCount: 1, RelationshipType: "root", DataVersion: 1,
		}))
	}
	require.NoError(t, database.InsertMessages(t.Context(), []db.Message{
		{
			SessionID: "usage-meta-reported-cost", Ordinal: 0,
			Role: "assistant", Timestamp: started, Model: "gpt-5.1",
		},
		{
			SessionID: "usage-meta-fallback-cost", Ordinal: 0,
			Role: "assistant", Timestamp: started, Model: fallbackModel,
			TokenUsage: jsontext.Value(`{"input_tokens":200,"output_tokens":100}`),
		},
	}))
	cost := money.MustParseDollars("0.25")
	ordinal := 1
	require.NoError(t, database.ReplaceSessionUsageEvents(t.Context(),
		"usage-meta-reported-cost", []db.UsageEvent{{
			SessionID: "usage-meta-reported-cost", MessageOrdinal: &ordinal,
			Source: "session", Model: "gpt-5.1", InputTokens: 100,
			OutputTokens: 50, Cost: &cost,
			OccurredAt: "2026-06-01T10:01:00Z",
			DedupKey:   "usage-meta-reported-cost:event",
		}},
	))
}

func TestFormatDailyUsageJSON(t *testing.T) {
	result := db.DailyUsageResult{
		Daily: []db.DailyUsageEntry{
			{
				Date:                "2024-06-15",
				InputTokens:         50000,
				OutputTokens:        12000,
				CacheCreationTokens: 8000,
				CacheReadTokens:     30000,
				TotalCost:           money.MustParseDollars("0.45"),
				ModelsUsed:          []string{"claude-sonnet-4-20250514"},
				ModelBreakdowns: []db.ModelBreakdown{
					{
						ModelName:           "claude-sonnet-4-20250514",
						InputTokens:         50000,
						OutputTokens:        12000,
						CacheCreationTokens: 8000,
						CacheReadTokens:     30000,
						Cost:                money.MustParseDollars("0.45"),
					},
				},
			},
		},
		Totals: db.UsageTotals{
			InputTokens:         50000,
			OutputTokens:        12000,
			CacheCreationTokens: 8000,
			CacheReadTokens:     30000,
			TotalCost:           money.MustParseDollars("0.45"),
		},
	}

	out, err := json.Marshal(result)
	require.NoError(t, err, "json.Marshal failed")

	var decoded map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(out, &decoded),
		"json.Unmarshal failed")

	assert.Contains(t, decoded, "daily", "missing 'daily' key in JSON output")
	assert.Contains(t, decoded, "totals", "missing 'totals' key in JSON output")

	// Verify daily array has expected entry
	var daily []map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(decoded["daily"], &daily),
		"parsing daily array")
	require.Len(t, daily, 1, "daily length")

	// Check expected fields exist in daily entry
	wantFields := []string{
		"date", "inputTokens", "outputTokens",
		"cacheCreationTokens", "cacheReadTokens",
		"totalCost", "modelsUsed", "modelBreakdowns",
		"machineBreakdowns",
	}
	for _, f := range wantFields {
		assert.Contains(t, daily[0], f,
			"missing field %q in daily entry", f)
	}

	// Verify totals fields
	var totals map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(decoded["totals"], &totals),
		"parsing totals")
	totalFields := []string{
		"inputTokens", "outputTokens",
		"cacheCreationTokens", "cacheReadTokens",
		"totalCost",
	}
	for _, f := range totalFields {
		assert.Contains(t, totals, f,
			"missing field %q in totals", f)
	}
}

func TestNewUsageCursorCommandUsesConfigFallbacksAndSharedPagination(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
	require.NoError(t, os.WriteFile(
		filepath.Join(dataDir, "config.toml"),
		[]byte(
			"cursor_admin_api_key = 'config-key'\n"+
				"cursor_admin_email = 'config@example.com'\n"+
				"cursor_admin_user_id = '152683922'\n",
		),
		0o600,
	), "write config")

	var requests []map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !assert.Equal(t, "/teams/filtered-usage-events", r.URL.Path) {
			return
		}
		if !assert.Equal(t, http.MethodPost, r.Method) {
			return
		}
		user, pass, ok := r.BasicAuth()
		if !assert.True(t, ok, "basic auth") {
			return
		}
		assert.Equal(t, "config-key", user)
		assert.Empty(t, pass)

		var req map[string]any
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &req), "decode request") {
			return
		}
		requests = append(requests, req)

		page, _ := req["page"].(float64)
		switch int(page) {
		case 1:
			_, _ = w.Write([]byte(`{
				"totalUsageEventsCount": 2,
				"usageEvents": [{
					"timestamp": "1778753100000",
					"model": "claude-4.6-opus-high-thinking",
					"kind": "USAGE_EVENT_KIND_USAGE_BASED",
					"tokenUsage": {
						"inputTokens": 1234,
						"outputTokens": 567,
						"cacheWriteTokens": 12,
						"cacheReadTokens": 34
					},
					"chargedCents": 15.66,
					"cursorTokenFee": 3.32,
					"userId": "152683922",
					"userEmail": "config@example.com",
					"isHeadless": false
				}]
			}`))
		case 2:
			_, _ = w.Write([]byte(`{
				"totalUsageEventsCount": 2,
				"usageEvents": [{
					"timestamp": "2026-05-14T11:05:00Z",
					"model": "gpt-5.4",
					"kind": "USAGE_EVENT_KIND_USAGE_BASED",
					"tokenUsage": {
						"inputTokens": 1,
						"outputTokens": 2,
						"cacheWriteTokens": 3,
						"cacheReadTokens": 4
					},
					"chargedCents": 1.5,
					"cursorTokenFee": 0.5,
					"userId": "152683922",
					"userEmail": "config@example.com",
					"isHeadless": true
				}]
			}`))
		default:
			// A 400 is not retried, so an unexpected request fails the
			// test at once instead of after the client's retry backoff.
			http.Error(w, fmt.Sprintf("unexpected page request: %#v", req), http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)

	origNewCursorUsageClient := newCursorUsageClient
	newCursorUsageClient = func(apiKey string) *cursorusage.Client {
		client := cursorusage.NewClientWithBaseURL(server.URL, apiKey)
		client.RequestInterval = 0
		return client
	}
	t.Cleanup(func() {
		newCursorUsageClient = origNewCursorUsageClient
	})

	cmd := newUsageCursorCommand()
	cmd.SetArgs([]string{
		"--since", "2026-05-14",
		"--until", "2026-05-14",
		"--page-size", "1",
	})
	out := captureStdout(t, func() {
		require.NoError(t, cmd.Execute(), "Execute")
	})
	assert.Contains(t, out, "Fetched 2 Cursor usage events into the archive")

	require.Len(t, requests, 2, "request count")
	for _, req := range requests {
		assert.Equal(t, "config@example.com", req["email"])
		assert.InDelta(t, float64(152683922), req["userId"], 0)
		assert.InDelta(t, float64(1), req["pageSize"], 0)
		assert.IsType(t, float64(0), req["startDate"])
		assert.IsType(t, float64(0), req["endDate"])
	}
	assert.InDelta(t, float64(1), requests[0]["page"], 0)
	assert.InDelta(t, float64(2), requests[1]["page"], 0)

	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))

	var count int
	require.NoError(t, database.Reader().QueryRow(cmd.Context(),
		"SELECT count(*) FROM cursor_usage_events",
	).Scan(&count))
	assert.Equal(t, 2, count)

	rows, err := database.Reader().Query(cmd.Context(),
		`SELECT occurred_at, model, input_tokens, output_tokens,
			cache_write_tokens, cache_read_tokens, user_email, is_headless
		FROM cursor_usage_events
		ORDER BY occurred_at ASC`,
	)
	require.NoError(t, err, "query cursor events")
	defer rows.Close()

	type storedEvent struct {
		occurredAt       string
		model            string
		inputTokens      int
		outputTokens     int
		cacheWriteTokens int
		cacheReadTokens  int
		userEmail        string
		isHeadless       int
	}
	var got []storedEvent
	for rows.Next() {
		var ev storedEvent
		require.NoError(t, rows.Scan(
			&ev.occurredAt,
			&ev.model,
			&ev.inputTokens,
			&ev.outputTokens,
			&ev.cacheWriteTokens,
			&ev.cacheReadTokens,
			&ev.userEmail,
			&ev.isHeadless,
		))
		got = append(got, ev)
	}
	require.NoError(t, rows.Err(), "iterate cursor events")
	require.Len(t, got, 2)
	assert.Equal(t, "2026-05-14T10:05:00Z", got[0].occurredAt)
	assert.Equal(t, "claude-4.6-opus-high-thinking", got[0].model)
	assert.Equal(t, 1234, got[0].inputTokens)
	assert.Equal(t, 567, got[0].outputTokens)
	assert.Equal(t, 12, got[0].cacheWriteTokens)
	assert.Equal(t, 34, got[0].cacheReadTokens)
	assert.Equal(t, "config@example.com", got[0].userEmail)
	assert.Equal(t, 0, got[0].isHeadless)
	assert.Equal(t, "2026-05-14T11:05:00Z", got[1].occurredAt)
	assert.Equal(t, 1, got[1].inputTokens)
	assert.Equal(t, 2, got[1].outputTokens)
	assert.Equal(t, 3, got[1].cacheWriteTokens)
	assert.Equal(t, 4, got[1].cacheReadTokens)
	assert.Equal(t, 1, got[1].isHeadless)
}

func cursorUsageTestDataDir(t *testing.T) string {
	t.Helper()
	dataDir := testDataDir(t)
	require.NoError(t, os.WriteFile(filepath.Join(dataDir, "config.toml"), []byte("cursor_admin_api_key = 'key'\n"), 0o600))
	return dataDir
}

func syncCursorUsage(t *testing.T, baseURL string, args ...string) error {
	t.Helper()
	original := newCursorUsageClient
	newCursorUsageClient = func(key string) *cursorusage.Client {
		c := cursorusage.NewClientWithBaseURL(baseURL, key)
		c.RequestInterval = 0
		c.DailyRequestInterval = 0
		return c
	}
	t.Cleanup(func() { newCursorUsageClient = original })
	cmd := newUsageCursorCommand()
	cmd.SetArgs(args)
	return cmd.Execute()
}

func TestCursorSyncImportsBillingWhileRebuildPending(t *testing.T) {
	t.Setenv("TZ", "UTC")
	path := filepath.Join(cursorUsageTestDataDir(t), "sessions.db")
	database := dbtest.OpenTestDBAt(t, path)
	require.NoError(t, database.Close())
	raw, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	defer raw.Close()
	_, err = raw.ExecContext(t.Context(), "PRAGMA user_version = 1048760") // Archive-only version 184.
	require.NoError(t, err)
	var rosterCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/teams/daily-usage-data" {
			rosterCalls++
			_, _ = w.Write([]byte(`{"data":[{"userId":12}],"pagination":{"hasNextPage":false}}`))
			return
		}
		_, _ = w.Write([]byte(`{"totalUsageEventsCount":1,"usageEvents":[{"timestamp":"2026-07-28T10:03:00Z","model":"model-a","tokenUsage":{"outputTokens":7}}]}`))
	}))
	defer server.Close()
	require.NoError(t, syncCursorUsage(t, server.URL, "--since", "2026-07-28", "--until", "2026-07-28"))
	assert.Zero(t, rosterCalls)
	var account, stamp string
	var tokens int
	require.NoError(t, raw.QueryRowContext(t.Context(), "SELECT output_tokens, account_user_id, account_polled_at FROM cursor_usage_events WHERE model='model-a'").Scan(&tokens, &account, &stamp))
	assert.Equal(t, 7, tokens)
	assert.Empty(t, account)
	assert.Empty(t, stamp)
}

func TestCursorSyncMatchesMembers(t *testing.T) {
	t.Setenv("TZ", "UTC")
	for _, tc := range []struct {
		name          string
		priorModel    string
		priorAccount  string
		wantAccount   string
		secondEmpty   bool
		secondFails   bool
		rosterFails   bool
		priorRetained bool
	}{
		{name: "single", priorModel: "other-team", priorAccount: "99", wantAccount: "12", secondEmpty: true, priorRetained: true},
		{name: "ambiguous", priorModel: "model-a", priorAccount: "12"},
		{name: "failed member", priorModel: "model-a", priorAccount: "99", wantAccount: "99", secondFails: true},
		{name: "failed roster", priorModel: "other-team", priorAccount: "99", rosterFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := cursorUsageTestDataDir(t)
			database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
			prior := db.CursorUsageEvent{OccurredAt: "2026-07-28T10:03:00Z", Model: tc.priorModel, OutputTokens: 7}
			require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{prior}))
			priorTime := time.Date(2026, 7, 29, 1, 0, 0, 0, time.UTC)
			require.NoError(t, database.RecordCursorAccountPoll(t.Context(), map[string][]string{tc.priorAccount: {db.CursorUsageEventDedupKey(prior)}}, priorTime, []db.CursorAccountHour{{UserID: tc.priorAccount, Start: time.Date(2026, 7, 28, 10, 0, 0, 0, time.UTC)}}))
			require.NoError(t, database.Close())
			var requests []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body map[string]any
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
					return
				}
				if r.URL.Path == "/teams/daily-usage-data" {
					if tc.rosterFails {
						http.Error(w, "forbidden", http.StatusForbidden)
						return
					}
					_, _ = w.Write([]byte(`{"data":[{"userId":12,"isActive":false},{"userId":34}],"pagination":{"hasNextPage":false}}`))
					return
				}
				assert.Equal(t, "/teams/filtered-usage-events", r.URL.Path)
				id, _ := body["userId"].(float64)
				requests = append(requests, fmt.Sprint(id))
				if id == 34 && tc.secondFails {
					http.Error(w, "failed", http.StatusBadRequest)
					return
				}
				if id == 34 && tc.secondEmpty {
					_, _ = w.Write([]byte(`{"totalUsageEventsCount":0,"usageEvents":[]}`))
					return
				}
				_, _ = w.Write([]byte(`{"totalUsageEventsCount":1,"usageEvents":[{"timestamp":"2026-07-28T10:03:00Z","model":"model-a","tokenUsage":{"outputTokens":7}}]}`))
			}))
			defer server.Close()
			var syncErr error
			stdout := captureStdout(t, func() {
				syncErr = syncCursorUsage(t, server.URL, "--since", "2026-07-28", "--until", "2026-07-28")
			})
			if tc.secondFails || tc.rosterFails {
				require.Error(t, syncErr)
				var stderr bytes.Buffer
				reportCLIError(contextualizeCLIError(nil, syncErr, false), &stderr)
				assert.Contains(t, stderr.String(), "hint: rerun the same command to finish account attribution")
				assert.Contains(t, stderr.String(), "saved the events")
				assert.Contains(t, stdout, "Fetched 1 Cursor usage events")
				if tc.rosterFails {
					assert.Contains(t, stderr.String(), "team roster")
				} else {
					assert.Contains(t, stderr.String(), "member 34")
				}
			} else {
				require.NoError(t, syncErr)
			}
			if tc.rosterFails {
				assert.Equal(t, []string{"0"}, requests)
			} else {
				assert.Equal(t, []string{"0", "12", "34"}, requests)
			}
			database = dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
			var account, stamp string
			require.NoError(t, database.Reader().QueryRow(t.Context(), `SELECT account_user_id, account_polled_at FROM cursor_usage_events WHERE model='model-a'`).Scan(&account, &stamp))
			assert.Equal(t, tc.wantAccount, account)
			if tc.secondFails {
				assert.Equal(t, "2026-07-29T01:00:00.000000Z", stamp)
			}
			if tc.rosterFails {
				var tokens int
				require.NoError(t, database.Reader().QueryRow(t.Context(), `SELECT output_tokens FROM cursor_usage_events WHERE model='model-a'`).Scan(&tokens))
				assert.Equal(t, 7, tokens)
			}
			if tc.priorRetained {
				require.NoError(t, database.Reader().QueryRow(t.Context(), `SELECT account_user_id, account_polled_at FROM cursor_usage_events WHERE model='other-team'`).Scan(&account, &stamp))
				assert.Equal(t, "99", account)
				assert.Equal(t, "2026-07-29T01:00:00.000000Z", stamp)
			}
		})
	}

	for _, tc := range []struct {
		name, team, member12, member34 string
		priorOwner                     bool
		priorConversations             bool
		want                           map[string]string
	}{
		{name: "distinct owners", team: `"a","b","c"`, member12: `"a"`, member34: `"b"`, want: map[string]string{"a": "12", "b": "34", "c": ""}},
		{name: "ambiguous member and exact member", team: `"a","b"`, member12: `""`, member34: `"b"`, priorOwner: true, want: map[string]string{"a": "99", "b": "34"}},
		{name: "stored conversations and unnamed team event", team: `""`, member12: `"b"`, priorConversations: true, want: map[string]string{"a": "99", "b": ""}},
		{name: "only one stored conversation fetched", team: `"a"`, member12: `""`, member34: `"a"`, priorConversations: true, want: map[string]string{"a": "34", "b": ""}},
		{name: "unfetched conversation member", team: `"a"`, member12: `"b"`, priorConversations: true, want: map[string]string{"a": "99", "b": ""}},
		{name: "mixed fetched IDs and ambiguous member preserves owner", team: `"","a"`, member12: `""`, priorConversations: true, want: map[string]string{"a": "99", "b": ""}},
		{name: "mixed fetched IDs with exact member", team: `"","a"`, member12: `""`, member34: `"a"`, priorConversations: true, want: map[string]string{"a": "34", "b": ""}},
		{name: "team missing ID", team: `""`, member12: `"a"`, want: map[string]string{"": "12"}},
		{name: "mixed team IDs with exact owner", team: `"","a"`, member12: `""`, member34: `"a"`, want: map[string]string{"a": "34"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := cursorUsageTestDataDir(t)
			database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
			if tc.priorOwner || tc.priorConversations {
				event := db.CursorUsageEvent{OccurredAt: "2026-07-28T10:03:00Z", Model: "a", ConversationID: "a", OutputTokens: 10}
				require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{event}))
				require.NoError(t, database.RecordCursorAccountPoll(t.Context(), map[string][]string{"99": {db.CursorUsageEventDedupKey(event) + ":a"}}, time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC), nil))
			}
			if tc.priorConversations {
				other := db.CursorUsageEvent{OccurredAt: "2026-07-28T10:03:00Z", Model: "a", ConversationID: "b", OutputTokens: 10}
				require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{other}))
			}
			require.NoError(t, database.Close())
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/teams/daily-usage-data" {
					_, _ = w.Write([]byte(`{"data":[{"userId":12,"isActive":false},{"userId":34}],"pagination":{"hasNextPage":false}}`))
					return
				}
				assert.Equal(t, "/teams/filtered-usage-events", r.URL.Path)
				var body map[string]any
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
					return
				}
				id, _ := body["userId"].(float64)
				ids := map[float64]string{0: tc.team, 12: tc.member12, 34: tc.member34}[id]
				var conversations []string
				if ids != "" && !assert.NoError(t, json.Unmarshal([]byte("["+ids+"]"), &conversations)) {
					return
				}
				var events []string
				for _, conversation := range conversations {
					events = append(events, fmt.Sprintf(`{"timestamp":"2026-07-28T10:03:00Z","model":"a","conversationId":%q,"tokenUsage":{"outputTokens":10}}`, conversation))
				}
				_, _ = fmt.Fprintf(w, `{"totalUsageEventsCount":%d,"usageEvents":[%s]}`, len(events), strings.Join(events, ","))
			}))
			t.Cleanup(server.Close)
			require.NoError(t, syncCursorUsage(t, server.URL, "--since", "2026-07-28", "--until", "2026-07-28"))
			database = dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
			for conversation, want := range tc.want {
				var account string
				require.NoError(t, database.Reader().QueryRow(t.Context(), `SELECT account_user_id FROM cursor_usage_events WHERE conversation_id=?`, conversation).Scan(&account))
				assert.Equal(t, want, account, conversation)
			}
		})
	}
}

func TestCursorSyncRetryPreservesWindowAndCutoff(t *testing.T) {
	t.Setenv("TZ", "UTC")
	path := filepath.Join(cursorUsageTestDataDir(t), "sessions.db")
	now := time.Date(2026, 11, 30, 21, 58, 0, 0, time.UTC)
	originalNow := cursorUsageNow
	cursorUsageNow = func() time.Time { return now }
	t.Cleanup(func() { cursorUsageNow = originalNow })
	refused := true
	laterEventExists := false
	var starts []int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/teams/daily-usage-data" {
			if refused {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"userId":12}],"pagination":{"hasNextPage":false}}`))
			return
		}
		var request struct {
			Start  int64 `json:"startDate"`
			End    int64 `json:"endDate"`
			UserID int64 `json:"userId"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
			return
		}
		if request.UserID == 0 {
			starts = append(starts, request.Start)
		}
		var events []map[string]any
		for _, date := range []string{"2026-10-31T10:00:00Z", "2026-11-30T10:00:00Z", "2026-11-30T22:03:00Z"} {
			if date == "2026-11-30T22:03:00Z" && !laterEventExists {
				continue
			}
			at, err := time.Parse(time.RFC3339, date)
			if !assert.NoError(t, err) {
				return
			}
			if at.UnixMilli() >= request.Start && at.UnixMilli() <= request.End {
				events = append(events, map[string]any{"timestamp": date, "model": "model-a"})
			}
		}
		payload, err := json.Marshal(map[string]any{"totalUsageEventsCount": len(events), "usageEvents": events})
		if assert.NoError(t, err) {
			_, _ = w.Write(payload)
		}
	}))
	t.Cleanup(server.Close)

	require.Error(t, syncCursorUsage(t, server.URL))
	now = time.Date(2026, 11, 30, 23, 58, 0, 0, time.UTC)
	laterEventExists = true
	require.Error(t, syncCursorUsage(t, server.URL))
	now = time.Date(2026, 11, 30, 22, 2, 0, 0, time.UTC)
	refused = false
	err := syncCursorUsage(t, server.URL)
	require.ErrorContains(t, err, "waiting for the clock to reach the last sync time")
	now = time.Date(2026, 12, 1, 0, 2, 0, 0, time.UTC)
	require.NoError(t, syncCursorUsage(t, server.URL))
	database := dbtest.OpenTestDBAt(t, path)
	var count int
	require.NoError(t, database.Reader().QueryRow(t.Context(), "SELECT COUNT(*) FROM cursor_usage_events WHERE account_user_id = '12'").Scan(&count))
	assert.Equal(t, 3, count)
	require.NoError(t, database.Close())
	require.NoError(t, syncCursorUsage(t, server.URL))
	require.Len(t, starts, 5)
	assert.Equal(t, starts[0], starts[1])
	assert.Equal(t, starts[0], starts[2])
	assert.Equal(t, starts[0], starts[3])
	assert.Equal(t, starts[0]+int64(24*time.Hour/time.Millisecond), starts[4])
}

func TestCursorSyncDoesNotCoverIncompleteHours(t *testing.T) {
	for _, tc := range []struct {
		name, tz, since, until, events string
		want                           map[string]string
	}{
		{"partial boundaries", "Asia/Kathmandu", "2026-07-28", "2026-07-28", `[{"timestamp":"2026-07-27T18:20:00Z","model":"first-partial"},{"timestamp":"2026-07-27T19:00:00Z","model":"first-full"},{"timestamp":"2026-07-28T17:59:00Z","model":"last-full"},{"timestamp":"2026-07-28T18:05:00Z","model":"last-partial"}]`, map[string]string{"first-partial": "", "first-full": "12", "last-full": "12", "last-partial": ""}},
		{"open hour", "UTC", "", "", "", map[string]string{"closed": "12", "open": ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := cursorUsageTestDataDir(t)
			t.Setenv("TZ", tc.tz)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/teams/daily-usage-data" {
					_, _ = w.Write([]byte(`{"data":[{"userId":12}],"pagination":{"hasNextPage":false}}`))
					return
				}
				if tc.name == "open hour" && tc.events == "" {
					// The sync captures its closed-hour boundary before this request.
					now := time.Now().UTC()
					tc.events = fmt.Sprintf(`[{"timestamp":%q,"model":"closed"},{"timestamp":%q,"model":"open"}]`, now.Add(-24*time.Hour).Truncate(time.Hour).Format(time.RFC3339), now.Format(time.RFC3339))
				}
				_, _ = fmt.Fprintf(w, `{"totalUsageEventsCount":%d,"usageEvents":%s}`, len(tc.want), tc.events)
			}))
			defer server.Close()
			if tc.name == "open hour" {
				now := time.Now().UTC()
				current := now.Truncate(time.Hour)
				tc.since = current.Add(-48 * time.Hour).Format("2006-01-02")
				tc.until = current.Add(48 * time.Hour).Format("2006-01-02")
			}
			require.NoError(t, syncCursorUsage(t, server.URL, "--since", tc.since, "--until", tc.until))
			database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
			for model, want := range tc.want {
				var account, stamp string
				require.NoError(t, database.Reader().QueryRow(t.Context(), `SELECT account_user_id, account_polled_at FROM cursor_usage_events WHERE model=?`, model).Scan(&account, &stamp))
				assert.Equal(t, want, account, model)
				assert.Equal(t, want != "", stamp != "", model)
			}
		})
	}
}

func TestResolveCursorUsageWindowUntilOnlyUsesDefaultLookback(t *testing.T) {
	loc := time.UTC

	start, end, err := resolveCursorUsageWindow(UsageCursorConfig{
		Until: "2026-05-31",
	}, loc)

	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC), start)
	assert.Equal(t,
		time.Date(2026, 5, 31, 23, 59, 59, int(999*time.Millisecond), time.UTC),
		end,
	)
}

func TestResolveCursorUsageWindowRejectsInvertedRange(t *testing.T) {
	_, _, err := resolveCursorUsageWindow(UsageCursorConfig{
		Since: "2026-06-01",
		Until: "2026-05-31",
	}, time.UTC)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "after until")
}

func TestNewUsageCursorCommandExplicitMemberFilterDoesNotReuseConfigSibling(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantEmail any
		wantUser  any
	}{
		{
			name:      "explicit email replaces both configured filters",
			args:      []string{"--email", "other@example.com"},
			wantEmail: "other@example.com",
			wantUser:  nil,
		},
		{
			name:      "explicit empty email clears both configured filters",
			args:      []string{"--email="},
			wantEmail: nil,
			wantUser:  nil,
		},
		{
			name:      "explicit user id replaces both configured filters",
			args:      []string{"--user-id", "987654321"},
			wantEmail: nil,
			wantUser:  float64(987654321),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			t.Setenv("AGENTSVIEW_DATA_DIR", dataDir)
			require.NoError(t, os.WriteFile(
				filepath.Join(dataDir, "config.toml"),
				[]byte(
					"cursor_admin_api_key = 'config-key'\n"+
						"cursor_admin_email = 'config@example.com'\n"+
						"cursor_admin_user_id = '152683922'\n",
				),
				0o600,
			), "write config")

			var request map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &request),
					"decode request") {
					return
				}
				_, _ = w.Write([]byte(`{
					"totalUsageEventsCount": 0,
					"usageEvents": []
				}`))
			}))
			t.Cleanup(server.Close)

			origNewCursorUsageClient := newCursorUsageClient
			newCursorUsageClient = func(apiKey string) *cursorusage.Client {
				client := cursorusage.NewClientWithBaseURL(server.URL, apiKey)
				client.RequestInterval = 0
				return client
			}
			t.Cleanup(func() {
				newCursorUsageClient = origNewCursorUsageClient
			})

			args := []string{
				"--since", "2026-05-14",
				"--until", "2026-05-14",
			}
			args = append(args, tc.args...)

			cmd := newUsageCursorCommand()
			cmd.SetArgs(args)
			require.NoError(t, cmd.Execute(), "Execute")

			require.NotNil(t, request, "request")
			assert.Equal(t, tc.wantEmail, request["email"])
			assert.Equal(t, tc.wantUser, request["userId"])
		})
	}
}

// sampleDailyUsageJSON is a full usage summary body with a single day and
// non-zero totals, shared by the HTTP and daemon usage tests.
const sampleDailyUsageJSON = `{
	"schema_version": 6,
	"from": "2026-06-01",
	"to": "2026-06-02",
	"pricing": {
		"source": "embedded",
		"table_version": "test",
		"latest_row_updated_at": null,
		"custom_override_count": 0,
		"effective_row_count": 1,
		"digest": "test-digest",
		"cost_source": "reported",
		"fallback": {"used": false, "models": []},
		"models": {
			"gpt-5.1": {
				"cost_source": "reported",
				"resolutions": [{
					"priced_model": "gpt-5.1",
					"matched_pattern": "gpt-5.1",
					"input_cost_per_mtok": {"microdollars": 1000000},
					"output_cost_per_mtok": {"microdollars": 2000000},
					"cache_write_cost_per_mtok": {"microdollars": 3000000},
					"cache_read_cost_per_mtok": {"microdollars": 4000000},
					"cost_source": "reported"
				}]
			}
		}
	},
	"projects": {
		"pl1:fixture": {
			"display_label": "proj",
			"resolution": "unknown"
		}
	},
	"totals": {
		"inputTokens": 10,
		"outputTokens": 20,
		"totalCost": {"microdollars": 420000}
	},
	"daily": [{
		"date": "2026-06-01",
		"inputTokens": 10,
		"outputTokens": 20,
		"totalCost": {"microdollars": 420000},
		"modelsUsed": ["gpt-5.1"]
	}],
	"sessionCounts": {
		"total": 1,
		"byProject": {"proj": 1},
		"byAgent": {"codex": 1}
	}
}`

// emptyDailyUsageJSON is an empty usage summary used when the test only
// inspects the outbound request.
const emptyDailyUsageJSON = `{"totals":{},"daily":[]}`

// totalCostOnlyUsageJSON carries a non-zero total cost but no daily rows.
const totalCostOnlyUsageJSON = `{"totals":{"totalCost":{"microdollars":420000}},"daily":[]}`

// newAgentDataDir creates a temp data dir and points AGENTSVIEW_DATA_DIR at it.
func newAgentDataDir(t *testing.T) string {
	t.Helper()
	dir := testDataDir(t)
	return dir
}

// sessionsDBPath returns the canonical sessions.db path under dataDir.
func sessionsDBPath(dataDir string) string {
	return filepath.Join(dataDir, "sessions.db")
}

// assertNoLocalSessionsDB fails if a local sessions.db was created, which would
// mean a remote/daemon path unexpectedly opened a local database.
func assertNoLocalSessionsDB(t *testing.T, dataDir string) {
	t.Helper()
	assert.NoFileExists(t, sessionsDBPath(dataDir))
}

// writeJSONResponse writes body as a JSON HTTP response.
func writeJSONResponse(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}

// zeroTotalsCopilotUsageJSON is a daily-usage summary with sessions present
// but zero token/cost totals — the "no token data" case.
const zeroTotalsCopilotUsageJSON = `{
  "daily": [],
  "totals": {"inputTokens":0,"outputTokens":0,"cacheCreationTokens":0,"cacheReadTokens":0,"totalCost":{"microdollars":0}},
  "sessionCounts": {"total":2,"byProject":{},"byAgent":{"copilot":2}}
}`

func TestRunUsageDailyHintsNoTokenDataForCopilot(t *testing.T) {
	dataDir := newAgentDataDir(t)
	ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeUsageStreamResponse(t, w, r, zeroTotalsCopilotUsageJSON)
	})
	registerSyncRouteTestRuntime(t, dataDir, ts.URL)

	stderr := captureStderr(t, func() {
		runUsageDaily(t.Context(), UsageDailyConfig{Agent: "copilot", Timezone: "UTC"})
	})

	assert.Contains(t, stderr, "Copilot")
	assert.Contains(t, stderr, "do not include token or cost data")
}

func TestRunUsageDailyNoHintWithoutAgentFilter(t *testing.T) {
	dataDir := newAgentDataDir(t)
	ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeUsageStreamResponse(t, w, r, zeroTotalsCopilotUsageJSON)
	})
	registerSyncRouteTestRuntime(t, dataDir, ts.URL)

	stderr := captureStderr(t, func() {
		runUsageDaily(t.Context(), UsageDailyConfig{Timezone: "UTC"})
	})

	assert.NotContains(t, stderr, "token")
}

func TestRunUsageDailyNoHintWhenDataPresent(t *testing.T) {
	dataDir := newAgentDataDir(t)
	ts := sessionUsageRuntimeServer(t, func(w http.ResponseWriter, r *http.Request) {
		writeUsageStreamResponse(t, w, r, sampleDailyUsageJSON)
	})
	registerSyncRouteTestRuntime(t, dataDir, ts.URL)

	stderr := captureStderr(t, func() {
		runUsageDaily(t.Context(), UsageDailyConfig{Agent: "codex", Timezone: "UTC"})
	})

	assert.NotContains(t, stderr, "token-usage")
}

func TestNoTokenDataNote(t *testing.T) {
	parsertest.StubAgentDefs(t,
		parser.AgentDef{
			Type:        parser.AgentType("no-token-agent"),
			DisplayName: "No Token Agent",
			Usage: parser.UsageCapabilities{
				NoPerMessageTokenData: true,
			},
		},
		parser.AgentDef{
			Type:        parser.AgentType("credit-note-agent"),
			DisplayName: "Credit Note Agent",
			Usage: parser.UsageCapabilities{
				NoPerMessageTokenData: true,
				AICreditsDenominated:  true,
			},
		},
	)

	zero := db.UsageTotals{}
	withData := db.UsageTotals{OutputTokens: 5}
	copilotNote := "note: these GitHub Copilot records do not include token " +
		"or cost data that agentsview can total."
	genericNote := "note: matching sessions do not record per-message token usage."
	cases := []struct {
		name   string
		agent  string
		totals db.UsageTotals
		want   string
	}{
		{"no agent filter", "", zero, ""},
		{"non-copilot agent with zero totals", "codex", zero, ""},
		{"copilot with token data", "copilot", withData, ""},
		{"copilot with zero totals", "copilot", zero, copilotNote},
		{"vscode-copilot with zero totals", "vscode-copilot", zero, copilotNote},
		{"all-copilot CSV filter", "copilot,vscode-copilot", zero, copilotNote},
		{"non-copilot no-token agent", "no-token-agent", zero, genericNote},
		{"non-copilot ai-credit agent", "credit-note-agent", zero, genericNote},
		{"mixed CSV filter", "copilot,claude", zero, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want,
				noTokenDataNote(tc.agent, tc.totals))
		})
	}
}

func TestCursorSyncAllSkipsEmptyRosterWindows(t *testing.T) {
	type rosterRange struct {
		Start int64 `json:"startDate"`
		End   int64 `json:"endDate"`
	}
	for _, tc := range []struct {
		name   string
		events string
		total  int
		want   []rosterRange
	}{
		{name: "empty", events: `[]`},
		{name: "sparse", total: 2, events: `[{"timestamp":"2000-01-02T10:00:00Z","model":"a"},{"timestamp":"2020-01-02T10:00:00Z","model":"b"}]`, want: []rosterRange{
			{Start: 946080000000, End: 948672000000},
			{Start: 1575936000000, End: 1578528000000},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cursorUsageTestDataDir(t)
			var rosterCalls []rosterRange
			var memberCalls []rosterRange
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/teams/daily-usage-data" {
					var window rosterRange
					if !assert.NoError(t, json.UnmarshalRead(r.Body, &window)) {
						return
					}
					rosterCalls = append(rosterCalls, window)
					_, _ = w.Write([]byte(`{"data":[{"userId":12}],"pagination":{"hasNextPage":false}}`))
					return
				}
				var body struct {
					Start  int64 `json:"startDate"`
					End    int64 `json:"endDate"`
					UserID int64 `json:"userId"`
				}
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
					return
				}
				if body.UserID != 0 {
					memberCalls = append(memberCalls, rosterRange{Start: body.Start, End: body.End + 1})
					_, _ = w.Write([]byte(`{"totalUsageEventsCount":0,"usageEvents":[]}`))
					return
				}
				_, _ = fmt.Fprintf(w, `{"totalUsageEventsCount":%d,"usageEvents":%s}`, tc.total, tc.events)
			}))
			defer server.Close()
			require.NoError(t, syncCursorUsage(t, server.URL, "--all"))
			assert.Equal(t, tc.want, rosterCalls)
			assert.Equal(t, tc.want, memberCalls)
		})
	}
}

func TestCursorSyncRefreshesPriorAccountHours(t *testing.T) {
	t.Setenv("TZ", "UTC")
	dataDir := cursorUsageTestDataDir(t)
	syncNumber := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
			return
		}
		if r.URL.Path == "/teams/daily-usage-data" {
			_, _ = w.Write([]byte(`{"data":[{"userId":12}],"pagination":{"hasNextPage":false}}`))
			return
		}
		if _, filtered := body["userId"]; !filtered {
			syncNumber++
		}
		_, filtered := body["userId"]
		if syncNumber == 1 || filtered {
			_, _ = w.Write([]byte(`{"totalUsageEventsCount":1,"usageEvents":[{"timestamp":"2026-07-28T00:00:00.123Z","model":"a","tokenUsage":{"outputTokens":7}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"totalUsageEventsCount":0,"usageEvents":[]}`))
	})
	// Use distinct virtual poll times so the refresh check does not depend on clock precision.
	for _, second := range []int{0, 1} {
		synctest.Test(t, func(t *testing.T) {
			time.Sleep(time.Until(time.Date(2026, 8, 1, 0, 0, second, 0, time.UTC)))
			server := httptest.NewServer(handler)
			defer server.Close()
			require.NoError(t, syncCursorUsage(t, server.URL, "--since", "2026-07-28", "--until", "2026-07-28"))
		})
	}
	database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
	var account, stamp, pollStamp string
	require.NoError(t, database.Reader().QueryRow(t.Context(), `SELECT account_user_id, account_polled_at FROM cursor_usage_events WHERE model='a'`).Scan(&account, &stamp))
	assert.Equal(t, "12", account)
	require.NoError(t, database.Reader().QueryRow(t.Context(), `SELECT polled_at FROM cursor_account_polls WHERE account_user_id='12' AND hour_start=1785196800`).Scan(&pollStamp))
	assert.Greater(t, pollStamp, stamp)
}

func TestCursorSyncDefersMemberEventsUntilTeamPoll(t *testing.T) {
	t.Setenv("TZ", "UTC")
	synctest.Test(t, func(t *testing.T) {
		// Move the virtual clock past the usage fixtures, then keep both polls in one tick.
		time.Sleep(time.Until(time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)))
		dataDir := cursorUsageTestDataDir(t)
		const first = `{"timestamp":"2026-07-28T10:03:00Z","model":"a","tokenUsage":{"outputTokens":7}}`
		const late = `{"timestamp":"2026-07-28T10:04:00Z","model":"b","tokenUsage":{"outputTokens":5}}`
		database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
		require.NoError(t, database.InsertCursorUsageEvents(t.Context(), []db.CursorUsageEvent{{OccurredAt: "2026-07-28T10:04:00Z", Model: "b", OutputTokens: 5}}))
		require.NoError(t, database.Close())
		var rosterAt time.Time
		syncNumber := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
				return
			}
			if r.URL.Path == "/teams/daily-usage-data" {
				if syncNumber == 1 {
					rosterAt = time.Now().UTC()
				}
				_, _ = w.Write([]byte(`{"data":[{"userId":12}],"pagination":{"hasNextPage":false}}`))
				return
			}
			if _, filtered := body["userId"]; !filtered {
				syncNumber++
				if syncNumber == 1 {
					_, _ = fmt.Fprintf(w, `{"totalUsageEventsCount":1,"usageEvents":[%s]}`, first)
					return
				}
			}
			_, _ = fmt.Fprintf(w, `{"totalUsageEventsCount":2,"usageEvents":[%s,%s]}`, first, late)
		}))
		defer server.Close()
		require.NoError(t, syncCursorUsage(t, server.URL, "--since", "2026-07-28", "--until", "2026-07-28"))
		database = dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
		var count int
		var account, stamp string
		require.NoError(t, database.Reader().QueryRow(t.Context(), `SELECT count(*) FROM cursor_usage_events`).Scan(&count))
		assert.Equal(t, 2, count)
		require.NoError(t, database.Reader().QueryRow(t.Context(), `SELECT account_user_id, account_polled_at FROM cursor_usage_events WHERE model='a'`).Scan(&account, &stamp))
		assert.Equal(t, "12", account)
		polledAt, err := time.Parse(time.RFC3339Nano, stamp)
		require.NoError(t, err)
		// Ordered calls can share a timestamp on clocks with coarse resolution.
		assert.False(t, polledAt.After(rosterAt))
		require.NoError(t, database.Reader().QueryRow(t.Context(), `SELECT account_user_id, account_polled_at FROM cursor_usage_events WHERE model='b'`).Scan(&account, &stamp))
		assert.Empty(t, account)
		assert.Empty(t, stamp)
		require.NoError(t, database.Close())
		require.NoError(t, syncCursorUsage(t, server.URL, "--since", "2026-07-28", "--until", "2026-07-28"))
		database = dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
		require.NoError(t, database.Reader().QueryRow(t.Context(), `SELECT account_user_id FROM cursor_usage_events WHERE model='b'`).Scan(&account))
		assert.Equal(t, "12", account)
	})
}

func TestCursorSyncUnresolvedMemberPreservesExport(t *testing.T) {
	t.Setenv("TZ", "UTC")
	for _, tc := range []struct {
		name         string
		team, member []string
		storedB      bool
	}{
		{name: "named team and unnamed member", team: []string{"a"}, member: []string{""}, storedB: true},
		{name: "unnamed team and named member", team: []string{""}, member: []string{"a"}, storedB: true},
		{name: "mixed team and unnamed member", team: []string{"", "a"}, member: []string{""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := cursorUsageTestDataDir(t)
			database := dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
			a := db.CursorUsageEvent{OccurredAt: "2026-07-28T10:03:00Z", Model: "a", ConversationID: "a", OutputTokens: 10}
			rows := []db.CursorUsageEvent{a}
			if tc.storedB {
				b := a
				b.ConversationID = "b"
				rows = append(rows, b)
			}
			require.NoError(t, database.InsertCursorUsageEvents(t.Context(), rows))
			hour := time.Date(2026, 7, 28, 10, 0, 0, 0, time.UTC)
			require.NoError(t, database.RecordCursorAccountPoll(t.Context(), map[string][]string{"12": {db.CursorUsageEventDedupKey(a) + ":a"}}, time.Date(2026, 7, 29, 0, 0, 0, 0, time.UTC), []db.CursorAccountHour{{UserID: "12", Start: hour}}))
			require.NoError(t, database.Close())
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/teams/daily-usage-data" {
					_, _ = w.Write([]byte(`{"data":[{"userId":12}],"pagination":{"hasNextPage":false}}`))
					return
				}
				var body map[string]any
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
					return
				}
				conversations := tc.team
				if _, filtered := body["userId"]; filtered {
					conversations = tc.member
				}
				var events []string
				for _, conversation := range conversations {
					events = append(events, fmt.Sprintf(`{"timestamp":"2026-07-28T10:03:00Z","model":"a","conversationId":%q,"tokenUsage":{"outputTokens":10}}`, conversation))
				}
				events = append(events, `{"timestamp":"2026-07-28T10:04:00Z","model":"c","conversationId":"c","tokenUsage":{"outputTokens":7}}`)
				_, _ = fmt.Fprintf(w, `{"totalUsageEventsCount":%d,"usageEvents":[%s]}`, len(events), strings.Join(events, ","))
			}))
			t.Cleanup(server.Close)
			require.NoError(t, syncCursorUsage(t, server.URL, "--since", "2026-07-28", "--until", "2026-07-28"))
			database = dbtest.OpenTestDBAt(t, filepath.Join(dataDir, "sessions.db"))
			day, err := database.ExportReportingDay(t.Context(), db.ReportingExportOptions{Date: hour.Truncate(24 * time.Hour), Now: hour.Add(48 * time.Hour), SchemaVersion: 6, ByMachine: true})
			require.NoError(t, err)
			assert.EqualValues(t, 17, day.Hours[10].Machines["cursor-account:12"].Usage.Totals.OutputTokens)
			if tc.storedB {
				var owner string
				require.NoError(t, database.Reader().QueryRow(t.Context(), `SELECT account_user_id FROM cursor_usage_events WHERE conversation_id='b'`).Scan(&owner))
				assert.Empty(t, owner)
			}
		})
	}
}

// Hosted read-only usage prices from the archive and the bundled fallback
// without refreshing the catalog. The catalog transport serves a synthetic
// catalog and counts attempts, so the check does not depend on the live
// network, and an unchanged rate proves nothing replaced the stored pricing.
func TestHostedReadOnlyUsagePricing(t *testing.T) {
	// A stored row must win over a bundled model with no competing GenAI rate.
	// If a catalog snapshot update drops a fixture model, fail here by name.
	fallback := db.FallbackRateMap()
	for _, model := range []string{"ai21.j2-mid-v1", "openrouter/owl-alpha"} {
		require.Contains(t, fallback, model, "bundled pricing fixture model is gone")
	}
	require.NotEqualValues(t, 42000000, fallback["openrouter/owl-alpha"].InputPerMTok.Microdollars)
	for _, stored := range []bool{false, true} {
		t.Run(fmt.Sprintf("stored-%t", stored), func(t *testing.T) {
			refreshes := make(chan *http.Request, 16)
			withPricingCatalogTransport(t, pricingCatalogTransport{requests: refreshes})
			path := filepath.Join(t.TempDir(), "sessions.db")
			w := dbtest.OpenTestDBAt(t, path)
			at := "2026-07-03T12:00:00Z"
			require.NoError(t, w.UpsertSession(t.Context(), db.Session{ID: "fixture", Project: "pricing", Machine: "local", Agent: "codex", StartedAt: &at}))
			ordinal := 1
			require.NoError(t, w.ReplaceSessionUsageEvents(t.Context(), "fixture", []db.UsageEvent{{MessageOrdinal: &ordinal, Source: "codex", Model: "fixture-alias", InputTokens: 1000000, OccurredAt: at, DedupKey: "fixture"}}))
			target := "ai21.j2-mid-v1"
			if stored {
				target = "openrouter/owl-alpha"
				require.NoError(t, w.UpsertModelPricing([]db.ModelPricing{{ModelPattern: target, InputPerMTok: money.MustParseDollars("42")}}))
			}
			require.NoError(t, w.Close())
			cfg := config.Config{DBPath: path, DataDir: filepath.Dir(path), RawSync: config.RawSyncConfig{Hosted: true}, CustomModelPricing: map[string]config.CustomModelRate{"fixture-alias": {PriceAs: target}}}
			d, lock, err := openServeDBWith(t.Context(), cfg, nil)
			require.NoError(t, err)
			require.Nil(t, lock)
			filter := db.UsageFilter{From: "2026-07-03", To: "2026-07-03", Timezone: "UTC"}
			direct, err := d.GetDailyUsage(t.Context(), filter)
			require.NoError(t, err)
			if stored {
				assert.EqualValues(t, 42000000, direct.Totals.TotalCost.Microdollars)
			} else {
				assert.Positive(t, direct.Totals.TotalCost.Microdollars)
			}
			backend := localArchiveQueryBackend{cfg: cfg, database: d, skipFreshData: true}
			var viaBackend dailyUsageReport
			stderr := captureStderr(t, func() {
				viaBackend, err = backend.DailyUsage(t.Context(), dailyUsageQuery{NoDefaultRange: true, Filter: filter})
			})
			require.NoError(t, err)
			assert.Empty(t, refreshes, "hosted usage must not refresh the pricing catalog")
			assert.NotContains(t, stderr, "pricing refresh failed")
			assert.Equal(t, direct.Totals.TotalCost, viaBackend.Totals.TotalCost, "the effective rate is unchanged")
			require.NoError(t, d.Close())
		})
	}
}
