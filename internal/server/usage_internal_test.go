package server

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parsertest"
	"go.kenn.io/agentsview/internal/service"
)

// oneDayUsageRange is the from/to query for a single-day usage
// window used across the usage handler tests.
const oneDayUsageRange = "from=2024-06-01&to=2024-06-01"

func TestUsageInputAPIErrorMapsToBadRequest(t *testing.T) {
	t.Parallel()
	err := usageInputAPIError(&service.UsageInputError{
		Code: service.UsageErrorCodeUnknownProjectKey,
		Msg:  "wording may change",
	})
	var response *apiResponseError
	require.ErrorAs(t, err, &response)
	assert.Equal(t, http.StatusBadRequest, response.Status)
	assert.Equal(t, service.UsageErrorCodeUnknownProjectKey, response.Code)
	assert.Equal(t, "wording may change", response.Message)
}

type usageSummaryCountsSpy struct {
	archivedb.Store
	mu                   sync.Mutex
	dailyCalls           int
	countsCalls          int
	matchingSessionCalls int
	matchingSessionCount int
	filters              []usagedb.UsageFilter
	result               usagedb.DailyUsageResult
}

type usageComparisonProjectKeySpy struct {
	usageSummaryCountsSpy
	activeLabels []string
	projectMap   map[string]export.ProjectMapEntry
}

func TestUsageSummaryStreamUsesResolvedMachine(t *testing.T) {
	t.Parallel()
	s := testServer(t, 30*time.Second)
	require.NoError(t, s.db.(*archivedb.DB).SetSyncState(t.Context(), db.MachineLabelKeyPrefix+"id-a", "Workstation"))
	spy := &usageSummaryCountsSpy{Store: s.db}
	s.db = spy
	s.sessions = service.NewReadOnlyBackend(spy)
	w := serveGet(t, s, "/api/v1/usage/summary/stream?"+oneDayUsageRange+"&machine=Workstation")
	assertRecorderStatus(t, w, http.StatusOK)
	assert.Contains(t, w.Body.String(), "event: done\n")
	assert.Contains(t, w.Body.String(), "event: progress\n")
	require.Len(t, spy.filters, 1)
	assert.Equal(t, "id-a", spy.filters[0].Machine)
	assert.NotNil(t, spy.filters[0].Progress)
}

type usageMachineCatalogFailureStore struct{ archivedb.Store }

func (s usageMachineCatalogFailureStore) GetMachineLabels(context.Context) (map[string]string, error) {
	return nil, errors.New("machine catalog database detail")
}

type usageProjectCatalogFailureStore struct {
	archivedb.Store
	err error
}

func (s usageProjectCatalogFailureStore) GetActiveProjectLabels(context.Context) ([]string, error) {
	return nil, s.err
}

func TestUsageStreamMapsCatalogFailures(t *testing.T) {
	for _, tt := range []struct {
		name    string
		err     error
		status  int
		message string
		machine bool
	}{
		{"machine metadata", nil, http.StatusInternalServerError, "internal error", true},
		{"deadline", context.DeadlineExceeded, http.StatusGatewayTimeout, "gateway timeout", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := testServer(t, 30*time.Second)
			query := "&project_key=pl1:sha256:known"
			if tt.machine {
				s.db = usageMachineCatalogFailureStore{Store: s.db}
				query = "&machine=Workstation"
			} else {
				s.db = usageProjectCatalogFailureStore{Store: s.db, err: tt.err}
			}
			w := serveGet(t, s, "/api/v1/usage/summary/stream?"+oneDayUsageRange+query)
			assertRecorderStatus(t, w, tt.status)
			assert.Contains(t, w.Body.String(), `"error":"`+tt.message+`"`)
			assert.NotContains(t, w.Body.String(), "machine catalog database detail")
		})
	}
}

func (s *usageComparisonProjectKeySpy) GetActiveProjectLabels(
	context.Context,
) ([]string, error) {
	return s.activeLabels, nil
}

func (s *usageComparisonProjectKeySpy) BuildProjectIdentityMap(
	context.Context, []string,
) (map[string]export.ProjectMapEntry, error) {
	return s.projectMap, nil
}

func TestUsageSummaryResponseEmitsEmptyProjectsMap(t *testing.T) {
	t.Parallel()
	b, err := json.Marshal(UsageSummaryResponse{
		SchemaVersion: 1,
		Projects:      map[string]export.ProjectMapEntry{},
	})
	require.NoError(t, err)

	assert.Contains(t, string(b), `"projects":{}`)
}

func TestUsageSummaryResponsePreservesBranchProjectKey(t *testing.T) {
	t.Parallel()
	response := usageSummaryResponseFromService(&service.UsageSummaryResult{
		BranchTotals: []service.BranchTotal{{
			ProjectKey: "pl1:sha256:alpha",
			Project:    "alpha",
			Branch:     "main",
		}},
	})

	require.Len(t, response.BranchTotals, 1)
	assert.Equal(t, "pl1:sha256:alpha", response.BranchTotals[0].ProjectKey)
}

// assertUsageQueryCalls verifies how many times the usage handler
// queried the daily-usage and session-count store methods.
func assertUsageQueryCalls(
	t *testing.T, spy *usageSummaryCountsSpy,
	wantDaily, wantCounts, wantMatching int,
) {
	t.Helper()

	assert.Equal(t, wantDaily, spy.dailyCalls, "daily usage calls")
	assert.Equal(t, wantCounts, spy.countsCalls, "session count calls")
	assert.Equal(t, wantMatching, spy.matchingSessionCalls, "matching session calls")
}

func (s *usageSummaryCountsSpy) GetDailyUsage(
	_ context.Context, f usagedb.UsageFilter,
) (usagedb.DailyUsageResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dailyCalls++
	s.filters = append(s.filters, f)
	if len(s.result.Daily) == 0 && usagedb.NoTokenData(s.result.Totals) &&
		s.result.SessionCounts.Total == 0 && s.result.SessionCounts.ByProject == nil &&
		s.result.SessionCounts.ByAgent == nil {
		return usagedb.DailyUsageResult{
			Daily: []usagedb.DailyUsageEntry{{
				Date:      "2024-06-01",
				TotalCost: money.MustParseDollars("1"),
			}},
			Totals: usagedb.UsageTotals{TotalCost: money.MustParseDollars("1")},
			SessionCounts: usagedb.UsageSessionCounts{
				Total:     1,
				ByProject: map[string]int{"proj": 1},
				ByAgent:   map[string]int{"claude": 1},
			},
		}, nil
	}
	return s.result, nil
}

func (s *usageSummaryCountsSpy) GetUsageSessionCounts(
	_ context.Context, _ usagedb.UsageFilter,
) (usagedb.UsageSessionCounts, error) {
	s.countsCalls++
	return usagedb.UsageSessionCounts{}, nil
}

func (s *usageSummaryCountsSpy) GetUsageMatchingSessionCount(
	_ context.Context, _ usagedb.UsageFilter,
) (int, error) {
	s.matchingSessionCalls++
	return s.matchingSessionCount, nil
}

func (s *usageSummaryCountsSpy) GetPlanUsageSessionCounts(
	_ context.Context, _ usagedb.UsageFilter,
) (usagedb.PlanUsageSessionCounts, error) {
	return usagedb.PlanUsageSessionCounts{}, nil
}

func TestUsageSummaryScansCurrentPeriodOnly(t *testing.T) {
	t.Parallel()
	spy := &usageSummaryCountsSpy{}
	s := newRoutedTestServerWithStore(t, spy)

	w := serveGet(t, s, "/api/v1/usage/summary?"+oneDayUsageRange)
	assertRecorderStatus(t, w, http.StatusOK)

	assertUsageQueryCalls(t, spy, 1, 0, 0)
}

func TestUsageSummaryDefaultsToBreakdowns(t *testing.T) {
	t.Parallel()
	spy := &usageSummaryCountsSpy{}
	s := newRoutedTestServerWithStore(t, spy)

	w := serveGet(t, s, "/api/v1/usage/summary?"+oneDayUsageRange)
	assertRecorderStatus(t, w, http.StatusOK)

	require.Len(t, spy.filters, 1)
	assert.True(t, spy.filters[0].Breakdowns)
	assert.False(t, spy.filters[0].BranchBreakdowns)
}

func TestUsageSummaryCanIncludeBranchBreakdowns(t *testing.T) {
	t.Parallel()
	spy := &usageSummaryCountsSpy{}
	s := newRoutedTestServerWithStore(t, spy)

	w := serveGet(t, s,
		"/api/v1/usage/summary?"+oneDayUsageRange+"&branch_breakdowns=true")
	assertRecorderStatus(t, w, http.StatusOK)

	require.Len(t, spy.filters, 1)
	assert.True(t, spy.filters[0].Breakdowns)
	assert.True(t, spy.filters[0].BranchBreakdowns)
}

func TestUsageSummaryCanSkipBreakdowns(t *testing.T) {
	t.Parallel()
	spy := &usageSummaryCountsSpy{}
	s := newRoutedTestServerWithStore(t, spy)

	w := serveGet(t, s,
		"/api/v1/usage/summary?"+oneDayUsageRange+"&breakdowns=false")
	assertRecorderStatus(t, w, http.StatusOK)

	require.Len(t, spy.filters, 1)
	assert.False(t, spy.filters[0].Breakdowns)
}

func TestUsageSummaryDefaultsToSessionCounts(t *testing.T) {
	t.Parallel()
	spy := &usageSummaryCountsSpy{}
	s := newRoutedTestServerWithStore(t, spy)

	w := serveGet(t, s, "/api/v1/usage/summary?"+oneDayUsageRange)
	assertRecorderStatus(t, w, http.StatusOK)

	require.Len(t, spy.filters, 1)
	assert.False(t, spy.filters[0].SkipSessionCounts)
}

func TestUsageSummaryCanSkipSessionCounts(t *testing.T) {
	t.Parallel()
	spy := &usageSummaryCountsSpy{}
	s := newRoutedTestServerWithStore(t, spy)

	w := serveGet(t, s,
		"/api/v1/usage/summary?"+oneDayUsageRange+"&session_counts=false")
	assertRecorderStatus(t, w, http.StatusOK)

	require.Len(t, spy.filters, 1)
	assert.True(t, spy.filters[0].SkipSessionCounts)
}

func TestUsageComparisonScansPriorPeriodOnly(t *testing.T) {
	t.Parallel()
	spy := &usageSummaryCountsSpy{}
	s := newRoutedTestServerWithStore(t, spy)

	w := serveGet(t, s,
		"/api/v1/usage/comparison?"+oneDayUsageRange+
			"&current_microdollars=3000000&branch_breakdowns=true")
	assertRecorderStatus(t, w, http.StatusOK)

	assertUsageQueryCalls(t, spy, 1, 0, 0)
	require.Len(t, spy.filters, 1)
	assert.False(t, spy.filters[0].Breakdowns)
	assert.False(t, spy.filters[0].BranchBreakdowns)
	assert.True(t, spy.filters[0].SkipSessionCounts, "prior-period comparison only consumes total cost")

	var out Comparison
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
	assert.Equal(t, "2024-05-31", out.PriorFrom)
	assert.Equal(t, "2024-05-31", out.PriorTo)
	assert.Equal(t, money.MustParseDollars("1"), out.PriorTotalCost)
	assert.InDelta(t, 2.0, out.DeltaPct, 0)
}

func TestUsageComparisonCopiesGitBranchFilterToPriorPeriod(t *testing.T) {
	t.Parallel()
	spy := &usageSummaryCountsSpy{}
	s := newRoutedTestServerWithStore(t, spy)
	branch := db.EncodeBranchFilterToken("alpha", "main")

	w := serveGet(t, s,
		"/api/v1/usage/comparison?"+oneDayUsageRange+
			"&current_microdollars=3000000&git_branch="+
			url.QueryEscape(branch))
	assertRecorderStatus(t, w, http.StatusOK)

	require.Len(t, spy.filters, 1)
	assert.Equal(t, branch, spy.filters[0].GitBranch)
}

func TestUsageComparisonCopiesResolvedProjectExclusionToPriorPeriod(
	t *testing.T,
) {
	const (
		projectLabel = "team,core"
		projectKey   = "pl1:sha256:hidden"
	)
	spy := &usageComparisonProjectKeySpy{
		activeLabels: []string{projectLabel},
		projectMap: map[string]export.ProjectMapEntry{
			projectLabel: {ProjectKey: projectKey},
		},
	}
	s := newRoutedTestServerWithStore(t, spy)

	w := serveGet(t, s,
		"/api/v1/usage/comparison?"+oneDayUsageRange+
			"&current_microdollars=3000000&exclude_project_key="+
			url.QueryEscape(projectKey))
	assertRecorderStatus(t, w, http.StatusOK)

	require.Len(t, spy.filters, 1)
	assert.Equal(t, []string{projectLabel},
		spy.filters[0].ExcludeProjectLabels)
}

func TestUsageComparisonIntersectsSelectedGitBranch(t *testing.T) {
	t.Parallel()
	spy := &usageSummaryCountsSpy{}
	s := newRoutedTestServerWithStore(t, spy)

	w := serveGet(t, s,
		"/api/v1/usage/comparison?"+oneDayUsageRange+
			"&current_microdollars=3000000&git_branch=main"+
			"&selected_git_branch="+url.QueryEscape("alpha\x1fmain\x1ealpha\x1fdev"))
	assertRecorderStatus(t, w, http.StatusOK)

	require.Len(t, spy.filters, 1)
	assert.Equal(t, "alpha\x1fmain", spy.filters[0].GitBranch)
}

func TestUsageComparisonRequiresCurrentCost(t *testing.T) {
	t.Parallel()
	spy := &usageSummaryCountsSpy{}
	s := newRoutedTestServerWithStore(t, spy)

	w := serveGet(t, s, "/api/v1/usage/comparison?"+oneDayUsageRange)
	assertRecorderStatus(t, w, http.StatusBadRequest)

	assertUsageQueryCalls(t, spy, 0, 0, 0)
}

func TestUsageComparisonNoDefaultRangeRequiresConcreteRange(t *testing.T) {
	t.Parallel()
	spy := &usageSummaryCountsSpy{}
	s := newRoutedTestServerWithStore(t, spy)

	w := serveGet(t, s,
		"/api/v1/usage/comparison?no_default_range=true&current_microdollars=3000000")
	assertRecorderStatus(t, w, http.StatusBadRequest)
	assert.Contains(t, w.Body.String(), "requires from and to")

	assertUsageQueryCalls(t, spy, 0, 0, 0)
}

func TestUsageComparisonAllowsZeroCurrentCost(t *testing.T) {
	t.Parallel()
	spy := &usageSummaryCountsSpy{}
	s := newRoutedTestServerWithStore(t, spy)

	w := serveGet(t, s,
		"/api/v1/usage/comparison?"+oneDayUsageRange+
			"&current_microdollars=0")
	assertRecorderStatus(t, w, http.StatusOK)

	assertUsageQueryCalls(t, spy, 1, 0, 0)
}

func TestUsageComparisonRejectsNegativeCurrentCost(t *testing.T) {
	t.Parallel()
	spy := &usageSummaryCountsSpy{}
	s := newRoutedTestServerWithStore(t, spy)

	w := serveGet(t, s,
		"/api/v1/usage/comparison?"+oneDayUsageRange+
			"&current_microdollars=-1")
	assertRecorderStatus(t, w, http.StatusBadRequest)
	assertUsageQueryCalls(t, spy, 0, 0, 0)
}

func TestUsageSummarySetsUnsupportedUsageForCopilotNoTokenData(t *testing.T) {
	t.Parallel()
	spy := &usageSummaryCountsSpy{
		matchingSessionCount: 2,
		result: usagedb.DailyUsageResult{
			Daily:  []usagedb.DailyUsageEntry{{Date: "2024-06-01"}},
			Totals: usagedb.UsageTotals{},
			SessionCounts: usagedb.UsageSessionCounts{
				Total:     0,
				ByProject: map[string]int{},
				ByAgent:   map[string]int{},
			},
		},
	}
	s := newRoutedTestServerWithStore(t, spy)

	w := serveGet(t, s,
		"/api/v1/usage/summary?"+oneDayUsageRange+"&agent=copilot")
	assertRecorderStatus(t, w, http.StatusOK)

	var resp UsageSummaryResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.NotNil(t, resp.UnsupportedUsage)
	assert.Equal(t,
		service.UnsupportedUsageKindCopilotNoTokenData,
		resp.UnsupportedUsage.Kind,
	)
	assertUsageQueryCalls(t, spy, 1, 0, 1)
}

func TestUsageSummarySetsUnsupportedUsageFromAgentCapability(t *testing.T) {
	parsertest.StubAgentDefs(t, parser.AgentDef{
		Type:        parser.AgentType("no-token-agent"),
		DisplayName: "No Token Agent",
		Usage: parser.UsageCapabilities{
			NoPerMessageTokenData: true,
		},
	})

	spy := &usageSummaryCountsSpy{
		matchingSessionCount: 1,
		result: usagedb.DailyUsageResult{
			Daily:  []usagedb.DailyUsageEntry{{Date: "2024-06-01"}},
			Totals: usagedb.UsageTotals{},
			SessionCounts: usagedb.UsageSessionCounts{
				Total:     0,
				ByProject: map[string]int{},
				ByAgent:   map[string]int{},
			},
		},
	}
	s := newRoutedTestServerWithStore(t, spy)

	w := serveGet(t, s,
		"/api/v1/usage/summary?"+oneDayUsageRange+"&agent=no-token-agent")
	assertRecorderStatus(t, w, http.StatusOK)

	var resp UsageSummaryResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.NotNil(t, resp.UnsupportedUsage)
	assert.Equal(t,
		service.UnsupportedUsageKindNoTokenData,
		resp.UnsupportedUsage.Kind,
	)
	assertUsageQueryCalls(t, spy, 1, 0, 1)
}

// TestUsageSummaryKeepsGenericKindForNonCopilotAICreditAgent pins the
// Copilot-branded kind to Copilot identity: an agent that shares both of
// Copilot's usage capabilities must still surface the generic kind.
func TestUsageSummaryKeepsGenericKindForNonCopilotAICreditAgent(t *testing.T) {
	parsertest.StubAgentDefs(t, parser.AgentDef{
		Type:        parser.AgentType("credit-note-agent"),
		DisplayName: "Credit Note Agent",
		Usage: parser.UsageCapabilities{
			NoPerMessageTokenData: true,
			AICreditsDenominated:  true,
		},
	})

	spy := &usageSummaryCountsSpy{
		matchingSessionCount: 1,
		result: usagedb.DailyUsageResult{
			Daily:  []usagedb.DailyUsageEntry{{Date: "2024-06-01"}},
			Totals: usagedb.UsageTotals{},
			SessionCounts: usagedb.UsageSessionCounts{
				Total:     0,
				ByProject: map[string]int{},
				ByAgent:   map[string]int{},
			},
		},
	}
	s := newRoutedTestServerWithStore(t, spy)

	w := serveGet(t, s,
		"/api/v1/usage/summary?"+oneDayUsageRange+"&agent=credit-note-agent")
	assertRecorderStatus(t, w, http.StatusOK)

	var resp UsageSummaryResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.NotNil(t, resp.UnsupportedUsage)
	assert.Equal(t,
		service.UnsupportedUsageKindNoTokenData,
		resp.UnsupportedUsage.Kind,
	)
	assertUsageQueryCalls(t, spy, 1, 0, 1)
}

func TestUsageSummarySkipsUnsupportedUsageForMixedAgentFilters(t *testing.T) {
	t.Parallel()
	spy := &usageSummaryCountsSpy{
		matchingSessionCount: 2,
		result: usagedb.DailyUsageResult{
			Daily:  []usagedb.DailyUsageEntry{{Date: "2024-06-01"}},
			Totals: usagedb.UsageTotals{},
			SessionCounts: usagedb.UsageSessionCounts{
				Total:     0,
				ByProject: map[string]int{},
				ByAgent:   map[string]int{},
			},
		},
	}
	s := newRoutedTestServerWithStore(t, spy)

	w := serveGet(t, s,
		"/api/v1/usage/summary?"+oneDayUsageRange+"&agent=copilot,claude")
	assertRecorderStatus(t, w, http.StatusOK)

	var resp UsageSummaryResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Nil(t, resp.UnsupportedUsage)
	assertUsageQueryCalls(t, spy, 1, 0, 0)
}

func TestUsagePairwiseComparisonScansTwoDailyFilters(t *testing.T) {
	t.Parallel()
	spy := &usageSummaryCountsSpy{}
	s := newRoutedTestServerWithStore(t, spy)

	w := serveGet(t, s,
		"/api/v1/usage/pairwise-comparison?"+oneDayUsageRange+
			"&left_dimension=model&left_value=claude-sonnet-4-20250514"+
			"&right_dimension=project&right_value=beta"+
			"&branch_breakdowns=true")
	assertRecorderStatus(t, w, http.StatusOK)

	assert.Equal(t, 2, spy.dailyCalls)
	require.Len(t, spy.filters, 2)
	assert.ElementsMatch(t,
		[][2]string{{"claude-sonnet-4-20250514", ""}, {"", "beta"}},
		[][2]string{{spy.filters[0].Model, spy.filters[0].Project}, {spy.filters[1].Model, spy.filters[1].Project}})
	for _, filter := range spy.filters {
		assert.False(t, filter.Breakdowns)
		assert.False(t, filter.BranchBreakdowns)
		assert.False(t, filter.SkipSessionCounts)
	}
}

func TestUsagePairwiseComparisonOpenAPIOptionalSideParams(t *testing.T) {
	t.Parallel()
	s := testServer(t, 30*time.Second)
	spec := readOpenAPISpec(t, s.Handler())
	op := requireOpenAPIOperation(t, spec, "get", "/api/v1/usage/pairwise-comparison")

	required := map[string]bool{}
	for _, parameter := range op.Parameters {
		if parameter.In == "query" {
			required[parameter.Name] = parameter.Required
		}
	}

	for _, name := range []string{"left_dimension", "left_value", "right_dimension", "right_value", "fallback_to_default"} {
		require.Contains(t, required, name)
		assert.False(t, required[name], "%s must be optional", name)
	}
}

func TestUsagePairwiseComparisonOpenAPIAllowsNullCostPerSessionDelta(
	t *testing.T,
) {
	spec := OpenAPISpec(VersionInfo{})
	deltaSchema, ok := spec.Components.Schemas.Map()["ServiceUsagePairwiseComparisonDelta"]
	require.True(t, ok, "pairwise comparison delta schema missing")
	costPerSessionSchema, ok := deltaSchema.Properties["costPerSessionDelta"]
	require.True(t, ok, "costPerSessionDelta schema missing")

	require.Len(t, costPerSessionSchema.AnyOf, 2)
	assert.Equal(t, "#/components/schemas/MoneyMoney",
		costPerSessionSchema.AnyOf[0].Ref,
	)
	assert.Equal(t, "null", costPerSessionSchema.AnyOf[1].Type)
}

func TestUsageRoutesRejectUnknownProjectKeysBeforeQuerying(t *testing.T) {
	for _, path := range []string{
		"/api/v1/usage/summary", "/api/v1/usage/summary/stream",
		"/api/v1/usage/comparison",
	} {
		for _, param := range []string{"project_key", "exclude_project_key"} {
			t.Run(path+"/"+param, func(t *testing.T) {
				spy := &usageComparisonProjectKeySpy{
					activeLabels: []string{"team"},
					projectMap: map[string]export.ProjectMapEntry{
						"team": {ProjectKey: "pl1:sha256:known"},
					},
				}
				s := newRoutedTestServerWithStore(t, spy)

				w := serveGet(t, s, path+"?"+oneDayUsageRange+
					"&current_microdollars=0&"+param+"="+
					url.QueryEscape("pl1:sha256:missing"))

				assertRecorderStatus(t, w, http.StatusBadRequest)
				assert.Contains(t, w.Body.String(),
					`"code":"`+service.UsageErrorCodeUnknownProjectKey+`"`)
				assert.NotContains(t, w.Body.String(), "event:")
				assertUsageQueryCalls(t, &spy.usageSummaryCountsSpy, 0, 0, 0)
			})
		}
	}
}

func TestUsageSummaryPartialOptIn(t *testing.T) {
	for _, tc := range []struct {
		name, suffix     string
		partial          bool
		resultCatchingUp bool
	}{
		{"default exact", "", false, false},
		{"partial catches up", "&partial=true", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spy := &usageSummaryCountsSpy{
				result: usagedb.DailyUsageResult{
					CatchingUp: tc.resultCatchingUp,
					Daily:      []usagedb.DailyUsageEntry{{Date: "2024-06-01"}},
				},
			}
			s := newRoutedTestServerWithStore(t, spy)
			w := serveGet(t, s, "/api/v1/usage/summary?"+oneDayUsageRange+tc.suffix)
			assertRecorderStatus(t, w, http.StatusOK)
			var response UsageSummaryResponse
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
			assert.Equal(t, tc.resultCatchingUp, response.CatchingUp)
			if !tc.resultCatchingUp {
				assert.NotContains(t, w.Body.String(), `"catchingUp"`)
			}
			require.Len(t, spy.filters, 1)
			assert.Equal(t, tc.partial, spy.filters[0].Partial)
		})
	}
}
