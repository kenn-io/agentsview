package usagedb

import (
	"strings"
	"testing"

	"go.kenn.io/agentsview/internal/db/coretest"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/db"
)

func TestFilterMatrixUsage(t *testing.T) {
	for _, d := range coretest.FilterMatrixDialects {
		t.Run(d.Name, func(t *testing.T) {
			b := db.NewQueryBuilder(d.Dialect, 3)
			assert.Empty(t, BuildUsageSourceFilter(UsageFilter{}, b, "ue.model"))
			assert.Empty(t, BuildUsageSessionFilter(UsageFilter{}, b, ""))
			assert.Empty(t, b.Args())
			f := UsageFilter{Model: " a, b, ", ExcludeModel: " c, ", Agent: " codex, claude, ", ProjectLabels: []string{"team,tools", "other"}, Machine: " laptop, ", GitBranch: db.EncodeBranchFilterToken("team,tools", "topic"), ExcludeProjectLabels: []string{"excluded,tools"}, ExcludeAgent: " cursor, ", MinUserMessages: 2, ExcludeAutomated: true, ActiveSince: "2026-06-01T00:00:00Z", Termination: "clean,awaiting_user"}
			source := BuildUsageSourceFilter(f, b, "ue.model")
			assert.Equal(t, coretest.MatrixSQL(d, "ue.model IN (?,?) AND ue.model != ?", 3), strings.Join(source, " AND "))
			session := BuildUsageSessionFilter(f, b, "session-1")
			want := "s.agent IN (?,?) AND s.project IN (?,?) AND s.machine = ? AND (s.project = ? AND s.git_branch = ?) AND s.project != ? AND s.agent != ? AND s.id = ? AND s.user_message_count >= ? AND COALESCE(s.is_automated, " + d.FalseSQL + ") = " + d.FalseSQL + " AND " + d.Activity + " AND (s.termination_status = 'clean' OR s.termination_status = 'awaiting_user')"
			assert.Equal(t, coretest.MatrixSQL(d, want, 6), strings.Join(session, " AND "))
			assert.Equal(t, []any{"a", "b", "c", "codex", "claude", "team,tools", "other", "laptop", "team,tools", "topic", "excluded,tools", "cursor", "session-1", 2, f.ActiveSince}, b.Args())
			t.Run("blank model", func(t *testing.T) {
				b := db.NewQueryBuilder(d.Dialect, 0)
				assert.Empty(t, BuildUsageSourceFilter(UsageFilter{Model: " , "}, b, "m.model"))
				assert.Empty(t, b.Args())
			})
			b = db.NewQueryBuilder(d.Dialect, 0)
			assert.Empty(t, BuildUsageSessionFilter(UsageFilter{Agent: " , ", ExcludeAgent: " , ", Machine: " , ", Project: " , ", ExcludeProject: " , "}, b, ""))
			assert.Empty(t, b.Args())
			b = db.NewQueryBuilder(d.Dialect, 2)
			assert.Equal(t, coretest.MatrixSQL(d, "s.project IN (?,?) AND s.project NOT IN (?,?)", 2), strings.Join(BuildUsageSessionFilter(UsageFilter{Project: " a, b, ", ExcludeProject: " c, d, "}, b, ""), " AND "))
			assert.Equal(t, []any{"a", "b", "c", "d"}, b.Args())
			b = db.NewQueryBuilder(d.Dialect, 0)
			assert.Empty(t, BuildUsageSessionFilter(UsageFilter{AutomatedScope: "all", ExcludeAutomated: true}, b, ""))
			assert.Empty(t, b.Args())
			b = db.NewQueryBuilder(d.Dialect, 0)
			preds := BuildUsageSessionFilter(UsageFilter{ExcludeOneShot: true, AutomatedScope: "human"}, b, "")
			automated := "COALESCE(s.is_automated, " + d.FalseSQL + ")"
			assert.Equal(t, "s.user_message_count > 1 AND "+automated+" = "+d.FalseSQL, strings.Join(preds, " AND "))
			assert.Empty(t, b.Args())
			b = db.NewQueryBuilder(d.Dialect, 0)
			preds = BuildUsageSessionFilter(UsageFilter{ExcludeOneShot: true, AutomatedScope: "automated"}, b, "")
			assert.Equal(t, "(s.user_message_count > 1 OR "+automated+" = "+d.TrueSQL+") AND "+automated+" = "+d.TrueSQL, strings.Join(preds, " AND "))
		})
	}
}
