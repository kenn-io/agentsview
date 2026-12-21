package postgres

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/agentsview/internal/db"
)

func TestPGToolPrefilterFollowingToolParameter(t *testing.T) {
	pb := &paramBuilder{n: 1, args: []any{"session"}}
	filter := db.ContentSearchFilter{Mode: "literal", Pattern: "needle", Tool: "Bash"}
	pgToolPrefilter(filter, "tc.input_json", nil, pb, false)
	clause := pgToolCallFilter(filter, pb)
	assert.Equal(t, " AND tc.tool_name = $4", clause)
	assert.Equal(t, []any{"session", "needle", `\`, "Bash"}, pb.args)
}
