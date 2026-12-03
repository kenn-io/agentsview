package activity

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/agentsview/internal/money"
)

func TestApplyModelAliasesGroupsReport(t *testing.T) {
	aliases := map[string]string{
		"m-00000000a1": "vendor/group",
		"m-00000000b2": "vendor/group",
		"solo/model":   "solo/model",
	}
	artifacts := CandidateArtifacts{
		Report: Report{
			Totals: Totals{DistinctModels: 3},
			ByModel: []KeyMinutes{
				{
					Key: "m-00000000a1", AgentMinutes: 4,
					Cost:                    money.MustParseDollars("1"),
					AutomatedAgentMinutes:   1,
					InteractiveAgentMinutes: 3,
					AutomatedCost:           money.MustParseDollars("0.25"),
					InteractiveCost:         money.MustParseDollars("0.75"),
				},
				{
					Key: "m-00000000b2", AgentMinutes: 2,
					Cost:                 money.MustParseDollars("2"),
					SubagentAgentMinutes: 2,
					SubagentCost:         money.MustParseDollars("2"),
				},
				{
					Key: "solo/model", AgentMinutes: 1,
					Cost: money.MustParseDollars("3"),
				},
			},
		},
		Sessions: []SessionRow{
			{
				SessionID: "a", PrimaryModel: "m-00000000a1",
				Models: []string{"m-00000000a1", "m-00000000b2"},
			},
			{SessionID: "b", PrimaryModel: "solo/model", Models: []string{"solo/model"}},
		},
	}

	require.NoError(t, ApplyModelAliases(&artifacts, aliases))

	require.Len(t, artifacts.Report.ByModel, 2)
	group := artifacts.Report.ByModel[0]
	assert.Equal(t, "vendor/group", group.Key)
	assert.InDelta(t, 6.0, group.AgentMinutes, 1e-9)
	assert.Equal(t, money.MustParseDollars("3"), group.Cost)
	assert.InDelta(t, 1.0, group.AutomatedAgentMinutes, 1e-9)
	assert.InDelta(t, 3.0, group.InteractiveAgentMinutes, 1e-9)
	assert.InDelta(t, 2.0, group.SubagentAgentMinutes, 1e-9)
	assert.Equal(t, money.MustParseDollars("0.25"), group.AutomatedCost)
	assert.Equal(t, money.MustParseDollars("0.75"), group.InteractiveCost)
	assert.Equal(t, money.MustParseDollars("2"), group.SubagentCost)
	assert.Equal(t, "solo/model", artifacts.Report.ByModel[1].Key)

	assert.Equal(t, 2, artifacts.Report.Totals.DistinctModels)
	assert.Equal(t, "vendor/group", artifacts.Sessions[0].PrimaryModel)
	assert.Equal(t, []string{"vendor/group"}, artifacts.Sessions[0].Models)
	assert.Equal(t, []string{"solo/model"}, artifacts.Sessions[1].Models)
}

func TestApplyModelAliasesLeavesUnconfiguredReportAlone(t *testing.T) {
	artifacts := CandidateArtifacts{
		Report: Report{
			Totals: Totals{DistinctModels: 2},
			ByModel: []KeyMinutes{
				{Key: "m-00000000a1", AgentMinutes: 2},
				{Key: "m-00000000b2", AgentMinutes: 1},
			},
		},
		Sessions: []SessionRow{
			{SessionID: "a", PrimaryModel: "m-00000000a1", Models: []string{"m-00000000a1"}},
			{SessionID: "b", PrimaryModel: "m-00000000b2", Models: []string{"m-00000000b2"}},
		},
	}

	require.NoError(t, ApplyModelAliases(&artifacts, nil))

	assert.Equal(t, 2, artifacts.Report.Totals.DistinctModels)
	assert.Equal(t, "m-00000000a1", artifacts.Report.ByModel[0].Key)
	assert.Equal(t, []string{"m-00000000b2"}, artifacts.Sessions[1].Models)
}

func TestApplyModelAliasesIsIdempotent(t *testing.T) {
	aliases := map[string]string{"m-00000000a1": "vendor/group"}
	artifacts := CandidateArtifacts{
		Report: Report{
			ByModel: []KeyMinutes{{Key: "m-00000000a1", AgentMinutes: 2}},
		},
		Sessions: []SessionRow{
			{SessionID: "a", PrimaryModel: "m-00000000a1", Models: []string{"m-00000000a1"}},
		},
	}

	require.NoError(t, ApplyModelAliases(&artifacts, aliases))
	require.NoError(t, ApplyModelAliases(&artifacts, aliases))

	require.Len(t, artifacts.Report.ByModel, 1)
	assert.Equal(t, "vendor/group", artifacts.Report.ByModel[0].Key)
	assert.InDelta(t, 2.0, artifacts.Report.ByModel[0].AgentMinutes, 1e-9)
	assert.Equal(t, []string{"vendor/group"}, artifacts.Sessions[0].Models)
}

// A backend's kept-report cache hands the same session rows to every request,
// so grouping one request's report must leave those rows as they were.
func TestApplyModelAliasesLeavesCachedRowsUnchanged(t *testing.T) {
	aliases := map[string]string{"m-00000000a1": "vendor/group"}
	cached := []SessionRow{
		{SessionID: "a", PrimaryModel: "m-00000000a1", Models: []string{"m-00000000a1", "other/model"}},
	}
	byModel := []KeyMinutes{{Key: "m-00000000a1", AgentMinutes: 2}}
	artifacts := CandidateArtifacts{
		Report:   Report{BySession: cached, ByModel: byModel},
		Sessions: cached,
	}

	require.NoError(t, ApplyModelAliases(&artifacts, aliases))

	assert.Equal(t, "vendor/group", artifacts.Sessions[0].PrimaryModel)
	assert.Equal(t, []string{"other/model", "vendor/group"}, artifacts.Report.BySession[0].Models)
	assert.Equal(t, "m-00000000a1", cached[0].PrimaryModel)
	assert.Equal(t, []string{"m-00000000a1", "other/model"}, cached[0].Models)
	assert.Equal(t, "m-00000000a1", byModel[0].Key)
}
