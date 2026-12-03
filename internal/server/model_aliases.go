package server

import "go.kenn.io/agentsview/internal/service"

// groupModelNames maps each reported model to its configured group and drops
// the repeats one group introduces, keeping the order the response reported.
// Unconfigured names come back unchanged.
func groupModelNames(names []string, groups service.ModelGroups) []string {
	if len(names) == 0 || !groups.Configured() {
		return names
	}
	out := make([]string, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		grouped := groups.Name(name)
		if _, duplicate := seen[grouped]; duplicate {
			continue
		}
		seen[grouped] = struct{}{}
		out = append(out, grouped)
	}
	return out
}

// aliasSessionUsageNames renames the model names a session's usage response
// reports, so the header's model list and breakdown rows read the way the
// Usage page does. Costs and token counts stay per reported model; only the
// display names change.
func aliasSessionUsageNames(body *sessionUsageResponse, groups service.ModelGroups) {
	if !groups.Configured() {
		return
	}
	body.Models = groupModelNames(body.Models, groups)
	body.UnpricedModels = groupModelNames(body.UnpricedModels, groups)
	for i := range body.Breakdown {
		body.Breakdown[i].Model = groups.Name(body.Breakdown[i].Model)
	}
}
