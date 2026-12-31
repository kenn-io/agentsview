package activity

import (
	"fmt"
	"sort"

	"go.kenn.io/agentsview/internal/money"
)

// ApplyModelAliases groups a report's model names through aliases, the
// [model_aliases] map AgentsView reads when it reports usage. Session rows keep
// every model they used, renamed to its group, and breakdown rows that land in
// one group merge so their minutes, cost, and category segments add up under
// the group name. An empty map leaves the artifacts unchanged.
//
// Aggregation runs before this, because the storage backends do not know the
// operator's aliases: a report is built from raw model names and grouped in one
// pass here, so every backend groups identically.
//
// The session rows it receives can belong to a backend's kept-report cache
// that other requests read concurrently, so it renames copies and never writes
// to the rows it was given.
func ApplyModelAliases(artifacts *CandidateArtifacts, aliases map[string]string) error {
	if len(aliases) == 0 {
		return nil
	}
	artifacts.Sessions = aliasSessionRows(artifacts.Sessions, aliases)
	artifacts.Report.BySession = aliasSessionRows(artifacts.Report.BySession, aliases)
	merged, err := mergeAliasedModels(artifacts.Report.ByModel, aliases)
	if err != nil {
		return err
	}
	artifacts.Report.ByModel = merged
	artifacts.Report.Totals.DistinctModels = distinctSessionModels(sessionRows(artifacts))
	return nil
}

// sessionRows returns the artifacts' session rows, preferring the drill-down
// copy that a paged report keeps outside Report.BySession.
func sessionRows(artifacts *CandidateArtifacts) []SessionRow {
	if len(artifacts.Sessions) > 0 {
		return artifacts.Sessions
	}
	return artifacts.Report.BySession
}

// aliasSessionRows returns renamed copies of rows. A nil input stays nil.
func aliasSessionRows(rows []SessionRow, aliases map[string]string) []SessionRow {
	if rows == nil {
		return nil
	}
	out := make([]SessionRow, len(rows))
	for i, row := range rows {
		aliasSessionModels(&row, aliases)
		out[i] = row
	}
	return out
}

// aliasSessionModels renames a session row's models and drops the duplicates a
// group can introduce, keeping the primary model as the group's name. It
// replaces row.Models with a new slice rather than editing the old one.
func aliasSessionModels(row *SessionRow, aliases map[string]string) {
	row.PrimaryModel = aliasName(aliases, row.PrimaryModel)
	if len(row.Models) == 0 {
		return
	}
	models := make([]string, 0, len(row.Models))
	seen := make(map[string]struct{}, len(row.Models))
	for _, model := range row.Models {
		name := aliasName(aliases, model)
		if _, duplicate := seen[name]; duplicate {
			continue
		}
		seen[name] = struct{}{}
		models = append(models, name)
	}
	sort.Strings(models)
	row.Models = models
}

// mergeAliasedModels renames and merges the model breakdown rows, then restores
// the minutes-descending order breakdownRows produces.
func mergeAliasedModels(
	rows []KeyMinutes, aliases map[string]string,
) ([]KeyMinutes, error) {
	merged := make(map[string]*KeyMinutes, len(rows))
	for _, row := range rows {
		key := aliasName(aliases, row.Key)
		agg := merged[key]
		if agg == nil {
			agg = &KeyMinutes{Key: key}
			merged[key] = agg
		}
		agg.AgentMinutes += row.AgentMinutes
		agg.AutomatedAgentMinutes += row.AutomatedAgentMinutes
		agg.InteractiveAgentMinutes += row.InteractiveAgentMinutes
		agg.SubagentAgentMinutes += row.SubagentAgentMinutes
		for _, sum := range []struct {
			name   string
			total  *money.Money
			amount money.Money
		}{
			{"cost", &agg.Cost, row.Cost},
			{"automated cost", &agg.AutomatedCost, row.AutomatedCost},
			{"interactive cost", &agg.InteractiveCost, row.InteractiveCost},
			{"subagent cost", &agg.SubagentCost, row.SubagentCost},
		} {
			total, err := money.Add(*sum.total, sum.amount)
			if err != nil {
				return nil, fmt.Errorf(
					"summing activity model %s for %q: %w", sum.name, key, err)
			}
			*sum.total = total
		}
	}
	out := make([]KeyMinutes, 0, len(merged))
	for _, row := range merged {
		out = append(out, *row)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AgentMinutes == out[j].AgentMinutes {
			return out[i].Key < out[j].Key
		}
		return out[i].AgentMinutes > out[j].AgentMinutes
	})
	return out, nil
}

// distinctSessionModels counts the models the session rows name, the same set
// Totals.DistinctModels reports for a grouped breakdown.
func distinctSessionModels(rows []SessionRow) int {
	seen := map[string]struct{}{}
	for _, row := range rows {
		for _, model := range row.Models {
			seen[model] = struct{}{}
		}
	}
	return len(seen)
}

// aliasName returns the model's group, or the name itself when it has none.
func aliasName(aliases map[string]string, model string) string {
	if name, ok := aliases[model]; ok {
		return name
	}
	return model
}
