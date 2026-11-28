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
			Entry:    mcpskills.Entry{Name: skills.SkillName, Title: "Finding conversation history", Summary: "Use when prior decisions or rationale may help, when stuck, or before guessing. Search conversation history and read source messages."},
			Markdown: markdown,
		}},
	})
	if err != nil {
		panic(fmt.Errorf("MCP skills catalog: %w", err))
	}
	return catalog
}
