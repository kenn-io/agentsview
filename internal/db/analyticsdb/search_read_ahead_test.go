package analyticsdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestReadAheadSkillPages(t *testing.T) {
	read := coretest.ObserveReadAhead(t)
	oldCost, oldSamples := db.ReadAheadMinRowCost, db.ReadAheadSamples
	db.ReadAheadMinRowCost, db.ReadAheadSamples = 0, 4
	t.Cleanup(func() { db.ReadAheadMinRowCost, db.ReadAheadSamples = oldCost, oldSamples })
	d := testDB(t)
	coretest.InsertSession(t, d.DB, "session", "project")
	for i := range 5 {
		msg := coretest.AsstMsgAt("session", i, "call", "2024-06-01T09:00:00Z")
		msg.ToolCalls = []db.ToolCall{{SessionID: "session", ToolName: "Skill", Category: "Skill", SkillName: "review"}}
		coretest.InsertMessages(t, d.DB, msg)
	}
	_, err := d.GetAnalyticsSkills(t.Context(), baseFilter(), "week")
	require.NoError(t, err)
	assert.Positive(t, read.Load())
	before := read.Load()
	f := baseFilter()
	f.Project = "project"
	_, err = d.GetAnalyticsSkills(t.Context(), f, "week")
	require.NoError(t, err)
	assert.Equal(t, before, read.Load())
}
