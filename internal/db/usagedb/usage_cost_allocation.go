package usagedb

import (
	"sort"

	"go.kenn.io/agentsview/internal/export"
	"go.kenn.io/agentsview/internal/money"
)

// UsageCostAllocationKey is the daily usage breakdown granularity used when
// distributing an authoritative session total.
type UsageCostAllocationKey struct {
	Date             string
	Project          string
	Agent            string
	Machine          string
	Model            string
	ProviderID       string
	gitBranch        string
	branchAttributed bool
}

func sortedUsageCostAllocationKeys(
	estimated map[UsageCostAllocationKey]money.Money,
) []UsageCostAllocationKey {
	keys := make([]UsageCostAllocationKey, 0, len(estimated))
	for key := range estimated {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if a.Date != b.Date {
			return a.Date < b.Date
		}
		if a.Project != b.Project {
			return a.Project < b.Project
		}
		if a.Agent != b.Agent {
			return a.Agent < b.Agent
		}
		if a.Machine != b.Machine {
			return a.Machine < b.Machine
		}
		if a.ProviderID != b.ProviderID {
			return a.ProviderID < b.ProviderID
		}
		if a.Model != b.Model {
			return a.Model < b.Model
		}
		if a.gitBranch != b.gitBranch {
			return a.gitBranch < b.gitBranch
		}
		return !a.branchAttributed && b.branchAttributed
	})
	return keys
}

func AllocateUsageCostByKey(
	total money.Money,
	estimated map[UsageCostAllocationKey]money.Money,
) map[UsageCostAllocationKey]money.Money {
	keys := sortedUsageCostAllocationKeys(estimated)
	weights := make([]money.Money, len(keys))
	for i, key := range keys {
		weights[i] = estimated[key]
	}
	costs := export.AllocateCostByWeight(total, weights)
	allocated := make(map[UsageCostAllocationKey]money.Money, len(keys))
	for i, key := range keys {
		allocated[key] = costs[i]
	}
	return allocated
}
