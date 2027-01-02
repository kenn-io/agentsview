package service_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/dbtest"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/service"
	"go.kenn.io/agentsview/internal/servicehttp"
)

type usageCatalogStore struct {
	archivedb.Store
	labelReads, catalogReads int
}

func (s *usageCatalogStore) GetActiveProjectLabels(ctx context.Context) ([]string, error) {
	s.labelReads++
	return s.Store.GetActiveProjectLabels(ctx)
}

func (s *usageCatalogStore) BuildProjectIdentityMap(ctx context.Context, labels []string) (map[string]export.ProjectMapEntry, error) {
	s.catalogReads++
	return s.Store.BuildProjectIdentityMap(ctx, labels)
}

func TestResolveUsageProjectKeysSharesCatalog(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	dbtest.SeedSession(t, d, "included", "project-a")
	dbtest.SeedSession(t, d, "excluded", "project-b")
	catalog, err := d.BuildProjectIdentityMap(t.Context(), []string{"project-a", "project-b"})
	require.NoError(t, err)
	store := &usageCatalogStore{Store: d}
	resolved, err := service.ResolveUsageProjectKeys(t.Context(), store, service.UsageRequest{
		ProjectKey: catalog["project-a"].ProjectKey, ExcludeProjectKey: catalog["project-b"].ProjectKey,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"project-a"}, resolved.ProjectLabels)
	assert.Equal(t, []string{"project-b"}, resolved.ExcludeProjectLabels)
	assert.Equal(t, 1, store.labelReads)
	assert.Equal(t, 1, store.catalogReads)
	resolved, err = service.ResolveUsageProjectKeys(t.Context(), store, service.UsageRequest{
		Project: "unrelated-page-filter", ProjectKey: catalog["project-a"].ProjectKey,
	})
	require.NoError(t, err)
	assert.Empty(t, resolved.Project)
	assert.Equal(t, []string{"project-a"}, resolved.ProjectLabels)
	assert.Equal(t, []string{"project-a"}, resolved.ExcludeProjectLabels)
	resolved, err = service.ResolveUsageProjectKeys(t.Context(), store, service.UsageRequest{
		Project: "project-b,project-a", ProjectKey: catalog["project-a"].ProjectKey,
	})
	require.NoError(t, err)
	assert.Empty(t, resolved.Project)
	assert.Equal(t, []string{"project-a"}, resolved.ProjectLabels)
	assert.Empty(t, resolved.ExcludeProjectLabels)
	for _, keys := range []string{"", " ", ",", " ,  ", "unknown-key"} {
		for _, exclude := range []bool{false, true} {
			req := service.UsageRequest{ProjectKey: keys}
			if exclude {
				req = service.UsageRequest{ExcludeProjectKey: keys}
			}
			resolved, err := service.ResolveUsageProjectKeys(t.Context(), store, req)
			if keys == "unknown-key" || (!exclude && keys != "") {
				var inputErr *service.UsageInputError
				require.ErrorAs(t, err, &inputErr)
				assert.Equal(t, service.UsageErrorCodeUnknownProjectKey, inputErr.Code)
				continue
			}
			require.NoError(t, err)
			assert.Empty(t, resolved.ProjectLabels)
			assert.Empty(t, resolved.ExcludeProjectLabels)
		}
	}
}

func seedPairwiseUsageFixture(t *testing.T, d *archivedb.DB) {
	t.Helper()

	type usageSeed struct {
		id      string
		project string
		started string
		model   string
		input   int
		output  int
		create  int
		read    int
	}

	seeds := []usageSeed{
		{
			id:      "usage-alpha-sonnet",
			project: "alpha",
			started: "2024-06-01T09:00:00Z",
			model:   "claude-sonnet-4-20250514",
			input:   100,
			output:  50,
			create:  10,
			read:    20,
		},
		{
			id:      "usage-beta-gpt",
			project: "beta",
			started: "2024-06-01T10:00:00Z",
			model:   "gpt-4o",
			input:   30,
			output:  15,
			create:  0,
			read:    5,
		},
		{
			id:      "usage-beta-sonnet",
			project: "beta",
			started: "2024-06-01T11:00:00Z",
			model:   "claude-sonnet-4-20250514",
			input:   70,
			output:  35,
			create:  0,
			read:    0,
		},
	}

	for _, seed := range seeds {
		started := seed.started
		dbtest.SeedSessionWithMessages(
			t,
			d,
			seed.id,
			seed.project,
			[]db.Message{
				dbtest.UserMsg(seed.id, 0, "compare usage"),
				assistantUsageMsg(seed.id, 1, seed),
			},
			dbtest.WithMessageCounts(2, 1),
			func(s *db.Session) {
				s.Agent = "claude"
				s.StartedAt = &started
				s.EndedAt = &started
			},
		)
	}
}

func seedCollidingBranchProjectFixture(t *testing.T, d *archivedb.DB) {
	t.Helper()

	seeds := []struct {
		id      string
		project string
		input   int
	}{
		{id: "usage-private-first", project: "/Users/example/one/private/repo", input: 10},
		{id: "usage-private-second", project: "/Users/example/two/private/repo", input: 20},
	}
	for i, seed := range seeds {
		started := fmt.Sprintf("2024-06-01T1%d:00:00Z", i)
		assistant := dbtest.AsstMsg(seed.id, 1, "done")
		assistant.Timestamp = started
		assistant.Model = "test-model"
		assistant.TokenUsage = fmt.Appendf(nil, `{"input_tokens":%d}`, seed.input)
		dbtest.SeedSessionWithMessages(
			t,
			d,
			seed.id,
			seed.project,
			[]db.Message{
				dbtest.UserMsg(seed.id, 0, "compare branch usage"),
				assistant,
			},
			dbtest.WithMessageCounts(2, 1),
			func(s *db.Session) {
				s.Agent = "claude"
				s.GitBranch = "main"
				s.StartedAt = &started
				s.EndedAt = &started
			},
		)
	}
}

func seedCommaProjectUsageFixture(t *testing.T, d *archivedb.DB) {
	t.Helper()
	started := "2024-06-01T09:00:00Z"
	for _, seed := range []struct {
		id      string
		project string
		input   int
	}{
		{id: "usage-comma", project: "team,core", input: 100},
		{id: "usage-other", project: "other", input: 25},
	} {
		msg := dbtest.AsstMsg(seed.id, 1, "done")
		msg.Timestamp = started
		msg.Model = "test-model"
		msg.TokenUsage = fmt.Appendf(nil,
			`{"input_tokens":%d}`, seed.input)
		dbtest.SeedSessionWithMessages(
			t,
			d,
			seed.id,
			seed.project,
			[]db.Message{
				dbtest.UserMsg(seed.id, 0, "compare usage"),
				msg,
			},
			dbtest.WithMessageCounts(2, 1),
			func(s *db.Session) {
				s.Agent = "claude"
				s.StartedAt = &started
				s.EndedAt = &started
			},
		)
	}
}

func assistantUsageMsg(
	sessionID string, ordinal int, seed struct {
		id      string
		project string
		started string
		model   string
		input   int
		output  int
		create  int
		read    int
	},
) db.Message {
	msg := dbtest.AsstMsg(sessionID, ordinal, "done")
	msg.Timestamp = seed.started
	msg.Model = seed.model
	msg.TokenUsage = fmt.Appendf(nil,
		`{"input_tokens":%d,"output_tokens":%d,"cache_creation_input_tokens":%d,"cache_read_input_tokens":%d}`,
		seed.input,
		seed.output,
		seed.create,
		seed.read,
	)
	return msg
}

func TestBuildUsageFilter_DefaultDatesInReportTimezone(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// The clock starts at midnight UTC on January 1, 2000.
		time.Sleep(20 * time.Hour)
		f, err := service.BuildUsageFilter(service.UsageRequest{Timezone: "Asia/Tokyo"}, service.ModelGroups{})
		require.NoError(t, err)
		assert.Equal(t, "2000-01-02", f.To)
		assert.Equal(t, "1999-12-04", f.From)
	})
}

func TestBuildUsageFilter_ValidMapping(t *testing.T) {
	t.Parallel()
	f, err := service.BuildUsageFilter(service.UsageRequest{
		From:         "2024-06-01",
		To:           "2024-06-15",
		Project:      "proj",
		Agent:        "claude",
		Model:        "group",
		ExcludeModel: "group",
		GitBranch:    "proj\x1fmain",
		// IncludeOneShot/IncludeAutomated default false -> exclude true.
	}, service.NewModelGroups(map[string]string{"model-a": "group", "model-b": "group"}))
	require.NoError(t, err)
	assert.Equal(t, "2024-06-01", f.From)
	assert.Equal(t, "2024-06-15", f.To)
	assert.Equal(t, "proj", f.Project)
	assert.Equal(t, "proj\x1fmain", f.GitBranch)
	assert.Equal(t, "UTC", f.Timezone, "empty timezone defaults to UTC")
	assert.True(t, f.ExcludeOneShot, "IncludeOneShot=false -> ExcludeOneShot=true")
	assert.True(t, f.ExcludeAutomated, "IncludeAutomated=false -> ExcludeAutomated=true")
	assert.True(t, f.Breakdowns, "summary needs per-day breakdowns")
	assert.Equal(t, "group,model-a,model-b", f.Model)
	assert.Equal(t, "group,model-a,model-b", f.ExcludeModel)
	assert.False(t, f.BranchBreakdowns,
		"branch aggregation is opt-in independently of ordinary breakdowns")

	branchBreakdowns := true
	f, err = service.BuildUsageFilter(service.UsageRequest{
		From: "2024-06-01", To: "2024-06-15",
		BranchBreakdowns: &branchBreakdowns,
	}, service.ModelGroups{})
	require.NoError(t, err)
	assert.True(t, f.BranchBreakdowns)
}

func TestBuildUsageFilter_IncludeFlagsInvert(t *testing.T) {
	t.Parallel()
	f, err := service.BuildUsageFilter(service.UsageRequest{
		From:             "2024-06-01",
		To:               "2024-06-02",
		IncludeOneShot:   true,
		IncludeAutomated: true,
	}, service.ModelGroups{})
	require.NoError(t, err)
	assert.False(t, f.ExcludeOneShot)
	assert.False(t, f.ExcludeAutomated)
}

func TestBuildUsageFilter_Validation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		req  service.UsageRequest
	}{
		{"bad timezone", service.UsageRequest{Timezone: "Fake/Zone"}},
		{"bad from date", service.UsageRequest{From: "yesterday", To: "2024-06-02"}},
		{"from after to", service.UsageRequest{From: "2024-07-01", To: "2024-06-01"}},
		{"bad active_since", service.UsageRequest{
			From: "2024-06-01", To: "2024-06-02", ActiveSince: "not-a-ts",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := service.BuildUsageFilter(tc.req, service.ModelGroups{})
			require.Error(t, err)
			var ue *service.UsageInputError
			assert.ErrorAs(t, err, &ue,
				"want UsageInputError, got %T", err)
		})
	}
}

func TestDirectBackend_UsageSummary_InvalidInput(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	be := service.NewDirectBackend(d, nil)

	_, err := be.UsageSummary(t.Context(), service.UsageRequest{
		Timezone: "Fake/Zone",
	})
	require.Error(t, err)
	var ue *service.UsageInputError
	assert.ErrorAs(t, err, &ue, "want UsageInputError, got %T", err)
}

func TestDirectBackend_UsageSummary_ResolvesProjectKeys(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	be := service.NewDirectBackend(d, nil)

	_, err := be.UsageSummary(t.Context(), service.UsageRequest{
		ExcludeProjectKey: "pl1:sha256:stale",
	})
	var inputErr *service.UsageInputError
	require.ErrorAs(t, err, &inputErr)
}

func TestDirectBackend_UsageSummary_EmptyRange(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	be := service.NewDirectBackend(d, nil)

	res, err := be.UsageSummary(t.Context(), service.UsageRequest{
		From: "2024-06-01", To: "2024-06-03",
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, "2024-06-01", res.From)
	assert.Equal(t, "2024-06-03", res.To)
	assert.NotNil(t, res.ProjectTotals, "folds should be non-nil slices")
}

func TestHTTPBackend_UsageSummary_Roundtrip(t *testing.T) {
	t.Parallel()
	env := newHTTPBackendEnv(t)
	svc := env.Backend("", false)

	res, err := svc.UsageSummary(t.Context(), service.UsageRequest{
		From: "2024-06-01", To: "2024-06-03",
	})
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, "2024-06-01", res.From)
	assert.Equal(t, "2024-06-03", res.To)
}

// The server defaults include_one_shot to true, so the HTTP backend must
// always send it explicitly to faithfully transmit a false value.
func TestHTTPBackend_UsageSummary_SendsExplicitIncludeOneShot(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		includeOneShot bool
		want           string
	}{
		{"false", false, "false"},
		{"true", true, "true"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got, projectKey string
			srv := httptest.NewServer(http.HandlerFunc(
				func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, "/api/v1/usage/summary", r.URL.Path)
					got = r.URL.Query().Get("include_one_shot")
					projectKey = r.URL.Query().Get("project_key")
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"from":"x","to":"y"}`))
				}))
			t.Cleanup(srv.Close)
			svc := servicehttp.NewHTTPBackend(srv.URL, "", false, "")

			_, err := svc.UsageSummary(t.Context(), service.UsageRequest{
				From: "2024-06-01", To: "2024-06-02",
				IncludeOneShot: tc.includeOneShot, ProjectKey: "pl1:sha256:alpha",
			})
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, "pl1:sha256:alpha", projectKey)
		})
	}
}

// An older daemon ignores branch_breakdowns and would return a summary with
// no branch totals, which reads as "no usage on any branch".
func TestHTTPBackend_UsageSummary_BranchBreakdownsNeedCurrentServer(t *testing.T) {
	t.Parallel()
	var summaryRequests int
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			summaryRequests++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"from":"x","to":"y"}`))
		}))
	t.Cleanup(srv.Close)
	older := servicehttp.NewHTTPBackendForServer(srv.URL, "", servicehttp.HTTPServerCapabilities{
		APIVersion: service.UsageBranchBreakdownsAPIVersion - 1,
	})

	_, err := older.UsageSummary(t.Context(), service.UsageRequest{BranchBreakdowns: new(true)})
	require.ErrorContains(t, err, "does not support usage totals by branch")
	assert.Zero(t, summaryRequests)

	// The same server still answers a summary that does not ask for branches.
	_, err = older.UsageSummary(t.Context(), service.UsageRequest{BranchBreakdowns: new(false)})
	require.NoError(t, err)
	assert.Equal(t, 1, summaryRequests)
}

func TestHTTPBackend_UsageSummary_SerializesBranchFilters(t *testing.T) {
	t.Parallel()
	var gitBranch, selectedGitBranch, branchBreakdowns string
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			gitBranch = r.URL.Query().Get("git_branch")
			selectedGitBranch = r.URL.Query().Get("selected_git_branch")
			branchBreakdowns = r.URL.Query().Get("branch_breakdowns")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"from":"x","to":"y"}`))
		}))
	t.Cleanup(srv.Close)
	svc := servicehttp.NewHTTPBackendForServer(srv.URL, "", servicehttp.HTTPServerCapabilities{
		APIVersion: service.UsageBranchBreakdownsAPIVersion,
	})
	includeBranchBreakdowns := true

	_, err := svc.UsageSummary(t.Context(), service.UsageRequest{
		From:              "2024-06-01",
		To:                "2024-06-02",
		GitBranch:         "alpha\x1fmain",
		SelectedGitBranch: "pl1:sha256:alpha\x1fmain",
		BranchBreakdowns:  &includeBranchBreakdowns,
	})
	require.NoError(t, err)
	assert.Equal(t, "alpha\x1fmain", gitBranch)
	assert.Equal(t, "pl1:sha256:alpha\x1fmain", selectedGitBranch)
	assert.Equal(t, "true", branchBreakdowns)
}

func TestHTTPBackend_UsageSummary_ReturnsBranchTotals(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"from":"2024-06-01","to":"2024-06-02",` +
				`"branchTotals":[{"project_key":"pl1:sha256:alpha",` +
				`"project":"alpha","branch":"main","inputTokens":120,` +
				`"outputTokens":30,"cacheCreationTokens":4,` +
				`"cacheReadTokens":9,"cost":{"microdollars":1250000}}]}`))
		}))
	t.Cleanup(srv.Close)
	svc := servicehttp.NewHTTPBackend(srv.URL, "", false, "")

	res, err := svc.UsageSummary(t.Context(), service.UsageRequest{
		From: "2024-06-01", To: "2024-06-02",
	})
	require.NoError(t, err)
	assert.Equal(t, []service.BranchTotal{{
		ProjectKey:          "pl1:sha256:alpha",
		Project:             "alpha",
		Branch:              "main",
		InputTokens:         120,
		OutputTokens:        30,
		CacheCreationTokens: 4,
		CacheReadTokens:     9,
		Cost:                money.MustParseDollars("1.25"),
	}}, res.BranchTotals)
}

// A read-only daemon (pg serve) returns 501 for usage; the HTTP backend
// maps that to the shared db.ErrReadOnly sentinel.
func TestHTTPBackend_UsageSummary_ReadOnly(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotImplemented)
		}))
	t.Cleanup(srv.Close)
	svc := servicehttp.NewHTTPBackend(srv.URL, "", true, "")

	_, err := svc.UsageSummary(t.Context(), service.UsageRequest{
		From: "2024-06-01", To: "2024-06-02",
	})
	require.Error(t, err)
	assert.ErrorIs(t, err, db.ErrReadOnly,
		"501 should map to db.ErrReadOnly, got %v", err)
}

type pairwiseErrorStore struct {
	archivedb.Store
	leftStarted  chan struct{}
	rightStarted chan struct{}
	canceled     chan error
	err          error
}

type pairwiseCountingStore struct {
	archivedb.Store
	reads    atomic.Int32
	filtered atomic.Int32
}

func (s *pairwiseCountingStore) GetDailyUsage(ctx context.Context, f usagedb.UsageFilter) (usagedb.DailyUsageResult, error) {
	s.reads.Add(1)
	if len(f.ProjectFilterLabels()) > 0 {
		s.filtered.Add(1)
	}
	return s.Store.GetDailyUsage(ctx, f)
}

type unsupportedUsageCountStore struct {
	archivedb.Store
	matchingSessionCounts atomic.Int32
}

func (s *unsupportedUsageCountStore) GetDailyUsage(
	ctx context.Context, f usagedb.UsageFilter,
) (usagedb.DailyUsageResult, error) {
	result, err := s.Store.GetDailyUsage(ctx, f)
	if err == nil {
		result.CatchingUp = f.Partial
	}
	return result, err
}

func (s *unsupportedUsageCountStore) GetUsageMatchingSessionCount(
	ctx context.Context, f usagedb.UsageFilter,
) (int, error) {
	s.matchingSessionCounts.Add(1)
	return 1, nil
}

func TestDirectBackend_UsageSummarySkipsUnsupportedCountWhileCatchingUp(t *testing.T) {
	t.Parallel()

	d := dbtest.OpenTestDB(t)
	store := &unsupportedUsageCountStore{Store: d}
	backend := service.NewReadOnlyBackend(store)
	req := service.UsageRequest{
		Partial: true, From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		Agent: "copilot,vscode-copilot", IncludeOneShot: true,
	}

	partial, err := backend.UsageSummary(t.Context(), req)
	require.NoError(t, err)
	require.True(t, partial.CatchingUp)
	assert.Nil(t, partial.UnsupportedUsage)
	assert.Zero(t, store.matchingSessionCounts.Load())
}

func TestDirectBackend_UsagePairwiseComparison_UsesRankingSides(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	seedPairwiseUsageFixture(t, d)
	var prepares atomic.Int32
	d.SetUsageWindowPrepareForTest(func(context.Context) { prepares.Add(1) })
	store := &pairwiseCountingStore{Store: d}
	backend := service.NewReadOnlyBackend(store)
	_, err := backend.UsagePairwiseComparison(t.Context(), service.UsagePairwiseComparisonRequest{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC", IncludeOneShot: true,
	})
	require.NoError(t, err)
	assert.EqualValues(t, 1, store.reads.Load())
	assert.EqualValues(t, 1, prepares.Load())
}

func TestDirectBackend_UsagePairwiseComparison_MixedPricing(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	seedPairwiseUsageFixture(t, d)
	started := "2024-06-01T12:00:00Z"
	dbtest.SeedSessionWithMessages(t, d, "unknown", "alpha", []db.Message{{
		SessionID: "unknown", Ordinal: 0, Role: "assistant", Timestamp: started,
		Model: "unknown-model", TokenUsage: []byte(`{"input_tokens":50}`),
	}}, func(s *db.Session) { s.Agent = "codex"; s.StartedAt = &started })
	catalog, err := d.BuildProjectIdentityMap(t.Context(), []string{"alpha", "beta"})
	require.NoError(t, err)
	backend := service.NewDirectBackend(d, nil)
	req := service.UsagePairwiseComparisonRequest{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC", IncludeOneShot: true, IncludeAutomated: true,
		LeftDimension: "project", LeftValue: catalog["alpha"].ProjectKey,
		RightDimension: "project", RightValue: catalog["beta"].ProjectKey,
	}
	direct, err := backend.UsagePairwiseComparison(t.Context(), req)
	require.NoError(t, err)
	require.True(t, direct.Left.Unpriced)
	req.FallbackToDefault = true
	ranked, err := backend.UsagePairwiseComparison(t.Context(), req)
	require.NoError(t, err)
	assert.Equal(t, direct.Left, ranked.Left)
}

func TestDirectBackend_UsagePairwiseComparison_ReadsInexactSide(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	for _, row := range []struct{ id, project, model, at string }{
		{"first", "alpha", "model-a", "2024-06-01T09:00:00Z"},
		{"second", "beta", "model-b", "2024-06-01T10:00:00Z"},
	} {
		dbtest.SeedSessionWithMessages(t, d, row.id, row.project, []db.Message{{
			SessionID: row.id, Ordinal: 0, Role: "assistant", Timestamp: row.at,
			Model: row.model, SourceUUID: "shared", TokenUsage: []byte(`{"input_tokens":100}`),
		}}, func(s *db.Session) { s.Agent = "codex"; s.StartedAt = &row.at })
	}
	started := "2024-06-01T11:00:00Z"
	dbtest.SeedSessionWithMessages(t, d, "third", "beta", []db.Message{{
		SessionID: "third", Ordinal: 0, Role: "assistant", Timestamp: started,
		Model: "model-c", TokenUsage: []byte(`{"input_tokens":50}`),
	}}, func(s *db.Session) { s.Agent = "codex"; s.StartedAt = &started })
	ranking, err := d.GetDailyUsage(t.Context(), usagedb.UsageFilter{From: "2024-06-01", To: "2024-06-01", Timezone: "UTC", Breakdowns: true, PairwiseSides: true})
	require.NoError(t, err)
	require.NotNil(t, ranking.Pairwise)
	_, exact := ranking.Pairwise.Side("project", []string{"beta"})
	require.False(t, exact, "%+v", ranking.Pairwise)
	var betaKey string
	for _, project := range ranking.Daily[0].ProjectBreakdowns {
		if project.Project == "beta" {
			betaKey = project.ProjectKey
		}
	}
	require.NotEmpty(t, betaKey)
	store := &pairwiseCountingStore{Store: d}
	backend := service.NewReadOnlyBackend(store)
	for i := range 2 {
		result, err := backend.UsagePairwiseComparison(t.Context(), service.UsagePairwiseComparisonRequest{
			From: "2024-06-01", To: "2024-06-01", Timezone: "UTC", IncludeOneShot: true, IncludeAutomated: true,
			LeftDimension: "model", LeftValue: "model-a", RightDimension: "project", RightValue: betaKey, FallbackToDefault: true,
		})
		require.NoError(t, err)
		assert.Equal(t, 150, result.Right.TotalTokens)
		assert.True(t, result.Left.Unpriced)
		assert.EqualValues(t, 3*(i+1), store.reads.Load())
		assert.EqualValues(t, i+1, store.filtered.Load())
	}
}

func (s *pairwiseErrorStore) GetDailyUsage(ctx context.Context, f usagedb.UsageFilter) (usagedb.DailyUsageResult, error) {
	if f.Model == "claude-sonnet-4-20250514" {
		close(s.leftStarted)
		select {
		case <-s.rightStarted:
		case <-ctx.Done():
			return usagedb.DailyUsageResult{}, ctx.Err()
		}
		return usagedb.DailyUsageResult{}, s.err
	}
	close(s.rightStarted)
	<-s.leftStarted
	<-ctx.Done()
	s.canceled <- ctx.Err()
	return usagedb.DailyUsageResult{}, ctx.Err()
}

func TestDirectBackend_UsagePairwiseComparison_ParallelReadsCancelOnError(t *testing.T) {
	t.Parallel()
	d := dbtest.OpenTestDB(t)
	readErr := errors.New("daily usage read failed")
	store := &pairwiseErrorStore{Store: d, leftStarted: make(chan struct{}), rightStarted: make(chan struct{}), canceled: make(chan error, 1), err: readErr}
	be := service.NewReadOnlyBackend(store)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	res, err := be.UsagePairwiseComparison(ctx, service.UsagePairwiseComparisonRequest{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		LeftDimension: "model", LeftValue: "claude-sonnet-4-20250514",
		RightDimension: "model", RightValue: "gpt-4o",
	})
	require.ErrorIs(t, err, readErr)
	assert.Nil(t, res)
	assert.ErrorIs(t, <-store.canceled, context.Canceled)
}

func TestDirectBackend_UsagePairwiseComparison_PreparesOnce(t *testing.T) {
	for _, selection := range []string{"explicit"} {
		t.Run(selection, func(t *testing.T) {
			d := dbtest.OpenTestDB(t)
			seedPairwiseUsageFixture(t, d)
			var prepares atomic.Int32
			d.SetUsageWindowPrepareForTest(func(context.Context) { prepares.Add(1) })
			be := service.NewDirectBackend(d, nil)
			req := service.UsagePairwiseComparisonRequest{
				From: "2024-06-01", To: "2024-06-01", Timezone: "UTC", IncludeOneShot: true,
			}
			if selection == "explicit" {
				req.LeftDimension, req.LeftValue = "model", "claude-sonnet-4-20250514"
				req.RightDimension, req.RightValue = "model", "gpt-4o"
			}
			_, err := be.UsagePairwiseComparison(t.Context(), req)
			require.NoError(t, err)
			assert.Equal(t, int32(1), prepares.Load())
		})
	}
}

func TestDirectBackend_UsagePairwiseComparison_ModelVsModel(t *testing.T) {
	t.Parallel()

	d := dbtest.OpenTestDB(t)
	seedPairwiseUsageFixture(t, d)
	be := service.NewDirectBackend(d, nil)

	for _, tc := range []struct {
		name          string
		defaultPair   bool
		fallback      bool
		leftValue     string
		rightValue    string
		wantLeft      string
		wantRight     string
		leftSessions  int
		rightSessions int
		leftTokens    int
		rightTokens   int
	}{
		{name: "explicit", leftValue: "claude-sonnet-4-20250514", rightValue: "gpt-4o", wantLeft: "claude-sonnet-4-20250514", wantRight: "gpt-4o", leftSessions: 2, rightSessions: 1, leftTokens: 285, rightTokens: 50},
		{name: "default", defaultPair: true, wantLeft: "claude-sonnet-4-20250514", wantRight: "gpt-4o", leftSessions: 2, rightSessions: 1, leftTokens: 285, rightTokens: 50},
		{name: "fallback kept", fallback: true, leftValue: "gpt-4o", rightValue: "claude-sonnet-4-20250514", wantLeft: "gpt-4o", wantRight: "claude-sonnet-4-20250514", leftSessions: 1, rightSessions: 2, leftTokens: 50, rightTokens: 285},
		{name: "fallback replaced", fallback: true, leftValue: "missing-model", rightValue: "gpt-4o", wantLeft: "claude-sonnet-4-20250514", wantRight: "gpt-4o", leftSessions: 2, rightSessions: 1, leftTokens: 285, rightTokens: 50},
		{name: "CSV fallback without aliases", fallback: true, leftValue: "gpt-4o,missing-model", rightValue: "claude-sonnet-4-20250514", wantLeft: "claude-sonnet-4-20250514", wantRight: "gpt-4o", leftSessions: 2, rightSessions: 1, leftTokens: 285, rightTokens: 50},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := service.UsagePairwiseComparisonRequest{
				From:              "2024-06-01",
				To:                "2024-06-01",
				Timezone:          "UTC",
				IncludeOneShot:    true,
				LeftDimension:     "model",
				LeftValue:         tc.leftValue,
				RightDimension:    "model",
				RightValue:        tc.rightValue,
				FallbackToDefault: tc.fallback,
			}
			if tc.defaultPair {
				req.LeftDimension, req.LeftValue, req.RightDimension, req.RightValue = "", "", "", ""
			}

			res, err := be.UsagePairwiseComparison(
				t.Context(),
				req,
			)
			require.NoError(t, err)
			require.NotNil(t, res)
			assert.Equal(t, tc.leftSessions, res.Left.SessionCount)
			assert.Equal(t, tc.leftTokens, res.Left.TotalTokens)
			assert.Equal(t, tc.rightSessions, res.Right.SessionCount)
			assert.Equal(t, tc.rightTokens, res.Right.TotalTokens)
			assert.Equal(t, tc.rightTokens-tc.leftTokens, res.Deltas.TotalTokensDelta)
			require.NotNil(t, res.Left.CostPerSession)
			require.NotNil(t, res.Right.CostPerSession)
			assert.Equal(t, "model", res.Left.Dimension)
			assert.Equal(t, tc.wantLeft, res.Left.Value)
			assert.Equal(t, "model", res.Right.Dimension)
			assert.Equal(t, tc.wantRight, res.Right.Value)
		})
	}
}

func TestDirectBackend_UsagePairwiseComparison_ProjectVsModel(t *testing.T) {
	t.Parallel()

	d := dbtest.OpenTestDB(t)
	seedPairwiseUsageFixture(t, d)
	be := service.NewDirectBackend(d, nil)
	summary, err := be.UsageSummary(t.Context(), service.UsageRequest{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		IncludeOneShot: true,
	})
	require.NoError(t, err)
	var betaKey string
	for _, project := range summary.ProjectTotals {
		if project.Project == "beta" {
			betaKey = project.ProjectKey
		}
	}
	require.NotEmpty(t, betaKey)

	res, err := be.UsagePairwiseComparison(
		t.Context(),
		service.UsagePairwiseComparisonRequest{
			From:           "2024-06-01",
			To:             "2024-06-01",
			Timezone:       "UTC",
			IncludeOneShot: true,
			LeftDimension:  "project",
			LeftValue:      betaKey,
			RightDimension: "model",
			RightValue:     "gpt-4o",
		},
	)
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, 2, res.Left.SessionCount)
	assert.Equal(t, 155, res.Left.TotalTokens)
	assert.Equal(t, 1, res.Right.SessionCount)
	assert.Equal(t, 50, res.Right.TotalTokens)
}

func TestDirectBackend_UsagePairwiseComparison_PreservesCommaProjectLabel(
	t *testing.T,
) {
	t.Parallel()

	d := dbtest.OpenTestDB(t)
	seedCommaProjectUsageFixture(t, d)
	be := service.NewDirectBackend(d, nil)
	base := service.UsageRequest{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		IncludeOneShot: true,
	}
	summary, err := be.UsageSummary(t.Context(), base)
	require.NoError(t, err)
	keys := make(map[string]string)
	for _, project := range summary.ProjectTotals {
		keys[project.Project] = project.ProjectKey
	}
	require.NotEmpty(t, keys["team,core"])
	require.NotEmpty(t, keys["other"])

	comparison, err := be.UsagePairwiseComparison(
		t.Context(),
		service.UsagePairwiseComparisonRequest{
			UsageRequest:   base,
			LeftDimension:  "project",
			LeftValue:      keys["team,core"],
			RightDimension: "project",
			RightValue:     keys["other"],
		},
	)
	require.NoError(t, err)
	require.NotNil(t, comparison)
	assert.Equal(t, 1, comparison.Left.SessionCount)
	assert.Equal(t, 100, comparison.Left.TotalTokens)
	assert.Equal(t, 1, comparison.Right.SessionCount)
	assert.Equal(t, 25, comparison.Right.TotalTokens)
}

func TestDirectBackend_UsageSummary_ExcludesOpaqueProjectKey(t *testing.T) {
	t.Parallel()

	d := dbtest.OpenTestDB(t)
	seedPairwiseUsageFixture(t, d)
	be := service.NewDirectBackend(d, nil)
	base := service.UsageRequest{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		IncludeOneShot: true,
	}
	summary, err := be.UsageSummary(t.Context(), base)
	require.NoError(t, err)
	var betaKey string
	for _, project := range summary.ProjectTotals {
		if project.Project == "beta" {
			betaKey = project.ProjectKey
		}
	}
	require.NotEmpty(t, betaKey)

	base.ExcludeProjectKey = betaKey
	filtered, err := be.UsageSummary(t.Context(), base)
	require.NoError(t, err)
	require.Len(t, filtered.ProjectTotals, 1)
	assert.Equal(t, "alpha", filtered.ProjectTotals[0].Project)
}

func TestDirectBackend_UsageSummary_FiltersProjectKeyQualifiedBranch(t *testing.T) {
	t.Parallel()

	d := dbtest.OpenTestDB(t)
	seedCollidingBranchProjectFixture(t, d)
	be := service.NewDirectBackend(d, nil)
	branchBreakdowns := true
	base := service.UsageRequest{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		IncludeOneShot:   true,
		BranchBreakdowns: &branchBreakdowns,
	}
	summary, err := be.UsageSummary(t.Context(), base)
	require.NoError(t, err)
	require.Len(t, summary.BranchTotals, 2)

	var selected service.BranchTotal
	for _, branch := range summary.BranchTotals {
		if branch.InputTokens == 20 {
			selected = branch
		}
	}
	require.NotEmpty(t, selected.ProjectKey)
	assert.Empty(t, selected.Project)

	base.GitBranch = db.EncodeBranchFilterToken(selected.ProjectKey, selected.Branch)
	filtered, err := be.UsageSummary(t.Context(), base)
	require.NoError(t, err)
	require.Len(t, filtered.BranchTotals, 1)
	assert.Equal(t, selected.ProjectKey, filtered.BranchTotals[0].ProjectKey)
	assert.Equal(t, 20, filtered.Totals.InputTokens)
}

// The usage page names its branch selection by opaque project key, while an
// older shared URL names the sidebar branch filter by raw project label. The
// browser cannot see a path-like label, so only the server can match the two.
func TestDirectBackend_UsageSummary_IntersectsSelectedBranchWithLegacyFilter(t *testing.T) {
	t.Parallel()

	d := dbtest.OpenTestDB(t)
	seedCollidingBranchProjectFixture(t, d)
	be := service.NewDirectBackend(d, nil)
	branchBreakdowns := true
	base := service.UsageRequest{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		IncludeOneShot:   true,
		BranchBreakdowns: &branchBreakdowns,
	}
	summary, err := be.UsageSummary(t.Context(), base)
	require.NoError(t, err)
	var secondKey string
	for _, branch := range summary.BranchTotals {
		if branch.InputTokens == 20 {
			secondKey = branch.ProjectKey
		}
	}
	require.NotEmpty(t, secondKey)

	for _, tc := range []struct {
		name      string
		sidebar   string
		wantInput int
	}{
		{"legacy label of the same project", "/Users/example/two/private/repo\x1fmain", 20},
		{"plain branch name", "main", 20},
		{"legacy label of another project", "/Users/example/one/private/repo\x1fmain", 0},
		{"another branch", "dev", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := base
			req.GitBranch = tc.sidebar
			req.SelectedGitBranch = db.EncodeBranchFilterToken(secondKey, "main")
			got, err := be.UsageSummary(t.Context(), req)
			require.NoError(t, err)
			assert.Equal(t, tc.wantInput, got.Totals.InputTokens)
		})
	}
}

func TestDirectBackend_UsageSummary_RejectsUnknownBranchProjectKey(t *testing.T) {
	t.Parallel()

	d := dbtest.OpenTestDB(t)
	seedCollidingBranchProjectFixture(t, d)
	be := service.NewDirectBackend(d, nil)
	branchBreakdowns := true
	_, err := be.UsageSummary(t.Context(), service.UsageRequest{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		IncludeOneShot:   true,
		BranchBreakdowns: &branchBreakdowns,
		GitBranch:        db.EncodeBranchFilterToken("pl1:sha256:missing", "main"),
	})

	var inputErr *service.UsageInputError
	require.ErrorAs(t, err, &inputErr)
	assert.Equal(t, service.UsageErrorCodeUnknownProjectKey, inputErr.Code)
}

func TestDirectBackend_UsageSummary_ExcludesSubagentOnlyProjectKey(t *testing.T) {
	t.Parallel()

	d := dbtest.OpenTestDB(t)
	started := "2024-06-01T09:00:00Z"
	msg := dbtest.AsstMsg("usage-subagent", 1, "done")
	msg.Timestamp = started
	msg.Model = "test-model"
	msg.TokenUsage = []byte(`{"input_tokens":100}`)
	dbtest.SeedSessionWithMessages(
		t,
		d,
		"usage-subagent",
		"subagent-only",
		[]db.Message{
			dbtest.UserMsg("usage-subagent", 0, "compare usage"),
			msg,
		},
		dbtest.WithMessageCounts(2, 1),
		func(s *db.Session) {
			s.Agent = "claude"
			s.RelationshipType = "subagent"
			s.StartedAt = &started
			s.EndedAt = &started
		},
	)
	be := service.NewDirectBackend(d, nil)
	base := service.UsageRequest{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		IncludeOneShot: true,
	}

	summary, err := be.UsageSummary(t.Context(), base)
	require.NoError(t, err)
	require.Len(t, summary.ProjectTotals, 1)
	require.NotEmpty(t, summary.ProjectTotals[0].ProjectKey)
	assert.Equal(t, "subagent-only", summary.ProjectTotals[0].Project)

	base.ExcludeProjectKey = summary.ProjectTotals[0].ProjectKey
	filtered, err := be.UsageSummary(t.Context(), base)
	require.NoError(t, err)
	assert.Empty(t, filtered.ProjectTotals)
	assert.Zero(t, filtered.Totals.InputTokens)
}

func TestDirectBackend_UsageSummary_ExcludesCommaProjectByOpaqueKey(
	t *testing.T,
) {
	t.Parallel()

	d := dbtest.OpenTestDB(t)
	seedCommaProjectUsageFixture(t, d)
	be := service.NewDirectBackend(d, nil)
	base := service.UsageRequest{
		From: "2024-06-01", To: "2024-06-01", Timezone: "UTC",
		IncludeOneShot: true,
	}
	summary, err := be.UsageSummary(t.Context(), base)
	require.NoError(t, err)
	var commaKey string
	for _, project := range summary.ProjectTotals {
		if project.Project == "team,core" {
			commaKey = project.ProjectKey
		}
	}
	require.NotEmpty(t, commaKey)

	base.ExcludeProjectKey = commaKey
	filtered, err := be.UsageSummary(t.Context(), base)
	require.NoError(t, err)
	require.Len(t, filtered.ProjectTotals, 1)
	assert.Equal(t, "other", filtered.ProjectTotals[0].Project)
	assert.Equal(t, 25, filtered.ProjectTotals[0].InputTokens)
}

func TestDirectBackend_UsagePairwiseComparison_ZeroDataSide(t *testing.T) {
	t.Parallel()

	d := dbtest.OpenTestDB(t)
	seedPairwiseUsageFixture(t, d)
	be := service.NewDirectBackend(d, nil)

	res, err := be.UsagePairwiseComparison(
		t.Context(),
		service.UsagePairwiseComparisonRequest{
			From:           "2024-06-01",
			To:             "2024-06-01",
			Timezone:       "UTC",
			IncludeOneShot: true,
			LeftDimension:  "project",
			LeftValue:      "missing-project",
			RightDimension: "model",
			RightValue:     "gpt-4o",
		},
	)
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Zero(t, res.Left.SessionCount)
	assert.Zero(t, res.Left.TotalTokens)
	assert.Nil(t, res.Left.CostPerSession)
	assert.Nil(t, res.Deltas.TotalCostDeltaRatio)
}

func TestDirectBackend_UsagePairwiseComparison_DoesNotUseSentinelFilterValues(t *testing.T) {
	t.Parallel()

	d := dbtest.OpenTestDB(t)
	seedPairwiseUsageFixture(t, d)
	started := "2024-06-01T12:00:00Z"
	dbtest.SeedSessionWithMessages(
		t,
		d,
		"usage-sentinel-model",
		"sentinel-project",
		[]db.Message{
			dbtest.UserMsg("usage-sentinel-model", 0, "compare usage"),
			assistantUsageMsg("usage-sentinel-model", 1, struct {
				id      string
				project string
				started string
				model   string
				input   int
				output  int
				create  int
				read    int
			}{
				id:      "usage-sentinel-model",
				project: "sentinel-project",
				started: started,
				model:   "__agentsview_no_match__",
				input:   999,
				output:  999,
				create:  0,
				read:    0,
			}),
		},
		dbtest.WithMessageCounts(2, 1),
		func(s *db.Session) {
			s.Agent = "claude"
			s.StartedAt = &started
			s.EndedAt = &started
		},
	)
	be := service.NewDirectBackend(d, nil)

	res, err := be.UsagePairwiseComparison(
		t.Context(),
		service.UsagePairwiseComparisonRequest{
			From:           "2024-06-01",
			To:             "2024-06-01",
			Timezone:       "UTC",
			Model:          "gpt-4o",
			IncludeOneShot: true,
			LeftDimension:  "model",
			LeftValue:      "claude-sonnet-4-20250514",
			RightDimension: "model",
			RightValue:     "gpt-4o",
		},
	)
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Zero(t, res.Left.SessionCount)
	assert.Zero(t, res.Left.TotalTokens)
	assert.Equal(t, 1, res.Right.SessionCount)
	assert.Equal(t, 50, res.Right.TotalTokens)
}

func TestHTTPBackend_UsagePairwiseComparison_Roundtrip(t *testing.T) {
	t.Parallel()

	env := newHTTPBackendEnv(t)
	seedPairwiseUsageFixture(t, env.DB)
	svc := env.Backend("", false)

	req := service.UsagePairwiseComparisonRequest{
		From:           "2024-06-01",
		To:             "2024-06-01",
		Timezone:       "UTC",
		IncludeOneShot: true,
		LeftDimension:  "model",
		LeftValue:      "claude-sonnet-4-20250514",
		RightDimension: "model",
		RightValue:     "gpt-4o",
	}
	res, err := svc.UsagePairwiseComparison(
		t.Context(),
		req,
	)
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, 2, res.Left.SessionCount)
	assert.Equal(t, 1, res.Right.SessionCount)
	assert.Equal(t, "model", res.Left.Dimension)
	assert.Equal(t, "claude-sonnet-4-20250514", res.Left.Value)
	assert.Equal(t, "model", res.Right.Dimension)
	assert.Equal(t, "gpt-4o", res.Right.Value)
}

func TestHTTPBackend_UsagePairwiseComparison_SerializesRequest(t *testing.T) {
	t.Parallel()

	var queryValues map[string]string
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			queryValues = map[string]string{
				"path":                r.URL.Path,
				"from":                r.URL.Query().Get("from"),
				"to":                  r.URL.Query().Get("to"),
				"timezone":            r.URL.Query().Get("timezone"),
				"model":               r.URL.Query().Get("model"),
				"min_user_messages":   r.URL.Query().Get("min_user_messages"),
				"include_one_shot":    r.URL.Query().Get("include_one_shot"),
				"include_automated":   r.URL.Query().Get("include_automated"),
				"left_dimension":      r.URL.Query().Get("left_dimension"),
				"left_value":          r.URL.Query().Get("left_value"),
				"right_dimension":     r.URL.Query().Get("right_dimension"),
				"right_value":         r.URL.Query().Get("right_value"),
				"fallback_to_default": r.URL.Query().Get("fallback_to_default"),
				"git_branch":          r.URL.Query().Get("git_branch"),
				"project_key":         r.URL.Query().Get("project_key"),
				"exclude_project_key": r.URL.Query().Get("exclude_project_key"),
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"left":{"sessionCount":1,"totalTokens":12},"right":{"sessionCount":2,"totalTokens":34},"deltas":{"sessionCountDelta":1,"totalTokensDelta":22}}`))
		},
	))
	t.Cleanup(srv.Close)
	svc := servicehttp.NewHTTPBackend(srv.URL, "", false, "")

	res, err := svc.UsagePairwiseComparison(
		t.Context(),
		service.UsagePairwiseComparisonRequest{
			From:              "2024-06-01",
			To:                "2024-06-07",
			Timezone:          "UTC",
			Model:             "gpt-4o",
			MinUserMessages:   3,
			IncludeOneShot:    true,
			ProjectKey:        "pl1:sha256:alpha",
			GitBranch:         "alpha/main",
			ExcludeProjectKey: "pl1:sha256:hidden",
			LeftDimension:     "project",
			LeftValue:         "alpha",
			RightDimension:    "model",
			RightValue:        "gpt-4o",
			FallbackToDefault: true,
		},
	)
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, "2024-06-01", queryValues["from"])
	assert.Equal(t, "2024-06-07", queryValues["to"])
	assert.Equal(t, "UTC", queryValues["timezone"])
	assert.Equal(t, "gpt-4o", queryValues["model"])
	assert.Equal(t, "3", queryValues["min_user_messages"])
	assert.Equal(t, "true", queryValues["include_one_shot"])
	assert.Equal(t, "false", queryValues["include_automated"])
	assert.Equal(t, "project", queryValues["left_dimension"])
	assert.Equal(t, "/api/v1/usage/pairwise-comparison", queryValues["path"])
	assert.Equal(t, "alpha", queryValues["left_value"])
	assert.Equal(t, "model", queryValues["right_dimension"])
	assert.Equal(t, "gpt-4o", queryValues["right_value"])
	assert.Equal(t, "true", queryValues["fallback_to_default"])
	assert.Equal(t, "alpha/main", queryValues["git_branch"])
	assert.Equal(t, "pl1:sha256:alpha", queryValues["project_key"])
	assert.Equal(t, "pl1:sha256:hidden", queryValues["exclude_project_key"])
	assert.Equal(t, 22, res.Deltas.TotalTokensDelta)
}

type pairwiseRankingStore struct {
	archivedb.Store
	filters chan usagedb.UsageFilter
	ranking usagedb.DailyUsageResult
}

func (s *pairwiseRankingStore) GetDailyUsage(_ context.Context, f usagedb.UsageFilter) (usagedb.DailyUsageResult, error) {
	s.filters <- f
	if f.Breakdowns {
		return s.ranking, nil
	}
	return usagedb.DailyUsageResult{}, nil
}

func TestDirectBackend_UsagePairwiseComparison_ProjectDefault(t *testing.T) {
	t.Parallel()
	for _, emptyProject := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty project %t", emptyProject), func(t *testing.T) {
			t.Parallel()
			d := dbtest.OpenTestDB(t)
			seedCommaProjectUsageFixture(t, d)
			if emptyProject {
				started := "2024-06-01T09:00:00Z"
				msg := dbtest.AsstMsg("usage-empty-project", 1, "done")
				msg.Timestamp = started
				msg.Model = "test-model"
				msg.TokenUsage = []byte(`{"input_tokens":1000}`)
				dbtest.SeedSessionWithMessages(t, d, "usage-empty-project", "", []db.Message{
					dbtest.UserMsg("usage-empty-project", 0, "compare usage"), msg,
				}, dbtest.WithMessageCounts(2, 1), func(s *db.Session) {
					s.Agent = "claude"
					s.StartedAt = &started
					s.EndedAt = &started
				})
			}
			catalog, err := d.BuildProjectIdentityMap(t.Context(), []string{"team,core", "other"})
			require.NoError(t, err)
			be := service.NewDirectBackend(d, nil)
			res, err := be.UsagePairwiseComparison(t.Context(), service.UsagePairwiseComparisonRequest{
				From: "2024-06-01", To: "2024-06-01", Timezone: "UTC", Breakdowns: new(false), IncludeOneShot: true,
			})
			require.NoError(t, err)
			assert.Equal(t, "project", res.Left.Dimension)
			assert.Equal(t, "project", res.Right.Dimension)
			assert.NotEqual(t, res.Left.Value, res.Right.Value)
			assert.Equal(t, map[string]int{
				catalog["team,core"].ProjectKey: 100,
				catalog["other"].ProjectKey:     25,
			}, map[string]int{res.Left.Value: res.Left.InputTokens, res.Right.Value: res.Right.InputTokens})
			assert.Equal(t, 1, res.Left.SessionCount)
			assert.Equal(t, 1, res.Right.SessionCount)
		})
	}
	t.Run("resolved dates", func(t *testing.T) {
		t.Parallel()
		d := dbtest.OpenTestDB(t)
		seedCommaProjectUsageFixture(t, d)
		ranking, err := d.GetDailyUsage(t.Context(), usagedb.UsageFilter{
			From: "2024-06-01", To: "2024-06-01", Timezone: "UTC", Breakdowns: true,
		})
		require.NoError(t, err)
		// Oversized rankings omit side evidence and require filtered reads.
		ranking.Pairwise = nil
		store := &pairwiseRankingStore{Store: d, filters: make(chan usagedb.UsageFilter, 3), ranking: ranking}
		res, err := service.NewReadOnlyBackend(store).UsagePairwiseComparison(t.Context(), service.UsagePairwiseComparisonRequest{
			Timezone: "UTC", Breakdowns: new(false), IncludeOneShot: true,
		})
		require.NoError(t, err)
		require.NotNil(t, res)
		assert.Equal(t, "project", res.Left.Dimension)
		assert.Equal(t, "project", res.Right.Dimension)
		require.Len(t, store.filters, 3)
		rankingFilter := <-store.filters
		assert.True(t, rankingFilter.Breakdowns)
		assert.True(t, rankingFilter.SkipSessionCounts)
		require.NotEmpty(t, rankingFilter.From)
		require.NotEmpty(t, rankingFilter.To)
		for range 2 {
			sideFilter := <-store.filters
			assert.False(t, sideFilter.Breakdowns)
			assert.False(t, sideFilter.SkipSessionCounts)
			assert.Equal(t, rankingFilter.From, sideFilter.From)
			assert.Equal(t, rankingFilter.To, sideFilter.To)
		}
	})
}

func TestUsageModelGroups(t *testing.T) {
	d := dbtest.OpenTestDB(t)
	seedPairwiseUsageFixture(t, d)
	started := "2024-06-01T12:00:00Z"
	msg := dbtest.AsstMsg("other", 1, "done")
	msg.Timestamp, msg.Model, msg.TokenUsage = started, "other", []byte(`{"input_tokens":5}`)
	dbtest.SeedSessionWithMessages(t, d, "other", "gamma", []db.Message{dbtest.UserMsg("other", 0, "hello"), msg}, dbtest.WithMessageCounts(2, 1), func(s *db.Session) { s.StartedAt, s.EndedAt = &started, &started })
	t.Run("unpriced names", func(t *testing.T) {
		be := service.NewDirectBackend(d, nil, service.WithModelGroups(service.NewModelGroups(map[string]string{"other": "custom"})))
		req := service.UsageRequest{From: "2024-06-01", To: "2024-06-01", IncludeOneShot: true, GroupModels: true}
		grouped, err := be.UsageSummary(t.Context(), req)
		require.NoError(t, err)
		assert.Contains(t, grouped.UnpricedModels, "other")
		require.Len(t, grouped.Daily, 1)
		assert.Contains(t, grouped.Daily[0].UnpricedModels, "other")
	})
	t.Run("aliases", func(t *testing.T) {
		groups := service.NewModelGroups(map[string]string{
			"claude-sonnet-4-20250514": "group", "gpt-4o": "group", "absent": "group",
		})
		be := service.NewDirectBackend(d, nil, service.WithModelGroups(groups))
		base := service.UsageRequest{From: "2024-06-01", To: "2024-06-01", IncludeOneShot: true}
		t.Run("raw pricing", func(t *testing.T) {
			raw, err := be.UsageSummary(t.Context(), base)
			require.NoError(t, err)
			assert.Empty(t, raw.ModelAliases)
			require.Len(t, raw.ModelTotals, 3)
			require.NotNil(t, raw.Pricing)
			assert.Contains(t, raw.Pricing.Models, "gpt-4o")
			assert.Contains(t, raw.Pricing.Models, "claude-sonnet-4-20250514")
			assert.NotContains(t, raw.Pricing.Models, "group")
			req := base
			req.GroupModels = true
			grouped, err := be.UsageSummary(t.Context(), req)
			require.NoError(t, err)
			assert.Equal(t, map[string]string{"claude-sonnet-4-20250514": "group", "gpt-4o": "group", "absent": "group"}, grouped.ModelAliases)
			require.Len(t, grouped.ModelTotals, 2)
			assert.Equal(t, "group", grouped.ModelTotals[0].Model)
			assert.Equal(t, raw.Totals, grouped.Totals)
			assert.Zero(t, grouped.SchemaVersion)
			assert.Nil(t, grouped.Pricing)
		})
		t.Run("pairwise intersection", func(t *testing.T) {
			scoped := base
			scoped.GroupModels = true
			scoped.Model = "group"
			intersection, err := be.UsagePairwiseComparison(t.Context(), service.UsagePairwiseComparisonRequest{UsageRequest: scoped, LeftDimension: "model", LeftValue: "group,other", RightDimension: "model", RightValue: "gpt-4o"})
			require.NoError(t, err)
			assert.Equal(t, 200, intersection.Left.InputTokens)
			assert.Equal(t, 30, intersection.Right.InputTokens)
		})
		t.Run("default pair", func(t *testing.T) {
			req := base
			req.GroupModels = true
			pair, err := be.UsagePairwiseComparison(t.Context(), service.UsagePairwiseComparisonRequest{UsageRequest: req})
			require.NoError(t, err)
			assert.Equal(t, "group", pair.Left.Value)
			assert.Equal(t, "other", pair.Right.Value)
			assert.Equal(t, 200, pair.Left.InputTokens)
		})
		t.Run("fallback", func(t *testing.T) {
			grouped := base
			grouped.GroupModels = true
			for _, tt := range []struct {
				left  string
				want  string
				input int
			}{
				{"group,other", "group,other", 205},
				{"group", "group", 200},
				{"gpt-4o", "gpt-4o", 30},
			} {
				req := service.UsagePairwiseComparisonRequest{UsageRequest: grouped, LeftDimension: "model", LeftValue: tt.left, RightDimension: "model", RightValue: "other", FallbackToDefault: true}
				result, err := be.UsagePairwiseComparison(t.Context(), req)
				require.NoError(t, err)
				assert.Equal(t, tt.want, result.Left.Value)
				assert.Equal(t, tt.input, result.Left.InputTokens)
			}
		})
	})
	t.Run("without aliases", func(t *testing.T) {
		groups := service.NewModelGroups(nil)
		be := service.NewDirectBackend(d, nil, service.WithModelGroups(groups))
		req := service.UsageRequest{From: "2024-06-01", To: "2024-06-01", Timezone: "UTC", IncludeOneShot: true}
		raw, err := be.UsageSummary(t.Context(), req)
		require.NoError(t, err)
		require.NotNil(t, raw.Pricing)
		require.NotZero(t, raw.SchemaVersion)
		req.GroupModels = true
		grouped, err := be.UsageSummary(t.Context(), req)
		require.NoError(t, err)
		assert.Equal(t, raw, grouped)
	})
	t.Run("group name collision", func(t *testing.T) {
		groups := service.NewModelGroups(map[string]string{"gpt-4o": "claude-sonnet-4-20250514"})
		be := service.NewDirectBackend(d, nil, service.WithModelGroups(groups))
		for _, tt := range []struct {
			name                  string
			grouped               bool
			dimension             string
			left, right           string
			leftInput, rightInput int
		}{
			{name: "grouping omitted", dimension: "model", left: "claude-sonnet-4-20250514", right: "gpt-4o", leftInput: 200, rightInput: 30},
			{name: "grouping enabled", grouped: true, dimension: "project", leftInput: 100, rightInput: 100},
		} {
			t.Run(tt.name, func(t *testing.T) {
				req := service.UsagePairwiseComparisonRequest{
					From: "2024-06-01", To: "2024-06-01", Timezone: "UTC", IncludeOneShot: true, ExcludeModel: "other",
					GroupModels: tt.grouped,
				}
				result, err := be.UsagePairwiseComparison(t.Context(), req)
				require.NoError(t, err)
				assert.Equal(t, tt.dimension, result.Left.Dimension)
				assert.Equal(t, tt.dimension, result.Right.Dimension)
				if tt.grouped {
					assert.NotEqual(t, result.Left.Value, result.Right.Value)
				} else {
					assert.Equal(t, tt.left, result.Left.Value)
					assert.Equal(t, tt.right, result.Right.Value)
				}
				assert.Equal(t, tt.leftInput, result.Left.InputTokens)
				assert.Equal(t, tt.rightInput, result.Right.InputTokens)
				req.LeftDimension, req.LeftValue = result.Left.Dimension, result.Left.Value
				req.RightDimension, req.RightValue = result.Right.Dimension, result.Right.Value
				req.FallbackToDefault = false
				replayed, err := be.UsagePairwiseComparison(t.Context(), req)
				require.NoError(t, err)
				assert.Equal(t, result, replayed)
			})
		}
		result, err := be.UsagePairwiseComparison(t.Context(), service.UsagePairwiseComparisonRequest{
			From: "2024-06-01", To: "2024-06-01", Timezone: "UTC", IncludeOneShot: true, ExcludeModel: "other",
			LeftDimension: "model", LeftValue: "gpt-4o", RightDimension: "model", RightValue: "claude-sonnet-4-20250514", FallbackToDefault: true,
		})
		require.NoError(t, err)
		assert.Equal(t, "gpt-4o", result.Left.Value)
		assert.Equal(t, 30, result.Left.InputTokens)
		assert.Equal(t, 200, result.Right.InputTokens)
	})
	t.Run("read-only", func(t *testing.T) {
		groups := service.NewModelGroups(map[string]string{"claude-sonnet-4-20250514": "group", "gpt-4o": "group"})
		be := service.NewReadOnlyBackend(d, service.WithModelGroups(groups))
		summary, err := be.UsageSummary(t.Context(), service.UsageRequest{From: "2024-06-01", To: "2024-06-01", IncludeOneShot: true, GroupModels: true, Model: "group"})
		require.NoError(t, err)
		require.Len(t, summary.ModelTotals, 1)
		assert.Equal(t, "group", summary.ModelTotals[0].Model)
	})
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
			wantF: "2024-05-17",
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
			wantF: "2024-01-02",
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
			gotF, gotT := service.DefaultDateRange(tc.from, tc.to, now)
			assert.Equal(t, tc.wantF, gotF)
			assert.Equal(t, tc.wantT, gotT)
		})
	}
}
