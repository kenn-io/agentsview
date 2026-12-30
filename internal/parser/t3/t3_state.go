package t3

import (
	"context"
	"strings"

	"go.kenn.io/agentsview/internal/parser"
	"go.kenn.io/agentsview/internal/parser/evener"
	"go.kenn.io/agentsview/internal/parser/pi"
)

// T3SessionID maps a T3 Code provider driver and native thread ID to the
// stored session ID, or false for an unknown driver or a malformed ID. ctx
// bounds the Pi header read.
func T3SessionID(ctx context.Context, driver, nativeID string) (string, bool) {
	var agent parser.AgentType
	switch driver {
	case "claudeAgent":
		agent = parser.AgentClaude
	case "codex":
		agent = parser.AgentCodex
	case "antigravity":
		agent = parser.AgentAntigravityCLI
	case "opencode":
		agent = parser.AgentOpenCode
	case "pi":
		agent = parser.AgentPi
	case "cursor":
		agent = parser.AgentCursor
	case "grok":
		agent = parser.AgentGrok
	case "muse":
		agent = parser.AgentMuse
	case "kiro":
		agent = parser.AgentKiro
	default:
		return "", false
	}
	def, ok := parser.AgentByType(agent)
	if !ok {
		return "", false
	}
	if agent == parser.AgentPi {
		// T3 names a Pi thread by its session file; the stored ID is the
		// file header's id, else the file stem, as pi.go derives it.
		nativeID = pi.PiHeaderLookup(func(p string) (string, bool) {
			return pi.PiSessionHeader(ctx, p)
		}).TranscriptID(nativeID, false)
	}
	switch agent {
	case parser.AgentOpenCode, parser.AgentPi, parser.AgentMuse, parser.AgentKiro:
		if !evener.EvenerSafeID(nativeID) {
			return "", false
		}
	default:
		if !parser.LaunchedValidID.MatchString(nativeID) {
			return "", false
		}
	}
	if agent == parser.AgentCodex {
		nativeID = strings.ToLower(nativeID)
	}
	return def.IDPrefix + nativeID, true
}
