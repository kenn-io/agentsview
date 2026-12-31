package usagedb

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestCursorAccountPollStatementsUseDedupIndex(t *testing.T) {
	d := testDB(t)
	for _, tc := range []struct {
		name, query string
		args        []any
	}{
		{"previous poll", cursorAccountPreviousPollQuery, []any{"stamp", "12", "[]", "stamp"}},
		{"assignment", cursorAccountAssignQuery, []any{"12", "stamp", "[]", "stamp"}},
		{"find", cursorUsageFindQuery, []any{"fingerprint"}},
		{"claim", cursorUsageClaimQuery, []any{"conversation", "fingerprint"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := strings.Join(coretest.ExplainQueryPlan(t, d.DB, tc.query, tc.args...), "\n")
			assert.Contains(t, plan, "idx_cursor_usage_events_dedup")
			assert.NotContains(t, plan, "SCAN cursor_usage_events")
		})
	}
}
