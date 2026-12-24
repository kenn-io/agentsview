package icodemate

import (
	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/claude"
)

// IcodemateCLIProjectSessionFiles enumerates a terminal CLI projects root in
// the same Claude-layout terms as ClaudeProjectSessionFiles, labeling every
// discovered transcript with AgentIcodemate and scanning s3:// roots against
// the icodemate provider segment (.../raw/icodemate) so machine metadata and
// source labeling match the owning agent instead of Claude's.
func IcodemateCLIProjectSessionFiles(projectsDir string) []parser.DiscoveredFile {
	return claude.ProjectJSONLSessionFiles(projectsDir, parser.AgentIcodemate, icodemateCLIS3Scanner, nil, nil)
}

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
	return claude.ProjectJSONLSessionFiles(root, agent, scanner, ids, nil)
}
