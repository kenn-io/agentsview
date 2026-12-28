package analyticsdb

import "go.kenn.io/agentsview/internal/db"

func DashboardUsesMessageScope(f db.AnalyticsFilter) bool {
	return f.Model != "" || f.HasTimeFilter() || f.From != "" || f.To != ""
}
