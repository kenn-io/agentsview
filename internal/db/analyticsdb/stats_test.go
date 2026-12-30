package analyticsdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/db/coretest"
)

func TestFileBackedSessionCount_ExcludesNonDevinNonFileBackedAgents(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	// Insert a claude-ai session (non-file-backed).
	coretest.InsertSession(t, d.DB, "claude-ai:test-1", "claude.ai",
		func(s *db.Session) { s.Agent = "claude-ai" })

	// Insert a warp session (non-Devin, non-file-backed).
	coretest.InsertSession(t, d.DB, "warp:test-1", "myproject",
		func(s *db.Session) { s.Agent = "warp" })

	// Insert a devin session (provider-backed local source; FileBased=false but
	// still protected by resync counting).
	coretest.InsertSession(t, d.DB, "devin:test-1", "myproject",
		func(s *db.Session) { s.Agent = "devin" })

	// Insert a claude session (file-backed).
	coretest.InsertSession(t, d.DB, "test-file-session", "myproject")

	count, err := d.FileBackedSessionCount(ctx)
	require.NoError(t, err, "FileBackedSessionCount")
	assert.Equal(t, 2, count,
		"FileBackedSessionCount should include claude plus devin, but exclude other non-file-backed agents")
}

func TestFileBackedSessionCountForRebuildOwner_IcodemateExclusions(
	t *testing.T,
) {
	d := testDB(t)
	ctx := t.Context()

	containerPath := "/home/user/.local/share/icodemate/icodemate.db"
	cliPath := "/home/user/.icodemate/cli/projects/proj/abc.jsonl"
	coretest.InsertSession(t, d.DB, "icodemate:container-1", "proj",
		func(s *db.Session) {
			s.Agent = "icodemate"
			s.FilePath = &containerPath
		})
	coretest.InsertSession(t, d.DB, "icodemate:cli-1", "proj",
		func(s *db.Session) {
			s.Agent = "icodemate"
			s.FilePath = &cliPath
		})
	coretest.InsertSession(t, d.DB, "claude-1", "proj")

	tests := []struct {
		name          string
		keepJSONLRows bool
		want          int
	}{
		{
			name:          "enabled provider keeps CLI transcript rows protected",
			keepJSONLRows: true,
			want:          2,
		},
		{
			name:          "disabled provider excludes every icodemate row",
			keepJSONLRows: false,
			want:          1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			count, err := d.FileBackedSessionCountForRebuildOwner(
				ctx, coretest.DefaultMachine, nil, []RebuildAgentExclusion{
					{Agent: "icodemate", KeepJSONLRows: tt.keepJSONLRows},
				},
			)
			require.NoError(t, err)
			assert.Equal(t, tt.want, count)
		})
	}
}
