package sessionwrite

import (
	"slices"
	"strings"

	"go.kenn.io/agentsview/internal/db/sourcedb"

	"go.kenn.io/agentsview/internal/db"
	"go.kenn.io/agentsview/internal/parser"
)

// SourceMissingMember identifies one stored session whose virtual member
// source vanished from a still-existing shared container. The write seam marks
// its exact source ownership missing instead of hard-deleting it as a parser
// exclusion. The archived session remains visible.
type SourceMissingMember struct {
	SessionID string
	FilePath  string
	Machine   string
	Agent     parser.AgentType
}

// ArchiveRebuildIndex snapshots stale Claude forks and shared-session source
// ownership from the original archive. The archive takes no writes during a
// rebuild, so the snapshot stays exact.
type ArchiveRebuildIndex struct {
	ByPath map[string][]db.SessionSourceOwnership
	// PathRecords holds the archive's session path records for the agents
	// sourceCollisionID covers, keyed by base id, so a rebuild sees the same
	// ownership an ordinary sync reads from the live archive.
	PathRecords map[string][]sourcedb.SessionPathRecord
}

// MissingMembers returns the snapshotted stale forks under paths that a
// complete parse did not re-emit, in a stable path-then-ID order.
func (index *ArchiveRebuildIndex) MissingMembers(
	paths map[string]struct{},
	present map[string]struct{},
) []SourceMissingMember {
	var members []SourceMissingMember
	for path := range paths {
		for _, ownership := range index.ByPath[path] {
			if _, ok := present[ownership.ID]; ok {
				continue
			}
			members = append(members, SourceMissingMember{
				SessionID: ownership.ID,
				FilePath:  path,
				Machine:   ownership.Machine,
				Agent:     parser.AgentClaude,
			})
		}
	}
	slices.SortFunc(members, func(a, b SourceMissingMember) int {
		if c := strings.Compare(a.FilePath, b.FilePath); c != 0 {
			return c
		}
		return strings.Compare(a.SessionID, b.SessionID)
	})
	return members
}
