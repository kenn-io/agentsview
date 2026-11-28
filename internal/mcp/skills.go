package mcp

import (
	"fmt"

	"go.kenn.io/agentsview/internal/skills"
	"go.kenn.io/kit/mcpskills"
)

const ToolSkills = "agentsview.skills"

var fullSkills = mustBundledSkills(true)
var memorySkills = mustBundledSkills(false)

func mustBundledSkills(full bool) *mcpskills.Catalog {
	markdown, err := skills.MCPGuide(full)
	if err != nil {
		panic(err)
	}
	catalog, err := mcpskills.New(mcpskills.Config{
		ToolName: ToolSkills,
		Guides: []mcpskills.Guide{{
			Entry:    mcpskills.Entry{Name: "agentsview-finding-history", Title: "Finding conversation history", Summary: "Search prior conversations and read source messages before drawing conclusions."},
			Markdown: markdown,
		}},
	})
	if err != nil {
		panic(fmt.Errorf("MCP skills catalog: %w", err))
	}
	return catalog
}
