package service_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/activity"
	"go.kenn.io/agentsview/internal/archivedb"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/listingdb"
	"go.kenn.io/agentsview/internal/db/usagedb"
	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
	"go.kenn.io/agentsview/internal/service"
)

type rollupStore struct {
	archivedb.Store
	usages   map[string]*usagedb.SessionUsage
	children map[string][]db.Session
	usageErr map[string]error
	childErr map[string]error
	rows     []activity.UsageRow
	rowsErr  error
}

// GetSessionPlanUsage returns the plan usage of the session's scripted
// usage, which the rollup reads for each descendant's capture coverage.
func (s *rollupStore) GetSessionPlanUsage(
	_ context.Context, id string,
) (*db.SessionPlanUsage, error) {
	if usage := s.usages[id]; usage != nil {
		return usage.PlanUsage, nil
	}
	return nil, nil
}

func (s *rollupStore) GetSessionUsageRows(
	ctx context.Context, ids []string,
) (*activity.SessionUsageRows, error) {
	if s.rows == nil {
		return nil, nil
	}
	included := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		included[id] = struct{}{}
	}
	rows := make([]activity.UsageRow, 0, len(s.rows))
	coverageRows := make([]activity.UsageRow, 0, len(s.rows))
	rawOutputTokensBySession := make(map[string]int)
	for _, row := range s.rows {
		sourceSessionID := row.SourceSessionID
		if sourceSessionID == "" {
			sourceSessionID = row.SessionID
		}
		if _, ok := included[sourceSessionID]; ok {
			rows = append(rows, row)
			row.SessionID = sourceSessionID
			coverageRows = append(coverageRows, row)
			rawOutputTokensBySession[sourceSessionID] += row.OutputTokens
		}
	}
	coverage, err := activity.CanonicalSessionTokenCoverageContext(ctx, coverageRows)
	if err != nil {
		return nil, err
	}
	return &activity.SessionUsageRows{
		Rows:                            rows,
		RawOutputTokensBySession:        rawOutputTokensBySession,
		CountedOutputTokensBySession:    activity.CountedSessionOutputTokens(rows),
		CanonicalTokenCoverageBySession: coverage,
	}, s.rowsErr
}

func (s *rollupStore) GetSessionUsage(
	_ context.Context, id string, _ bool,
) (*usagedb.SessionUsage, error) {
	if err := s.usageErr[id]; err != nil {
		return nil, err
	}
	return s.usages[id], nil
}

func (s *rollupStore) GetSession(
	_ context.Context, id string,
) (*db.Session, error) {
	if usage := s.usages[id]; usage != nil {
		return &db.Session{
			ID:                id,
			TotalOutputTokens: usage.TotalOutputTokens,
		}, nil
	}
	for _, children := range s.children {
		for i := range children {
			if children[i].ID == id {
				child := children[i]
				return &child, nil
			}
		}
	}
	return nil, nil
}

func (s *rollupStore) GetChildSessions(
	_ context.Context, id string,
) ([]db.Session, error) {
	if err := s.childErr[id]; err != nil {
		return nil, err
	}
	return s.children[id], nil
}

func TestGetSessionUsageRollupIncludesOnlyPricedSubagentsOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows []activity.UsageRow
	}{
		{name: "fallback"},
		{
			name: "row provider",
			rows: []activity.UsageRow{
				{SessionID: "root", Cost: money.MustParseDollars("1"), Priced: true, Contributes: true},
				{SessionID: "a", Cost: money.MustParseDollars("2"), Priced: true, Contributes: true},
				{SessionID: "b", Cost: money.MustParseDollars("4"), Priced: true, Contributes: true},
				{SessionID: "u", Contributes: true},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &rollupStore{
				rows: tc.rows,
				usages: map[string]*usagedb.SessionUsage{
					"root": {SessionID: "root", HasCost: true, Cost: money.MustParseDollars("1"), BreakdownCount: 1},
					"a":    {SessionID: "a", HasCost: true, Cost: money.MustParseDollars("2"), BreakdownCount: 1},
					"b":    {SessionID: "b", HasCost: true, Cost: money.MustParseDollars("4"), BreakdownCount: 1},
					"u":    {SessionID: "u", HasCost: false, BreakdownCount: 1},
				},
				children: map[string][]db.Session{
					"root": {
						{ID: "a", RelationshipType: "subagent"},
						{ID: "fork", RelationshipType: "fork"},
						{ID: "continuation", RelationshipType: "continuation"},
						{ID: "a", RelationshipType: "subagent"},
					},
					"a": {{ID: "b", RelationshipType: "subagent"}, {ID: "root", RelationshipType: "subagent"}},
					"b": {{ID: "u", RelationshipType: "subagent"}},
				},
			}

			got, err := service.GetSessionUsageRollup(t.Context(), store, "root", false)
			require.NoError(t, err)
			require.Equal(t, 3, got.SubagentCount)
			require.Zero(t, got.Cost)
			require.False(t, got.HasCost, "unpriced contributing row must make the aggregate incomplete")
		})
	}
}

func TestGetSessionUsageRollupIncludesNestedPricedSubagents(t *testing.T) {
	store := &rollupStore{
		usages: map[string]*usagedb.SessionUsage{
			"root": {SessionID: "root", HasCost: true, Cost: money.MustParseDollars("1"), BreakdownCount: 1},
			"a":    {SessionID: "a", HasCost: true, Cost: money.MustParseDollars("2"), BreakdownCount: 1},
			"b":    {SessionID: "b", HasCost: true, Cost: money.MustParseDollars("4"), BreakdownCount: 1},
		},
		children: map[string][]db.Session{
			"root": {{ID: "a", RelationshipType: "subagent"}},
			"a":    {{ID: "b", RelationshipType: "subagent"}},
		},
	}

	got, err := service.GetSessionUsageRollup(t.Context(), store, "root", false)
	require.NoError(t, err)
	require.Equal(t, 2, got.SubagentCount)
	require.Equal(t, money.MustParseDollars("7"), got.Cost)
	require.True(t, got.HasCost)
}

func TestSessionUsageWithSubagentsFallbackMarksRowlessTokensIncomplete(
	t *testing.T,
) {
	store := &rollupStore{
		usages: map[string]*usagedb.SessionUsage{
			"root": {
				SessionID: "root", HasTokenData: true,
				TotalOutputTokens: 500, HasCost: true,
				Cost: money.MustParseDollars("1"), BreakdownCount: 1,
			},
			"child": {
				SessionID: "child", HasTokenData: true,
				TotalOutputTokens: 200,
			},
		},
		children: map[string][]db.Session{
			"root": {{
				ID: "child", RelationshipType: "subagent",
				TotalOutputTokens: 200, HasTotalOutputTokens: true,
			}},
		},
	}

	got, err := service.SessionUsageWithSubagents(
		t.Context(), store, "root", false)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, 700, got.TotalOutputTokens)
	assert.False(t, got.HasCost,
		"rowless child tokens make the fallback aggregate incomplete")
}

func TestGetSessionUsageRollupCountsEmptySubagentAndTerminatesCycle(t *testing.T) {
	store := &rollupStore{
		usages: map[string]*usagedb.SessionUsage{
			"root": {SessionID: "root"},
		},
		children: map[string][]db.Session{
			"root":  {{ID: "empty", RelationshipType: "subagent"}},
			"empty": {{ID: "root", RelationshipType: "subagent"}},
		},
	}

	got, err := service.GetSessionUsageRollup(t.Context(), store, "root", false)
	require.NoError(t, err)
	require.Equal(t, 1, got.SubagentCount)
	require.False(t, got.HasCost)
}

func TestGetSessionUsageRollupRequiresContributingSubagentForHasCost(t *testing.T) {
	store := &rollupStore{
		usages: map[string]*usagedb.SessionUsage{
			"root":  {SessionID: "root", HasCost: true, Cost: money.MustParseDollars("1"), BreakdownCount: 1},
			"empty": {SessionID: "empty"},
		},
		children: map[string][]db.Session{
			"root": {{ID: "empty", RelationshipType: "subagent"}},
		},
	}

	got, err := service.GetSessionUsageRollup(t.Context(), store, "root", false)
	require.NoError(t, err)
	require.Equal(t, 1, got.SubagentCount)
	require.Zero(t, got.Cost)
	require.False(t, got.HasCost, "root-only priced usage must not be labeled as a total")
}

func TestGetSessionUsageRollupReturnsChildSessionError(t *testing.T) {
	store := &rollupStore{
		usages: map[string]*usagedb.SessionUsage{
			"root": {SessionID: "root", HasCost: true, Cost: money.MustParseDollars("1"), BreakdownCount: 1},
		},
		childErr: map[string]error{
			"root": errors.New("child lookup failed"),
		},
	}

	got, err := service.GetSessionUsageRollup(t.Context(), store, "root", false)
	require.Nil(t, got)
	require.EqualError(t, err, "child lookup failed")
}

func TestGetSessionUsageRollupReturnsChildUsageError(t *testing.T) {
	store := &rollupStore{
		usages: map[string]*usagedb.SessionUsage{
			"root": {SessionID: "root", HasCost: true, Cost: money.MustParseDollars("1"), BreakdownCount: 1},
		},
		children: map[string][]db.Session{
			"root": {{ID: "child", RelationshipType: "subagent"}},
		},
		usageErr: map[string]error{
			"child": errors.New("child usage failed"),
		},
	}

	got, err := service.GetSessionUsageRollup(t.Context(), store, "root", false)
	require.Nil(t, got)
	require.EqualError(t, err, "child usage failed")
}

func TestGetSessionUsageRollupTraversesNonSubagentAncestors(t *testing.T) {
	store := &rollupStore{
		usages: map[string]*usagedb.SessionUsage{
			"root":   {SessionID: "root", HasCost: true, Cost: money.MustParseDollars("1"), BreakdownCount: 1},
			"nested": {SessionID: "nested", HasCost: true, Cost: money.MustParseDollars("2"), BreakdownCount: 2},
		},
		children: map[string][]db.Session{
			"root":         {{ID: "continuation", RelationshipType: "continuation"}},
			"continuation": {{ID: "nested", RelationshipType: "subagent"}},
		},
		rows: []activity.UsageRow{
			{SessionID: "root", Cost: money.MustParseDollars("1"), Priced: true, Contributes: true},
			{SessionID: "nested", Cost: money.MustParseDollars("2"), Priced: true, Contributes: true},
		},
	}

	got, err := service.GetSessionUsageRollup(t.Context(), store, "root", false)
	require.NoError(t, err)
	require.Equal(t, 1, got.SubagentCount)
	require.True(t, got.HasCost)
	require.Equal(t, money.MustParseDollars("3"), got.Cost)
}

func TestGetSessionUsageRollupIncludesForkInsideSubagentTree(t *testing.T) {
	store := &rollupStore{
		usages: map[string]*usagedb.SessionUsage{
			"root": {SessionID: "root"},
		},
		children: map[string][]db.Session{
			"root": {
				{ID: "agent", RelationshipType: "subagent"},
				{ID: "root-fork", RelationshipType: "fork"},
			},
			"agent": {
				{ID: "agent-fork", RelationshipType: "fork"},
			},
		},
		rows: []activity.UsageRow{
			{SessionID: "root", Cost: money.MustParseDollars("1"), Priced: true, Contributes: true},
			{SessionID: "agent", Cost: money.MustParseDollars("2"), Priced: true, Contributes: true},
			{SessionID: "agent-fork", Cost: money.MustParseDollars("4"), Priced: true, Contributes: true},
			{SessionID: "root-fork", Cost: money.MustParseDollars("8"), Priced: true, Contributes: true},
		},
	}

	got, err := service.GetSessionUsageRollup(
		t.Context(), store, "root", false)
	require.NoError(t, err)
	require.Equal(t, 1, got.SubagentCount)
	require.True(t, got.HasCost)
	require.Equal(t, money.MustParseDollars("7"), got.Cost,
		"the delegated fork is included without including the root fork")
}

func TestGetSessionUsageRollupCombinesProvenanceAcrossSessions(t *testing.T) {
	rootSessionCost := money.MustParseDollars("1")
	store := &rollupStore{
		usages: map[string]*usagedb.SessionUsage{
			"root": {
				SessionID: "root", HasCost: true, Cost: rootSessionCost,
				CostSource: export.CostSourceReported, BreakdownCount: 1,
			},
			"child": {
				SessionID: "child", HasCost: true, Cost: money.MustParseDollars("2"),
				CostSource: export.CostSourceComputed, BreakdownCount: 1,
			},
		},
		children: map[string][]db.Session{
			"root": {{ID: "child", RelationshipType: "subagent"}},
		},
		rows: []activity.UsageRow{
			{
				SessionID: "root", Cost: money.MustParseDollars("10"),
				SessionCost: &rootSessionCost,
				CostSource:  export.CostSourceComputed,
				Priced:      true, Contributes: true,
			},
			{
				SessionID: "child", Cost: money.MustParseDollars("2"),
				CostSource: export.CostSourceComputed,
				Priced:     true, Contributes: true,
			},
		},
	}

	got, err := service.GetSessionUsageRollup(t.Context(), store, "root", false)
	require.NoError(t, err)
	require.True(t, got.HasCost)
	require.Equal(t, money.MustParseDollars("3"), got.Cost)
	require.Equal(t, export.CostSourceMixed, got.CostSource)
}

func TestGetSessionUsageRollupOmitsCostForSubagentWithoutUsageRows(t *testing.T) {
	store := &rollupStore{
		usages: map[string]*usagedb.SessionUsage{
			"root":   {SessionID: "root", HasCost: true, Cost: money.MustParseDollars("1"), BreakdownCount: 1},
			"nested": {SessionID: "nested", HasCost: true, Cost: money.MustParseDollars("1"), BreakdownCount: 1},
		},
		children: map[string][]db.Session{
			"root": {{ID: "nested", RelationshipType: "subagent"}},
		},
		rows: []activity.UsageRow{
			{SessionID: "root", Cost: money.MustParseDollars("1"), Priced: true, Contributes: true},
		},
	}

	got, err := service.GetSessionUsageRollup(t.Context(), store, "root", false)
	require.NoError(t, err)
	require.Equal(t, 1, got.SubagentCount)
	require.False(t, got.HasCost)
	require.Zero(t, got.Cost)
}

// overlapRollupStore holds each read until the reads that should run beside it
// have started. A rollup that issued them one at a time would block forever,
// which synctest reports as a deadlock.
type overlapRollupStore struct {
	*rollupStore
	rootWalkStarted chan struct{}
	siblingsStarted sync.WaitGroup
}

func (s *overlapRollupStore) GetSessionUsage(
	ctx context.Context, id string, breakdown bool,
) (*usagedb.SessionUsage, error) {
	if id == "root" {
		<-s.rootWalkStarted
	}
	return s.rollupStore.GetSessionUsage(ctx, id, breakdown)
}

func (s *overlapRollupStore) GetChildSessions(
	ctx context.Context, id string,
) ([]db.Session, error) {
	switch id {
	case "root":
		close(s.rootWalkStarted)
	case "a", "b":
		s.siblingsStarted.Done()
		s.siblingsStarted.Wait()
	}
	return s.rollupStore.GetChildSessions(ctx, id)
}

func TestGetSessionUsageRollupReadsIndependentSessionsConcurrently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &overlapRollupStore{
			rollupStore: &rollupStore{
				usages: map[string]*usagedb.SessionUsage{
					"root": {SessionID: "root", BreakdownCount: 1},
				},
				children: map[string][]db.Session{
					"root": {
						{ID: "a", RelationshipType: "subagent"},
						{ID: "b", RelationshipType: "subagent"},
					},
					"a": {{ID: "a1", RelationshipType: "subagent"}},
					"b": {{ID: "b1", RelationshipType: "subagent"}},
				},
			},
			rootWalkStarted: make(chan struct{}),
		}
		store.siblingsStarted.Add(2)

		descendants, err := service.DelegatedUsageSessions(t.Context(), store, "root")
		require.NoError(t, err)
		ids := make([]string, 0, len(descendants))
		for _, d := range descendants {
			ids = append(ids, d.ID)
		}
		assert.Equal(t, []string{"a", "b", "a1", "b1"}, ids,
			"descendants keep breadth-first discovery order")

		store.rootWalkStarted = make(chan struct{})
		store.siblingsStarted.Add(2)
		got, err := service.GetSessionUsageRollup(t.Context(), store, "root", false)
		require.NoError(t, err)
		assert.Equal(t, 4, got.SubagentCount)
	})
}

// blockingWalkStore holds every child read until its context ends. The root
// usage read waits until a child read has started, so the rollup must cancel
// a read that is already in progress.
type blockingWalkStore struct {
	*rollupStore
	childReadStarted chan struct{}
}

func (s blockingWalkStore) GetSessionUsage(
	ctx context.Context, id string, breakdown bool,
) (*usagedb.SessionUsage, error) {
	<-s.childReadStarted
	return s.rollupStore.GetSessionUsage(ctx, id, breakdown)
}

func (s blockingWalkStore) GetChildSessions(
	ctx context.Context, _ string,
) ([]db.Session, error) {
	close(s.childReadStarted)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestGetSessionUsageRollupMissingRootStopsDescendantWalk(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := blockingWalkStore{
			rollupStore:      &rollupStore{},
			childReadStarted: make(chan struct{}),
		}

		got, err := service.GetSessionUsageRollup(t.Context(), store, "deleted", false)

		require.NoError(t, err)
		assert.Nil(t, got)
	})
}

type batchRollupStore struct {
	*rollupStore
	mu              sync.Mutex
	batchCalls      [][]string
	singleCalls     []string
	batchErr        error
	batchErrOnInput string
}

func (s *batchRollupStore) GetChildSessions(
	ctx context.Context, id string,
) ([]db.Session, error) {
	s.mu.Lock()
	s.singleCalls = append(s.singleCalls, id)
	s.mu.Unlock()
	return s.rollupStore.GetChildSessions(ctx, id)
}

func (s *batchRollupStore) GetChildSessionsForUsage(
	_ context.Context, parentIDs []string,
) (map[string][]listingdb.UsageDescendant, error) {
	s.mu.Lock()
	copied := append([]string(nil), parentIDs...)
	s.batchCalls = append(s.batchCalls, copied)
	s.mu.Unlock()
	if s.batchErr != nil {
		if s.batchErrOnInput == "" {
			return nil, s.batchErr
		}
		if slices.Contains(parentIDs, s.batchErrOnInput) {
			return nil, s.batchErr
		}
	}
	out := make(map[string][]listingdb.UsageDescendant, len(parentIDs))
	for _, parentID := range parentIDs {
		for _, child := range s.children[parentID] {
			out[parentID] = append(out[parentID], listingdb.UsageDescendant{
				ID:                   child.ID,
				ParentSessionID:      parentID,
				RelationshipType:     child.RelationshipType,
				Agent:                child.Agent,
				UserMessageCount:     child.UserMessageCount,
				TotalOutputTokens:    child.TotalOutputTokens,
				PeakContextTokens:    child.PeakContextTokens,
				HasTotalOutputTokens: child.HasTotalOutputTokens,
				HasPeakContextTokens: child.HasPeakContextTokens,
				DataVersion:          child.DataVersion,
			})
		}
	}
	return out, nil
}

func TestGetSessionUsageRollupBatchesChildrenPerBFSLevel(t *testing.T) {
	base := &rollupStore{
		usages: map[string]*usagedb.SessionUsage{
			"root": {
				SessionID: "root", HasTokenData: true, TotalOutputTokens: 100,
				HasCost: true, Cost: money.MustParseDollars("1"), BreakdownCount: 1,
			},
		},
		children: map[string][]db.Session{
			"root": {
				{ID: "a", RelationshipType: "subagent", TotalOutputTokens: 20, HasTotalOutputTokens: true},
				{ID: "b", RelationshipType: "subagent", TotalOutputTokens: 30, HasTotalOutputTokens: true},
				{ID: "cont", RelationshipType: "continuation"},
			},
			"a": {
				{ID: "a1", RelationshipType: "subagent", TotalOutputTokens: 40, HasTotalOutputTokens: true},
				{ID: "a2", RelationshipType: "fork", TotalOutputTokens: 50, HasTotalOutputTokens: true},
			},
			"cont": {
				{ID: "c1", RelationshipType: "subagent", TotalOutputTokens: 60, HasTotalOutputTokens: true},
			},
		},
		rows: []activity.UsageRow{
			{SessionID: "root", OutputTokens: 100, Cost: money.MustParseDollars("1"), Priced: true, Contributes: true},
			{SessionID: "a", OutputTokens: 20, Cost: money.MustParseDollars("2"), Priced: true, Contributes: true},
			{SessionID: "b", OutputTokens: 30, Cost: money.MustParseDollars("3"), Priced: true, Contributes: true},
			{SessionID: "a1", OutputTokens: 40, Cost: money.MustParseDollars("4"), Priced: true, Contributes: true},
			{SessionID: "a2", OutputTokens: 50, Cost: money.MustParseDollars("5"), Priced: true, Contributes: true},
			{SessionID: "c1", OutputTokens: 60, Cost: money.MustParseDollars("6"), Priced: true, Contributes: true},
		},
	}

	t.Run("GetSessionUsageRollup", func(t *testing.T) {
		store := &batchRollupStore{rollupStore: base}
		got, err := service.GetSessionUsageRollup(t.Context(), store, "root", false)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, 4, got.SubagentCount)
		assert.True(t, got.HasCost)
		assert.Equal(t, money.MustParseDollars("21"), got.Cost)
		assert.Empty(t, store.singleCalls, "batch store must not issue per-node GetChildSessions calls")
		assert.Equal(t, [][]string{
			{"root"},
			{"a", "b", "cont"},
			{"a1", "a2", "c1"},
		}, store.batchCalls)
	})

	t.Run("SessionUsageWithSubagents", func(t *testing.T) {
		store := &batchRollupStore{rollupStore: base}
		got, err := service.SessionUsageWithSubagents(t.Context(), store, "root", false)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Equal(t, 4, got.SubagentCount)
		assert.Equal(t, 300, got.TotalOutputTokens)
		assert.True(t, got.HasCost)
		assert.Equal(t, money.MustParseDollars("21"), got.Cost)
		assert.Empty(t, store.singleCalls, "batch store must not issue per-node GetChildSessions calls")
		assert.Equal(t, [][]string{
			{"root"},
			{"a", "b", "cont"},
			{"a1", "a2", "c1"},
		}, store.batchCalls)
	})
}

func TestGetSessionUsageRollupBatchDeduplicatesParentsAndPropagatesError(t *testing.T) {
	// "shared" appears twice in level 1: once non-delegated (via root-fork) and
	// once delegated (via sub). The batch call must request "shared" once while
	// still traversing its fork child under the delegated path.
	store := &batchRollupStore{
		rollupStore: &rollupStore{
			usages: map[string]*usagedb.SessionUsage{
				"root": {SessionID: "root", HasCost: true, Cost: money.MustParseDollars("1"), BreakdownCount: 1},
			},
			children: map[string][]db.Session{
				"root": {
					{ID: "root-fork", RelationshipType: "fork"},
					{ID: "sub", RelationshipType: "subagent"},
				},
				"root-fork": {{ID: "shared", RelationshipType: "continuation"}},
				"sub":       {{ID: "shared", RelationshipType: "continuation"}},
				"shared":    {{ID: "shared-fork", RelationshipType: "fork"}},
			},
			rows: []activity.UsageRow{
				{SessionID: "root", Cost: money.MustParseDollars("1"), Priced: true, Contributes: true},
				{SessionID: "sub", Cost: money.MustParseDollars("2"), Priced: true, Contributes: true},
				{SessionID: "shared-fork", Cost: money.MustParseDollars("4"), Priced: true, Contributes: true},
			},
		},
	}

	got, err := service.GetSessionUsageRollup(t.Context(), store, "root", false)
	require.NoError(t, err)
	assert.Equal(t, 1, got.SubagentCount)
	assert.True(t, got.HasCost)
	assert.Equal(t, money.MustParseDollars("7"), got.Cost)
	assert.Equal(t, [][]string{
		{"root"},
		{"root-fork", "sub"},
		{"shared"},
		{"shared-fork"},
	}, store.batchCalls)

	wantErr := errors.New("batch child lookup failed")
	errStore := &batchRollupStore{
		rollupStore:     store.rollupStore,
		batchErr:        wantErr,
		batchErrOnInput: "shared",
	}
	gotErr, err := service.GetSessionUsageRollup(t.Context(), errStore, "root", false)
	require.Nil(t, gotErr)
	require.ErrorIs(t, err, wantErr)
}
