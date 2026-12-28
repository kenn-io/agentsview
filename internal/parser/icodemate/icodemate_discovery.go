package icodemate

import (
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
)

// ProjectJSONLSessionCandidates finds only the requested Claude-layout filename
// stems. Root transcripts need one exact probe per project and ID; subagents
// still require traversal because workflow directories do not encode their ID.
func ProjectJSONLSessionCandidates(
	root string, agent parser.AgentType, ids map[string]struct{},
) []parser.DiscoveredFile {
	scanner := claude.ClaudeS3Scanner
	if agent == parser.AgentIcodemate {
		scanner = icodemateCLIS3Scanner
	}
	files, _ := claude.ProjectJSONLSessionFiles(root, agent, scanner, ids, nil)
	return files
}
